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
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// OpenAIRealtimeDialect implements OpenAI Realtime API (/v1/realtime) GA protocol.
type OpenAIRealtimeDialect struct{}

// NewOpenAIRealtimeDialect creates a Dialect for OpenAI Realtime API (/v1/realtime).
func NewOpenAIRealtimeDialect() *OpenAIRealtimeDialect {
	return &OpenAIRealtimeDialect{}
}

// Name implements Dialect.
func (d *OpenAIRealtimeDialect) Name() string { return "openai-realtime" }

// Capabilities implements Dialect.
func (d *OpenAIRealtimeDialect) Capabilities() live.Capabilities {
	return live.Capabilities{
		InputAudioFormats: []live.AudioFormat{
			live.PCM24kMono,
			{Codec: live.AudioCodecPCMU, SampleRate: 8000, Channels: 1},
			{Codec: live.AudioCodecPCMA, SampleRate: 8000, Channels: 1},
		},
		OutputAudioFormats: []live.AudioFormat{
			live.PCM24kMono,
			{Codec: live.AudioCodecPCMU, SampleRate: 8000, Channels: 1},
			{Codec: live.AudioCodecPCMA, SampleRate: 8000, Channels: 1},
		},
		VideoInputMode:   live.VideoInputDiscreteImage,
		FullDuplex:       false,
		SupportsTruncate: true,
		SupportsTools:    true,
		SupportsWebRTC:   true,
	}
}

// BuildHandshake implements Dialect.
func (d *OpenAIRealtimeDialect) BuildHandshake(
	baseURL, apiKey, modelName string,
	_ *live.SessionConfig,
	_ *options,
) (HandshakeTarget, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return HandshakeTarget{}, fmt.Errorf("parse realtime base url: %w", err)
	}
	q := u.Query()
	if modelName != "" && q.Get("model") == "" {
		q.Set("model", modelName)
	}
	u.RawQuery = q.Encode()

	h := make(http.Header)
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
	return HandshakeTarget{URL: u.String(), Headers: h}, nil
}

// InitSession implements Dialect.
func (d *OpenAIRealtimeDialect) InitSession(
	ctx context.Context,
	_ string,
	cfg *live.SessionConfig,
	send SendRawFunc,
	recv RecvRawFunc,
) (*live.Event, error) {
	// Wait for initial session.created from OpenAI server.
	raw, err := recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("openai realtime wait session.created: %w", err)
	}
	var initEnv struct {
		Type    string `json:"type"`
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
		Error *live.ErrorDetail `json:"error"`
	}
	if err := json.Unmarshal(raw, &initEnv); err != nil {
		return nil, fmt.Errorf("openai realtime decode init event: %w", err)
	}
	if initEnv.Type == "error" && initEnv.Error != nil {
		return nil, fmt.Errorf("openai realtime error (%s): %s", initEnv.Error.Code, initEnv.Error.Message)
	}

	if updateBytes, ok, err := d.buildSessionUpdate(cfg); err != nil {
		return nil, err
	} else if ok {
		if err := send(ctx, updateBytes); err != nil {
			return nil, fmt.Errorf("openai realtime send session.update: %w", err)
		}
	}

	for _, msg := range cfg.History {
		frames, err := encodeOpenAIMessageItem(msg, false)
		if err != nil {
			return nil, err
		}
		for _, f := range frames {
			if err := send(ctx, f); err != nil {
				return nil, fmt.Errorf("openai realtime inject history: %w", err)
			}
		}
	}

	return &live.Event{
		Type:      live.EventSessionReady,
		SessionID: initEnv.Session.ID,
		Timestamp: time.Now(),
	}, nil
}

func (d *OpenAIRealtimeDialect) buildSessionUpdate(cfg *live.SessionConfig) ([]byte, bool, error) {
	sess := map[string]any{"type": "realtime"}
	changed := false
	if cfg.Instructions != "" {
		sess["instructions"] = cfg.Instructions
		changed = true
	}
	if len(cfg.Modalities) > 0 {
		mods := make([]string, len(cfg.Modalities))
		for i, m := range cfg.Modalities {
			mods[i] = string(m)
		}
		sess["output_modalities"] = mods
		changed = true
	}
	audioCfg := buildOpenAIAudioConfig(cfg)
	if len(audioCfg) > 0 {
		sess["audio"] = audioCfg
		changed = true
	}
	if tools := encodeFunctionTools(cfg.Tools); len(tools) > 0 {
		sess["tools"] = tools
		changed = true
	}
	if cfg.ToolChoice != "" {
		sess["tool_choice"] = cfg.ToolChoice
		changed = true
	}
	for k, v := range cfg.Extra {
		sess[k] = v
		changed = true
	}
	if !changed {
		return nil, false, nil
	}
	b, err := json.Marshal(map[string]any{"type": "session.update", "session": sess})
	return b, true, err
}

func buildOpenAIAudioConfig(cfg *live.SessionConfig) map[string]any {
	audio := make(map[string]any)
	in := make(map[string]any)
	if !cfg.InputAudio.IsZero() {
		in["format"] = openAIAudioFormat(cfg.InputAudio)
	}
	if cfg.VAD != nil {
		if cfg.VAD.Mode == live.VADModeNone {
			in["turn_detection"] = nil
		} else if cfg.VAD.Mode != "" {
			td := map[string]any{"type": string(cfg.VAD.Mode)}
			if cfg.VAD.Threshold > 0 {
				td["threshold"] = cfg.VAD.Threshold
			}
			if cfg.VAD.PrefixPaddingMs > 0 {
				td["prefix_padding_ms"] = cfg.VAD.PrefixPaddingMs
			}
			if cfg.VAD.SilenceDurationMs > 0 {
				td["silence_duration_ms"] = cfg.VAD.SilenceDurationMs
			}
			in["turn_detection"] = td
		}
	}
	if cfg.EnableInputTranscript != nil && *cfg.EnableInputTranscript {
		in["transcription"] = map[string]any{"model": "gpt-4o-mini-transcribe"}
	}
	if len(in) > 0 {
		audio["input"] = in
	}

	out := make(map[string]any)
	if !cfg.OutputAudio.IsZero() {
		out["format"] = openAIAudioFormat(cfg.OutputAudio)
	}
	if cfg.Voice != "" {
		out["voice"] = cfg.Voice
	}
	if len(out) > 0 {
		audio["output"] = out
	}
	return audio
}

func openAIAudioFormat(f live.AudioFormat) map[string]any {
	switch f.Codec {
	case live.AudioCodecPCMU:
		return map[string]any{"type": "audio/pcmu"}
	case live.AudioCodecPCMA:
		return map[string]any{"type": "audio/pcma"}
	default:
		rate := f.SampleRate
		if rate <= 0 {
			rate = 24000
		}
		return map[string]any{"type": "audio/pcm", "rate": rate}
	}
}

// EncodeInput implements Dialect.
func (d *OpenAIRealtimeDialect) EncodeInput(in live.Input) ([][]byte, error) {
	switch {
	case in.Audio != nil:
		b, err := json.Marshal(map[string]any{
			"type":  "input_audio_buffer.append",
			"audio": base64.StdEncoding.EncodeToString(in.Audio.Data),
		})
		return [][]byte{b}, err
	case in.Video != nil:
		mime := in.Video.MIMEType
		if mime == "" {
			mime = "image/jpeg"
		}
		dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(in.Video.Data)
		b, err := json.Marshal(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_image", "image_url": dataURL},
				},
			},
		})
		return [][]byte{b}, err
	case in.Message != nil:
		return encodeOpenAIMessageItem(*in.Message, true)
	case in.ToolResult != nil:
		itemBytes, err := json.Marshal(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"type":    "function_call_output",
				"call_id": in.ToolResult.CallID,
				"output":  in.ToolResult.Output,
			},
		})
		if err != nil {
			return nil, err
		}
		respBytes, err := json.Marshal(map[string]any{"type": "response.create"})
		return [][]byte{itemBytes, respBytes}, err
	case in.Interrupt != nil:
		return encodeOpenAIInterrupt(in.Interrupt)
	case in.DeleteItemID != "":
		b, err := json.Marshal(map[string]any{"type": "conversation.item.delete", "item_id": in.DeleteItemID})
		return [][]byte{b}, err
	case in.CommitTurn:
		c, err := json.Marshal(map[string]any{"type": "input_audio_buffer.commit"})
		if err != nil {
			return nil, err
		}
		r, err := json.Marshal(map[string]any{"type": "response.create"})
		return [][]byte{c, r}, err
	case in.DelegationUpdate != nil:
		msg := model.NewUserMessage("[System Update] " + in.DelegationUpdate.Instructions)
		return encodeOpenAIMessageItem(msg, in.DelegationUpdate.Final)
	case in.AudioStreamEnd:
		b, err := json.Marshal(map[string]any{"type": "input_audio_buffer.commit"})
		return [][]byte{b}, err
	default:
		return nil, live.ErrEmptyInput
	}
}

func encodeOpenAIInterrupt(sig *live.InterruptSignal) ([][]byte, error) {
	var frames [][]byte
	cancelBytes, err := json.Marshal(map[string]any{"type": "response.cancel"})
	if err != nil {
		return nil, err
	}
	frames = append(frames, cancelBytes)
	if sig.ItemID != "" && sig.PlaybackOffset >= 0 {
		truncBytes, err := json.Marshal(map[string]any{
			"type":          "conversation.item.truncate",
			"item_id":       sig.ItemID,
			"content_index": sig.ContentIndex,
			"audio_end_ms":  sig.PlaybackOffset.Milliseconds(),
		})
		if err != nil {
			return nil, err
		}
		frames = append(frames, truncBytes)
	}
	return frames, nil
}

func encodeOpenAIMessageItem(msg model.Message, triggerResponse bool) ([][]byte, error) {
	role := string(msg.Role)
	if role == "" {
		role = "user"
	}
	textType := "input_text"
	if role == "assistant" {
		textType = "output_text"
	}
	var content []map[string]any
	if strings.TrimSpace(msg.Content) != "" {
		content = append(content, map[string]any{"type": textType, "text": msg.Content})
	}
	for _, part := range msg.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text != nil {
				content = append(content, map[string]any{"type": textType, "text": *part.Text})
			}
		case model.ContentTypeImage:
			if part.Image != nil {
				imgURL := part.Image.URL
				if imgURL == "" && len(part.Image.Data) > 0 {
					fmtStr := part.Image.Format
					if fmtStr == "" {
						fmtStr = "jpeg"
					}
					if !strings.HasPrefix(fmtStr, "image/") {
						fmtStr = "image/" + fmtStr
					}
					imgURL = "data:" + fmtStr + ";base64," + base64.StdEncoding.EncodeToString(part.Image.Data)
				}
				if imgURL != "" {
					content = append(content, map[string]any{"type": "input_image", "image_url": imgURL})
				}
			}
		}
	}
	if len(content) == 0 {
		return nil, nil
	}
	itemBytes, err := json.Marshal(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type":    "message",
			"role":    role,
			"content": content,
		},
	})
	if err != nil {
		return nil, err
	}
	frames := [][]byte{itemBytes}
	if triggerResponse {
		respBytes, err := json.Marshal(map[string]any{"type": "response.create"})
		if err != nil {
			return nil, err
		}
		frames = append(frames, respBytes)
	}
	return frames, nil
}

// EncodeSessionPatch implements Dialect.
func (d *OpenAIRealtimeDialect) EncodeSessionPatch(patch live.SessionPatch) ([]byte, error) {
	sess := map[string]any{"type": "realtime"}
	changed := false
	if patch.Instructions != nil {
		sess["instructions"] = *patch.Instructions
		changed = true
	}
	if len(patch.Modalities) > 0 {
		mods := make([]string, len(patch.Modalities))
		for i, m := range patch.Modalities {
			mods[i] = string(m)
		}
		sess["output_modalities"] = mods
		changed = true
	}
	if patch.Voice != nil {
		sess["audio"] = map[string]any{"output": map[string]any{"voice": *patch.Voice}}
		changed = true
	}
	if patch.ToolsSet {
		tools := encodeFunctionTools(patch.Tools)
		if tools == nil {
			tools = []map[string]any{}
		}
		sess["tools"] = tools
		changed = true
	}
	if patch.ToolChoice != nil {
		sess["tool_choice"] = *patch.ToolChoice
		changed = true
	}
	for k, v := range patch.Extra {
		sess[k] = v
		changed = true
	}
	if !changed {
		return nil, nil
	}
	return json.Marshal(map[string]any{"type": "session.update", "session": sess})
}

// DecodeServerEvent implements Dialect.
func (d *OpenAIRealtimeDialect) DecodeServerEvent(raw []byte) ([]*live.Event, error) {
	return decodeOpenAICommonEvent(raw, false)
}

type openAIWireEvent struct {
	Type       string `json:"type"`
	EventID    string `json:"event_id"`
	ResponseID string `json:"response_id"`
	ItemID     string `json:"item_id"`
	CallID     string `json:"call_id"`
	Name       string `json:"name"`
	Arguments  string `json:"arguments"`
	Delta      string `json:"delta"`
	Text       string `json:"text"`
	Transcript string `json:"transcript"`
	Session    *struct {
		ID string `json:"id"`
	} `json:"session"`
	Response *struct {
		ID            string            `json:"id"`
		Status        string            `json:"status"`
		StatusDetails flexStatusDetails `json:"status_details"`
		Usage         *wireUsage        `json:"usage"`
	} `json:"response"`
	Error *live.ErrorDetail `json:"error"`
}

func decodeOpenAICommonEvent(raw []byte, replaceUserTranscriptDelta bool) ([]*live.Event, error) {
	var env openAIWireEvent
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	now := time.Now()
	switch env.Type {
	case "session.created":
		ev := &live.Event{Type: live.EventSessionReady, Timestamp: now}
		if env.Session != nil {
			ev.SessionID = env.Session.ID
		}
		return []*live.Event{ev}, nil
	case "session.updated":
		ev := &live.Event{Type: live.EventSessionUpdated, Timestamp: now}
		if env.Session != nil {
			ev.SessionID = env.Session.ID
		}
		return []*live.Event{ev}, nil
	case "input_audio_buffer.speech_started":
		return []*live.Event{{Type: live.EventVADSpeechStarted, ItemID: env.ItemID, Timestamp: now}}, nil
	case "input_audio_buffer.speech_stopped":
		return []*live.Event{{Type: live.EventVADSpeechStopped, ItemID: env.ItemID, Timestamp: now}}, nil
	case "response.output_audio.delta", "response.audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(env.Delta)
		if err != nil {
			return nil, fmt.Errorf("decode audio delta: %w", err)
		}
		return []*live.Event{{
			Type:       live.EventAudioDelta,
			ResponseID: env.ResponseID,
			ItemID:     env.ItemID,
			Timestamp:  now,
			Audio:      &live.AudioFrame{Data: pcm, Format: live.PCM24kMono, Timestamp: now},
		}}, nil
	case "response.output_audio_transcript.delta", "response.audio_transcript.delta":
		return []*live.Event{{
			Type:       live.EventTranscriptDelta,
			ResponseID: env.ResponseID,
			ItemID:     env.ItemID,
			Timestamp:  now,
			Transcript: &live.TranscriptDelta{ItemID: env.ItemID, Role: model.RoleAssistant, Text: env.Delta},
		}}, nil
	case "response.output_audio_transcript.done", "response.audio_transcript.done":
		return []*live.Event{{
			Type:       live.EventTranscriptDelta,
			ResponseID: env.ResponseID,
			ItemID:     env.ItemID,
			Timestamp:  now,
			Transcript: &live.TranscriptDelta{ItemID: env.ItemID, Role: model.RoleAssistant, Text: env.Transcript, Replace: true, Final: true},
		}}, nil
	case "response.output_text.delta", "response.text.delta":
		return []*live.Event{{
			Type:       live.EventTextDelta,
			ResponseID: env.ResponseID,
			ItemID:     env.ItemID,
			Text:       env.Delta,
			Timestamp:  now,
		}}, nil
	case "conversation.item.input_audio_transcription.delta":
		return []*live.Event{{
			Type:      live.EventTranscriptDelta,
			ItemID:    env.ItemID,
			Timestamp: now,
			Transcript: &live.TranscriptDelta{
				ItemID:  env.ItemID,
				Role:    model.RoleUser,
				Text:    env.Delta,
				Replace: replaceUserTranscriptDelta,
			},
		}}, nil
	case "conversation.item.input_audio_transcription.completed":
		return []*live.Event{{
			Type:      live.EventTranscriptDelta,
			ItemID:    env.ItemID,
			Timestamp: now,
			Transcript: &live.TranscriptDelta{
				ItemID:  env.ItemID,
				Role:    model.RoleUser,
				Text:    env.Transcript,
				Replace: true,
				Final:   true,
			},
		}}, nil
	case "response.function_call_arguments.done", "conversation.function_call_arguments.done":
		return []*live.Event{{
			Type:       live.EventToolCall,
			ResponseID: env.ResponseID,
			ItemID:     env.ItemID,
			Timestamp:  now,
			ToolCall: &live.ToolCall{
				CallID:    env.CallID,
				ItemID:    env.ItemID,
				Name:      env.Name,
				Arguments: env.Arguments,
			},
		}}, nil
	case "response.done":
		return decodeOpenAIResponseDone(&env, now), nil
	case "response.cancelled":
		return []*live.Event{{Type: live.EventInterrupted, ResponseID: env.ResponseID, Timestamp: now}}, nil
	case "error":
		detail := env.Error
		if detail == nil {
			detail = &live.ErrorDetail{Message: "unknown realtime error"}
		}
		return []*live.Event{{Type: live.EventError, Timestamp: now, Error: detail}}, nil
	default:
		return nil, nil
	}
}

func decodeOpenAIResponseDone(env *openAIWireEvent, now time.Time) []*live.Event {
	var out []*live.Event
	var respID, status, detail string
	if env.Response != nil {
		respID = env.Response.ID
		status = env.Response.Status
		detail = string(env.Response.StatusDetails)
		if env.Response.Usage != nil {
			out = append(out, &live.Event{
				Type:       live.EventUsage,
				ResponseID: respID,
				Timestamp:  now,
				Usage:      env.Response.Usage.toLiveUsage(),
			})
		}
	}
	if status == "cancelled" {
		out = append(out, &live.Event{
			Type:         live.EventInterrupted,
			ResponseID:   respID,
			Status:       status,
			StatusDetail: detail,
			Timestamp:    now,
		})
		return out
	}
	out = append(out, &live.Event{
		Type:         live.EventTurnComplete,
		ResponseID:   respID,
		Status:       status,
		StatusDetail: detail,
		Timestamp:    now,
	})
	return out
}
