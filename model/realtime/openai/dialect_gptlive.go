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
	"time"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// GPTLiveDialect implements OpenAI GPT-Live API (/v1/live/sessions) for
// full-duplex voice/video front-end sessions with backend delegation (gpt-live-1 / 1.2).
type GPTLiveDialect struct{}

// NewGPTLiveDialect creates a Dialect for OpenAI GPT-Live (/v1/live/sessions).
func NewGPTLiveDialect() *GPTLiveDialect {
	return &GPTLiveDialect{}
}

// Name implements Dialect.
func (d *GPTLiveDialect) Name() string { return "openai-gpt-live" }

// Capabilities implements Dialect.
func (d *GPTLiveDialect) Capabilities() live.Capabilities {
	return live.Capabilities{
		InputAudioFormats:  []live.AudioFormat{live.PCM24kMono},
		OutputAudioFormats: []live.AudioFormat{live.PCM24kMono},
		VideoInputMode:     live.VideoInputWebRTCTrack,
		FullDuplex:         true,
		SupportsDelegation: true,
		SupportsTools:      true,
		SupportsWebRTC:     true,
	}
}

// BuildHandshake implements Dialect.
func (d *GPTLiveDialect) BuildHandshake(
	baseURL, apiKey, _ string,
	_ *live.SessionConfig,
	_ *options,
) (HandshakeTarget, error) {
	h := make(http.Header)
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
	return HandshakeTarget{URL: baseURL, Headers: h}, nil
}

// InitSession sends the mandatory session.start frame and waits for session.started.
func (d *GPTLiveDialect) InitSession(
	ctx context.Context,
	modelName string,
	cfg *live.SessionConfig,
	send SendRawFunc,
	recv RecvRawFunc,
) (*live.Event, error) {
	startPayload := buildGPTLiveSessionStart(modelName, cfg)
	b, err := json.Marshal(startPayload)
	if err != nil {
		return nil, err
	}
	if err := send(ctx, b); err != nil {
		return nil, fmt.Errorf("gpt-live send session.start: %w", err)
	}

	raw, err := recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("gpt-live wait session.started: %w", err)
	}
	var ack struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
		Session   *struct {
			ID string `json:"id"`
		} `json:"session"`
		Error *live.ErrorDetail `json:"error"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return nil, fmt.Errorf("gpt-live decode session.started: %w", err)
	}
	if ack.Type == "error" && ack.Error != nil {
		return nil, fmt.Errorf("gpt-live error (%s): %s", ack.Error.Code, ack.Error.Message)
	}
	if ack.Type != "session.started" && ack.Type != "session.created" {
		return nil, fmt.Errorf("gpt-live unexpected init event %q", ack.Type)
	}
	sid := ack.SessionID
	if sid == "" && ack.Session != nil {
		sid = ack.Session.ID
	}
	return &live.Event{
		Type:      live.EventSessionReady,
		SessionID: sid,
		Timestamp: time.Now(),
	}, nil
}

func buildGPTLiveSessionStart(modelName string, cfg *live.SessionConfig) map[string]any {
	sess := map[string]any{
		"model": modelName,
	}
	if cfg.Instructions != "" {
		sess["instructions"] = cfg.Instructions
	}
	rate := cfg.InputAudio.SampleRate
	if rate <= 0 {
		rate = 24000
	}
	audio := map[string]any{
		"format": map[string]any{"type": "audio/pcm", "rate": rate},
	}
	if cfg.Voice != "" {
		audio["output"] = map[string]any{"voice": cfg.Voice}
	}
	sess["audio"] = audio

	if cfg.Delegation != nil && cfg.Delegation.Mode != live.DelegationModeNone {
		dlg := map[string]any{"type": string(cfg.Delegation.Mode)}
		if cfg.Delegation.Mode == live.DelegationModeResponses {
			respCfg := map[string]any{}
			if cfg.Delegation.BackendModel != "" {
				respCfg["model"] = cfg.Delegation.BackendModel
			}
			if cfg.Delegation.BackendInstructions != "" {
				respCfg["instructions"] = cfg.Delegation.BackendInstructions
			}
			if tools := encodeFunctionTools(cfg.Tools); len(tools) > 0 {
				respCfg["tools"] = tools
			}
			dlg["responses"] = respCfg
		}
		sess["delegation"] = dlg
	}
	for k, v := range cfg.Extra {
		sess[k] = v
	}
	return map[string]any{
		"type":    "session.start",
		"session": sess,
	}
}

// EncodeInput implements Dialect.
func (d *GPTLiveDialect) EncodeInput(in live.Input) ([][]byte, error) {
	switch {
	case in.Audio != nil:
		b, err := json.Marshal(map[string]any{
			"type":  "session.input_audio.append",
			"audio": base64.StdEncoding.EncodeToString(in.Audio.Data),
		})
		return [][]byte{b}, err
	case in.Video != nil:
		return nil, fmt.Errorf("%w: gpt-live WebSocket does not accept raw video frames; use WebRTC video track via NegotiateSDP", live.ErrUnsupported)
	case in.DelegationUpdate != nil:
		b, err := json.Marshal(map[string]any{
			"type":         "session.instructions.append",
			"instructions": in.DelegationUpdate.Instructions,
		})
		return [][]byte{b}, err
	case in.Message != nil:
		b, err := json.Marshal(map[string]any{
			"type":         "session.instructions.append",
			"instructions": in.Message.Content,
		})
		return [][]byte{b}, err
	case in.Interrupt != nil:
		b, err := json.Marshal(map[string]any{"type": "response.cancel"})
		return [][]byte{b}, err
	case in.ToolResult != nil:
		b, err := json.Marshal(map[string]any{
			"type":         "session.instructions.append",
			"instructions": fmt.Sprintf("Tool %s result (call_id=%s): %s", in.ToolResult.Name, in.ToolResult.CallID, in.ToolResult.Output),
		})
		return [][]byte{b}, err
	case in.CommitTurn:
		return nil, nil
	default:
		return nil, live.ErrEmptyInput
	}
}

// EncodeSessionPatch implements Dialect.
func (d *GPTLiveDialect) EncodeSessionPatch(patch live.SessionPatch) ([]byte, error) {
	if patch.Instructions != nil && len(patch.Extra) == 0 && patch.Voice == nil {
		return json.Marshal(map[string]any{
			"type":         "session.instructions.append",
			"instructions": *patch.Instructions,
		})
	}
	sess := map[string]any{}
	if patch.Voice != nil {
		sess["audio"] = map[string]any{"output": map[string]any{"voice": *patch.Voice}}
	}
	for k, v := range patch.Extra {
		sess[k] = v
	}
	if len(sess) == 0 {
		return nil, nil
	}
	return json.Marshal(map[string]any{"type": "session.update", "session": sess})
}

// DecodeServerEvent implements Dialect.
func (d *GPTLiveDialect) DecodeServerEvent(raw []byte) ([]*live.Event, error) {
	var env struct {
		Type       string `json:"type"`
		SessionID  string `json:"session_id"`
		ResponseID string `json:"response_id"`
		ItemID     string `json:"item_id"`
		Delta      string `json:"delta"`
		Transcript string `json:"transcript"`
		Delegation *struct {
			CallID string `json:"call_id"`
			Status string `json:"status"`
			Intent string `json:"intent"`
		} `json:"delegation"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	now := time.Now()
	switch env.Type {
	case "session.started":
		return []*live.Event{{Type: live.EventSessionReady, SessionID: env.SessionID, Timestamp: now}}, nil
	case "session.output_audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(env.Delta)
		if err != nil {
			return nil, fmt.Errorf("gpt-live decode output audio: %w", err)
		}
		return []*live.Event{{
			Type:       live.EventAudioDelta,
			SessionID:  env.SessionID,
			ResponseID: env.ResponseID,
			ItemID:     env.ItemID,
			Timestamp:  now,
			Audio:      &live.AudioFrame{Data: pcm, Format: live.PCM24kMono, Timestamp: now},
		}}, nil
	case "session.output_audio_transcript.delta":
		return []*live.Event{{
			Type:       live.EventTranscriptDelta,
			SessionID:  env.SessionID,
			ResponseID: env.ResponseID,
			ItemID:     env.ItemID,
			Timestamp:  now,
			Transcript: &live.TranscriptDelta{ItemID: env.ItemID, Role: model.RoleAssistant, Text: env.Delta},
		}}, nil
	case "session.input_audio_transcription.completed":
		return []*live.Event{{
			Type:       live.EventTranscriptDelta,
			SessionID:  env.SessionID,
			ItemID:     env.ItemID,
			Timestamp:  now,
			Transcript: &live.TranscriptDelta{ItemID: env.ItemID, Role: model.RoleUser, Text: env.Transcript, Replace: true, Final: true},
		}}, nil
	case "session.delegation.created":
		if env.Delegation == nil {
			return nil, nil
		}
		return []*live.Event{{
			Type:      live.EventDelegationRequested,
			SessionID: env.SessionID,
			Timestamp: now,
			Delegation: &live.DelegationRequest{
				CallID:    env.Delegation.CallID,
				SessionID: env.SessionID,
				Status:    env.Delegation.Status,
				Intent:    env.Delegation.Intent,
			},
		}}, nil
	default:
		return decodeOpenAICommonEvent(raw, false)
	}
}
