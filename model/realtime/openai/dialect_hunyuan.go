//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	hunyuanDefaultVoice      = "f1"
	hunyuanWebSearchReserved = "web_search"
)

// HunyuanDialect implements Tencent Hunyuan hy-realtime WebSocket protocol
// over Taiji gateway (/ws/openapi/v1/openai/realtime).
//
// Key protocol differences from standard OpenAI Realtime GA handled here:
//   - Asymmetric fixed PCM formats: 16 kHz mono PCM16 input / 24 kHz mono PCM16 output.
//   - Mandatory session.update handshake after session.created before uploading audio.
//   - History injection (conversation.context.create) strictly before first audio upload.
//   - server_duplex_vad extension (replaces semantic_vad); server VAD forbids response.create.
//   - User transcription delta carries full text so far (Replace=true).
//   - Function calls arrive on conversation.function_call_arguments.done; server auto-continues
//     after function_call_output (client MUST NOT emit response.create).
//   - Managed web_search extension, greeting_config, speculation=off, memory_init_threshold.
//   - String-encoded usage numbers, speculative_token_details, and string status_details.
type HunyuanDialect struct {
	audioStarted atomic.Bool
	serverVAD    atomic.Bool
}

// NewHunyuanDialect creates a Dialect for Tencent Hunyuan hy-realtime.
func NewHunyuanDialect() *HunyuanDialect {
	return &HunyuanDialect{}
}

// Name implements Dialect.
func (d *HunyuanDialect) Name() string { return "hunyuan-realtime" }

// Capabilities implements Dialect.
func (d *HunyuanDialect) Capabilities() live.Capabilities {
	return live.Capabilities{
		InputAudioFormats:        []live.AudioFormat{live.PCM16kMono},
		OutputAudioFormats:       []live.AudioFormat{live.PCM24kMono},
		VideoInputMode:           live.VideoInputNone,
		FullDuplex:               false,
		SupportsTruncate:         false,
		SupportsDelegation:       false,
		SupportsResumption:       false,
		SupportsTools:            true,
		SupportsManagedWebSearch: true,
		SupportsWebRTC:           false,
	}
}

// BuildHandshake implements Dialect.
func (d *HunyuanDialect) BuildHandshake(
	baseURL, apiKey, modelName string,
	cfg *live.SessionConfig,
	opts *options,
) (HandshakeTarget, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return HandshakeTarget{}, fmt.Errorf("hunyuan realtime parse base url: %w", err)
	}
	q := u.Query()
	if modelName == "" {
		modelName = "hy-realtime"
	}
	q.Set("model", modelName)
	if apiKey != "" && (opts == nil || opts.tokenInQuery) {
		q.Set("token", apiKey)
	}
	if cfg.SessionID != "" {
		q.Set("session_id", cfg.SessionID)
	}
	if cfg.UserID != "" {
		q.Set("user_id", cfg.UserID)
	}
	if opts != nil {
		if opts.speculationOff {
			q.Set("speculation", "off")
		}
		if opts.memoryInitThreshold != nil {
			q.Set("memory_init_threshold", strconv.Itoa(*opts.memoryInitThreshold))
		}
		if opts.location != nil {
			setIfNotEmpty(q, "country", opts.location.Country)
			setIfNotEmpty(q, "region", opts.location.Region)
			setIfNotEmpty(q, "city", opts.location.City)
			setIfNotEmpty(q, "district", opts.location.District)
		}
	}
	u.RawQuery = q.Encode()

	h := make(http.Header)
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
	return HandshakeTarget{URL: u.String(), Headers: h}, nil
}

func setIfNotEmpty(q url.Values, k, v string) {
	if strings.TrimSpace(v) != "" {
		q.Set(k, v)
	}
}

// InitSession enforces the strict hy-realtime startup contract:
// session.created -> session.update -> session.updated -> pre-audio history injection.
func (d *HunyuanDialect) InitSession(
	ctx context.Context,
	_ string,
	cfg *live.SessionConfig,
	send SendRawFunc,
	recv RecvRawFunc,
) (*live.Event, error) {
	// 1. Wait for session.created (Taiji closes connection immediately on auth failure).
	rawCreated, err := recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("hunyuan realtime handshake (auth or connect failed before session.created): %w", err)
	}
	var created struct {
		Type    string `json:"type"`
		Session struct {
			ID            string `json:"id"`
			HySpeculation string `json:"hy_speculation"`
		} `json:"session"`
		Error *live.ErrorDetail `json:"error"`
	}
	if err := json.Unmarshal(rawCreated, &created); err != nil {
		return nil, fmt.Errorf("hunyuan realtime decode session.created: %w", err)
	}
	if created.Type == "error" && created.Error != nil {
		return nil, fmt.Errorf("hunyuan realtime error (%s): %s", created.Error.Code, created.Error.Message)
	}
	if created.Type != "session.created" {
		return nil, fmt.Errorf("hunyuan realtime expected session.created, got %q", created.Type)
	}

	// 2. Send mandatory session.update.
	updateBytes, err := d.buildSessionUpdate(cfg)
	if err != nil {
		return nil, err
	}
	if err := send(ctx, updateBytes); err != nil {
		return nil, fmt.Errorf("hunyuan realtime send session.update: %w", err)
	}

	// 3. Wait for session.updated before uploading audio or history.
	rawUpdated, err := recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("hunyuan realtime wait session.updated: %w", err)
	}
	var updated struct {
		Type    string `json:"type"`
		Session struct {
			ID            string `json:"id"`
			HySpeculation string `json:"hy_speculation"`
		} `json:"session"`
		Error *live.ErrorDetail `json:"error"`
	}
	if err := json.Unmarshal(rawUpdated, &updated); err != nil {
		return nil, fmt.Errorf("hunyuan realtime decode session.updated: %w", err)
	}
	if updated.Type == "error" && updated.Error != nil {
		return nil, fmt.Errorf("hunyuan realtime session.update failed (%s): %s", updated.Error.Code, updated.Error.Message)
	}

	// 4. Inject conversation history strictly before first input_audio_buffer.append.
	if len(cfg.History) > 0 {
		if err := injectHunyuanHistory(ctx, cfg.History, send, recv); err != nil {
			return nil, err
		}
	}

	meta := map[string]any{}
	if updated.Session.HySpeculation != "" {
		meta["hy_speculation"] = updated.Session.HySpeculation
	}
	sid := updated.Session.ID
	if sid == "" {
		sid = created.Session.ID
	}
	return &live.Event{
		Type:      live.EventSessionReady,
		SessionID: sid,
		Timestamp: time.Now(),
		Metadata:  meta,
	}, nil
}

func injectHunyuanHistory(
	ctx context.Context,
	history []model.Message,
	send SendRawFunc,
	recv RecvRawFunc,
) error {
	items := make([]map[string]any, 0, len(history))
	for _, msg := range history {
		text := strings.TrimSpace(msg.Content)
		if text == "" {
			continue
		}
		if msg.Role == model.RoleUser {
			items = append(items, map[string]any{
				"type":    "message",
				"role":    "user",
				"content": []map[string]any{{"type": "input_text", "text": text}},
			})
		} else if msg.Role == model.RoleAssistant {
			items = append(items, map[string]any{
				"type":    "message",
				"role":    "assistant",
				"content": []map[string]any{{"type": "output_text", "text": text}},
			})
		}
	}
	if len(items) == 0 {
		return nil
	}
	b, err := json.Marshal(map[string]any{
		"type":  "conversation.context.create",
		"items": items,
	})
	if err != nil {
		return err
	}
	if err := send(ctx, b); err != nil {
		return fmt.Errorf("hunyuan realtime inject history: %w", err)
	}
	// Read ack (conversation.context.created); ignore benign greeting/other frames if already arriving.
	raw, err := recv(ctx)
	if err != nil {
		return fmt.Errorf("hunyuan realtime wait history ack: %w", err)
	}
	var ack struct {
		Type  string            `json:"type"`
		Error *live.ErrorDetail `json:"error"`
	}
	if json.Unmarshal(raw, &ack) == nil && ack.Type == "error" && ack.Error != nil {
		return fmt.Errorf("hunyuan realtime history injection error (%s): %s", ack.Error.Code, ack.Error.Message)
	}
	return nil
}

func (d *HunyuanDialect) buildSessionUpdate(cfg *live.SessionConfig) ([]byte, error) {
	if err := validateHunyuanSessionConfig(cfg); err != nil {
		return nil, err
	}
	vadMode, err := resolveHunyuanVADMode(cfg.VAD)
	if err != nil {
		return nil, err
	}
	d.serverVAD.Store(vadMode != live.VADModeNone)

	sess := buildHunyuanSessionBody(cfg, vadMode)
	tools, err := buildHunyuanTools(cfg.Tools, cfg.EnableManagedWebSearch)
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		sess["tools"] = tools
	}
	return json.Marshal(map[string]any{
		"type":    "session.update",
		"session": sess,
	})
}

func validateHunyuanSessionConfig(cfg *live.SessionConfig) error {
	if !cfg.InputAudio.IsZero() && (cfg.InputAudio.Codec != live.AudioCodecPCM16 || cfg.InputAudio.SampleRate != 16000 || cfg.InputAudio.Channels != 1) {
		return fmt.Errorf("%w: hy-realtime requires 16kHz mono pcm16 input", live.ErrInvalidAudioFormat)
	}
	if !cfg.OutputAudio.IsZero() && (cfg.OutputAudio.Codec != live.AudioCodecPCM16 || cfg.OutputAudio.SampleRate != 24000 || cfg.OutputAudio.Channels != 1) {
		return fmt.Errorf("%w: hy-realtime requires 24kHz mono pcm16 output", live.ErrInvalidAudioFormat)
	}
	if cfg.ToolChoice != "" && cfg.ToolChoice != "auto" && cfg.ToolChoice != "none" {
		return fmt.Errorf("%w: hy-realtime tool_choice only supports auto or none, got %q", live.ErrUnsupported, cfg.ToolChoice)
	}
	return nil
}

func resolveHunyuanVADMode(vad *live.VADConfig) (live.VADMode, error) {
	if vad == nil || vad.Mode == "" {
		return live.VADModeServerDuplex, nil
	}
	switch vad.Mode {
	case live.VADModeSemantic:
		return live.VADModeServerDuplex, nil
	case live.VADModeServer, live.VADModeServerDuplex, live.VADModeNone:
		return vad.Mode, nil
	default:
		return "", fmt.Errorf("%w: unsupported hy-realtime vad mode %q", live.ErrUnsupported, vad.Mode)
	}
}

func buildHunyuanSessionBody(cfg *live.SessionConfig, vadMode live.VADMode) map[string]any {
	modalities := []string{"audio"}
	if len(cfg.Modalities) > 0 {
		modalities = make([]string, len(cfg.Modalities))
		for i, m := range cfg.Modalities {
			modalities[i] = string(m)
		}
	}
	voice := cfg.Voice
	if voice == "" {
		voice = hunyuanDefaultVoice
	}
	audioIn := map[string]any{
		"format":         map[string]any{"type": "audio/pcm", "rate": 16000},
		"turn_detection": map[string]any{"type": string(vadMode)},
	}
	if cfg.EnableInputTranscript != nil {
		if *cfg.EnableInputTranscript {
			audioIn["transcription"] = map[string]any{"model": "server_asr"}
		} else {
			audioIn["transcription"] = nil
		}
	} else if vadMode != live.VADModeNone {
		audioIn["transcription"] = map[string]any{"model": "server_asr"}
	}

	sess := map[string]any{
		"type":              "realtime",
		"output_modalities": modalities,
		"audio": map[string]any{
			"input": audioIn,
			"output": map[string]any{
				"format": map[string]any{"type": "audio/pcm", "rate": 24000},
				"voice":  voice,
			},
		},
	}
	if strings.TrimSpace(cfg.Instructions) != "" {
		sess["instructions"] = cfg.Instructions
	}
	if cfg.ToolChoice != "" {
		sess["tool_choice"] = cfg.ToolChoice
	}
	if cfg.Greeting != nil && cfg.Greeting.Enable {
		sess["greeting_config"] = map[string]any{
			"enable":  true,
			"content": cfg.Greeting.Content,
		}
	}
	for k, v := range cfg.Extra {
		sess[k] = v
	}
	return sess
}

func buildHunyuanTools(tools []tool.Tool, enableWebSearch bool) ([]map[string]any, error) {
	var out []map[string]any
	if enableWebSearch {
		out = append(out, map[string]any{"type": hunyuanWebSearchReserved})
	}
	for _, fn := range encodeFunctionTools(tools) {
		if fn["name"] == hunyuanWebSearchReserved {
			return nil, fmt.Errorf("%w: hy-realtime reserves tool name %q for managed web search", live.ErrUnsupported, hunyuanWebSearchReserved)
		}
		out = append(out, fn)
	}
	return out, nil
}

// EncodeInput implements Dialect.
func (d *HunyuanDialect) EncodeInput(in live.Input) ([][]byte, error) {
	switch {
	case in.Audio != nil:
		if !in.Audio.Format.IsZero() && (in.Audio.Format.Codec != live.AudioCodecPCM16 || in.Audio.Format.SampleRate != 16000 || in.Audio.Format.Channels != 1) {
			return nil, fmt.Errorf("%w: hy-realtime input audio must be 16kHz mono pcm16", live.ErrInvalidAudioFormat)
		}
		d.audioStarted.Store(true)
		b, err := json.Marshal(map[string]any{
			"type":  "input_audio_buffer.append",
			"audio": base64.StdEncoding.EncodeToString(in.Audio.Data),
		})
		return [][]byte{b}, err
	case in.Video != nil:
		return nil, fmt.Errorf("%w: hy-realtime does not support video frames", live.ErrUnsupported)
	case in.Message != nil:
		for _, p := range in.Message.ContentParts {
			if p.Type == model.ContentTypeImage || p.Type == model.ContentTypeVideo || p.Type == model.ContentTypeAudio {
				return nil, fmt.Errorf("%w: hy-realtime does not support %s message items", live.ErrUnsupported, p.Type)
			}
		}
		// Under server VAD, do not send response.create (returns response_create_not_allowed).
		trigger := !d.serverVAD.Load()
		return encodeOpenAIMessageItem(*in.Message, trigger)
	case in.ToolResult != nil:
		// hy-realtime automatically resumes the active response after function_call_output.
		// Client MUST NOT send response.create here.
		b, err := json.Marshal(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"type":    "function_call_output",
				"call_id": in.ToolResult.CallID,
				"output":  in.ToolResult.Output,
			},
		})
		return [][]byte{b}, err
	case in.Interrupt != nil:
		// hy-realtime supports response.cancel (no conversation.item.truncate).
		b, err := json.Marshal(map[string]any{"type": "response.cancel"})
		return [][]byte{b}, err
	case in.DeleteItemID != "":
		b, err := json.Marshal(map[string]any{"type": "conversation.item.delete", "item_id": in.DeleteItemID})
		return [][]byte{b}, err
	case in.CommitTurn:
		if d.serverVAD.Load() {
			return nil, nil
		}
		c, err := json.Marshal(map[string]any{"type": "input_audio_buffer.commit"})
		if err != nil {
			return nil, err
		}
		r, err := json.Marshal(map[string]any{"type": "response.create"})
		return [][]byte{c, r}, err
	case in.DelegationUpdate != nil:
		// Inject asynchronous background agent result as an assistant/user context item.
		// Note: hy-realtime allows assistant items after audio upload without dropping them.
		itemBytes, err := json.Marshal(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"type":    "message",
				"role":    "assistant",
				"content": []map[string]any{{"type": "output_text", "text": in.DelegationUpdate.Instructions}},
			},
		})
		return [][]byte{itemBytes}, err
	default:
		return nil, live.ErrEmptyInput
	}
}

// EncodeSessionPatch implements Dialect.
func (d *HunyuanDialect) EncodeSessionPatch(patch live.SessionPatch) ([]byte, error) {
	if patch.ToolChoice != nil && *patch.ToolChoice != "auto" && *patch.ToolChoice != "none" {
		return nil, fmt.Errorf("%w: hy-realtime tool_choice only supports auto or none", live.ErrUnsupported)
	}
	return (&OpenAIRealtimeDialect{}).EncodeSessionPatch(patch)
}

// DecodeServerEvent implements Dialect with hy-realtime extensions and full-replace user ASR semantics.
func (d *HunyuanDialect) DecodeServerEvent(raw []byte) ([]*live.Event, error) {
	var ext struct {
		Type       string   `json:"type"`
		ResponseID string   `json:"response_id"`
		CallID     string   `json:"call_id"`
		ItemID     string   `json:"item_id"`
		Status     string   `json:"status"`
		Queries    []string `json:"queries"`
		Output     string   `json:"output"`
		LatencyMs  int64    `json:"latency_ms"`
		ErrorCode  string   `json:"error_code"`
	}
	if err := json.Unmarshal(raw, &ext); err != nil {
		return nil, err
	}
	now := time.Now()
	switch ext.Type {
	case "input_audio_buffer.speech_paused":
		return []*live.Event{{Type: live.EventVADSpeechPaused, ItemID: ext.ItemID, Timestamp: now}}, nil
	case "response.web_search_call.in_progress",
		"response.web_search_call.searching",
		"response.web_search_call.completed",
		"response.web_search_call.failed",
		"response.web_search_call.cancelled":
		status := strings.TrimPrefix(ext.Type, "response.web_search_call.")
		return []*live.Event{{
			Type:       live.EventWebSearchProgress,
			ResponseID: ext.ResponseID,
			Timestamp:  now,
			WebSearch: &live.WebSearchProgress{
				CallID:    ext.CallID,
				Status:    status,
				Queries:   ext.Queries,
				LatencyMs: ext.LatencyMs,
				ErrorCode: ext.ErrorCode,
			},
		}}, nil
	case "conversation.function_call_output.done":
		return []*live.Event{{
			Type:       live.EventWebSearchProgress,
			ResponseID: ext.ResponseID,
			Timestamp:  now,
			WebSearch: &live.WebSearchProgress{
				CallID:    ext.CallID,
				Status:    ext.Status,
				Output:    ext.Output,
				LatencyMs: ext.LatencyMs,
			},
		}}, nil
	case "debug.timing":
		return nil, nil
	default:
		// Pass replaceUserTranscriptDelta=true per hy-realtime §4.3.
		return decodeOpenAICommonEvent(raw, true)
	}
}
