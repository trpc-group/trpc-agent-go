//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

type bridgeClientFrame struct {
	Type       string          `json:"type"`
	Audio      string          `json:"audio,omitempty"`
	SampleRate int             `json:"sample_rate,omitempty"`
	Data       string          `json:"data,omitempty"`
	Frame      string          `json:"frame,omitempty"`
	MIMEType   string          `json:"mime_type,omitempty"`
	ItemID     string          `json:"item_id,omitempty"`
	AudioEndMs int64           `json:"audio_end_ms,omitempty"`
	Session    json.RawMessage `json:"session,omitempty"`
	Item       json.RawMessage `json:"item,omitempty"`
}

func (s *Server) serveBridge(ctx context.Context, conn *websocket.Conn, r *http.Request, userID string) {
	sessionID := r.URL.Query().Get("session_id")
	if sessionID == "" {
		sessionID = "live-" + uuid.NewString()
	}

	runCfg := s.buildRunConfig(r, userID, sessionID)
	ls, events, err := s.opts.liveRunner.RunLive(ctx, userID, sessionID, runCfg)
	if err != nil {
		_ = writeWSJSON(ctx, conn, s.opts.writeTimeout, encodeBridgeError("session_start_failed", err.Error()))
		_ = conn.Close(websocket.StatusInternalError, "failed to start live session")
		return
	}
	defer func() {
		_ = ls.Close()
	}()

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	// Dedicated single writer goroutine streaming live.Event -> WebSocket JSON frames.
	errCh := make(chan map[string]any, 4)
	var writeWg sync.WaitGroup
	writeWg.Add(1)
	go func() {
		defer writeWg.Done()
		defer sessCancel()
		s.bridgeWriteLoop(sessCtx, conn, events, errCh)
	}()

	// Main read loop: reads complete RFC 6455 messages from downstream client.
	for {
		msgType, data, rerr := conn.Read(sessCtx)
		if rerr != nil {
			break
		}
		if msgType != websocket.MessageText {
			continue
		}
		if herr := handleBridgeClientFrame(sessCtx, ls, data); herr != nil {
			if errors.Is(herr, context.Canceled) || errors.Is(herr, live.ErrSessionClosed) {
				break
			}
			select {
			case errCh <- encodeBridgeError("invalid_client_event", herr.Error()):
			default:
			}
		}
	}

	_ = ls.Close()
	sessCancel()
	writeWg.Wait()
}

func (s *Server) buildRunConfig(r *http.Request, userID, sessionID string) live.RunConfig {
	var cfg live.RunConfig
	if s.opts.configBuilder != nil {
		cfg = s.opts.configBuilder(r, userID, sessionID)
	} else {
		cfg = s.opts.defaultRunCfg
	}
	if qModel := r.URL.Query().Get("model"); qModel != "" && cfg.Session.Model == "" {
		cfg.Session.Model = qModel
	}
	if qVoice := r.URL.Query().Get("voice"); qVoice != "" && cfg.Session.Voice == "" {
		cfg.Session.Voice = qVoice
	}
	if cfg.Session.SessionID == "" {
		cfg.Session.SessionID = sessionID
	}
	if cfg.Session.UserID == "" {
		cfg.Session.UserID = userID
	}
	return cfg
}

func (s *Server) bridgeWriteLoop(
	ctx context.Context,
	conn *websocket.Conn,
	events <-chan *live.Event,
	errCh <-chan map[string]any,
) {
	for {
		select {
		case <-ctx.Done():
			return
		case errFrame := <-errCh:
			if err := writeWSJSON(ctx, conn, s.opts.writeTimeout, errFrame); err != nil {
				return
			}
		case ev, ok := <-events:
			if !ok {
				return
			}
			frame := encodeBridgeEvent(ev)
			if frame == nil {
				continue
			}
			if err := writeWSJSON(ctx, conn, s.opts.writeTimeout, frame); err != nil {
				return
			}
		}
	}
}

func handleBridgeClientFrame(ctx context.Context, ls runner.LiveSession, raw []byte) error {
	var f bridgeClientFrame
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("invalid json frame: %w", err)
	}

	switch f.Type {
	case "input_audio_buffer.append":
		pcm, err := base64.StdEncoding.DecodeString(f.Audio)
		if err != nil {
			return fmt.Errorf("decode audio base64: %w", err)
		}
		audioFmt := live.PCM24kMono
		if f.SampleRate > 0 {
			audioFmt.SampleRate = f.SampleRate
		}
		return ls.SendAudio(ctx, live.AudioFrame{
			Data:      pcm,
			Format:    audioFmt,
			Timestamp: time.Now(),
		})
	case "input_video_frame":
		encoded := f.Data
		if encoded == "" {
			encoded = f.Frame
		}
		img, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return fmt.Errorf("decode video base64: %w", err)
		}
		mime := f.MIMEType
		if mime == "" {
			mime = "image/jpeg"
		}
		return ls.SendVideoFrame(ctx, live.VideoFrame{
			Data:      img,
			MIMEType:  mime,
			Timestamp: time.Now(),
		})
	case "conversation.item.create":
		msg, ok := decodeBridgeUserItem(f.Item)
		if !ok {
			return nil
		}
		return ls.SendMessage(ctx, msg)
	case "response.cancel":
		return ls.Interrupt(ctx, 0)
	case "conversation.item.truncate":
		return ls.Interrupt(ctx, time.Duration(f.AudioEndMs)*time.Millisecond)
	case "session.update":
		return applyBridgeSessionPatch(ctx, ls, f.Session)
	default:
		return nil
	}
}

func decodeBridgeUserItem(raw json.RawMessage) (model.Message, bool) {
	if len(raw) == 0 {
		return model.Message{}, false
	}
	var item struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text,omitempty"`
			ImageURL string `json:"image_url,omitempty"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &item); err != nil || len(item.Content) == 0 {
		return model.Message{}, false
	}
	role := model.RoleUser
	if item.Role == string(model.RoleAssistant) {
		role = model.RoleAssistant
	}
	var parts []model.ContentPart
	var textOnly string
	for _, c := range item.Content {
		switch c.Type {
		case "input_text", "text", "output_text":
			t := c.Text
			if textOnly == "" && len(parts) == 0 {
				textOnly = t
			}
			parts = append(parts, model.ContentPart{Type: model.ContentTypeText, Text: &t})
		case "input_image":
			parts = append(parts, model.ContentPart{
				Type:  model.ContentTypeImage,
				Image: &model.Image{URL: c.ImageURL},
			})
		}
	}
	if len(parts) == 1 && parts[0].Type == model.ContentTypeText {
		return model.Message{Role: role, Content: textOnly}, true
	}
	if len(parts) == 0 {
		return model.Message{}, false
	}
	return model.Message{Role: role, ContentParts: parts}, true
}

func applyBridgeSessionPatch(ctx context.Context, ls runner.LiveSession, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var body struct {
		Instructions *string `json:"instructions,omitempty"`
		Voice        *string `json:"voice,omitempty"`
		ToolChoice   *string `json:"tool_choice,omitempty"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	patch := live.SessionPatch{
		Instructions: body.Instructions,
		Voice:        body.Voice,
		ToolChoice:   body.ToolChoice,
	}
	return ls.UpdateSession(ctx, patch)
}

func encodeBridgeEvent(ev *live.Event) map[string]any {
	if ev == nil {
		return nil
	}
	switch ev.Type {
	case live.EventSessionReady:
		return map[string]any{"type": "session.created", "session": map[string]any{"id": ev.SessionID}}
	case live.EventSessionUpdated:
		return map[string]any{"type": "session.updated", "session": map[string]any{"id": ev.SessionID}}
	case live.EventAudioDelta:
		if ev.Audio == nil {
			return nil
		}
		return map[string]any{
			"type":        "response.output_audio.delta",
			"response_id": ev.ResponseID,
			"item_id":     ev.ItemID,
			"sample_rate": ev.Audio.Format.SampleRate,
			"delta":       base64.StdEncoding.EncodeToString(ev.Audio.Data),
		}
	case live.EventTextDelta:
		return map[string]any{
			"type":        "response.output_text.delta",
			"response_id": ev.ResponseID,
			"item_id":     ev.ItemID,
			"delta":       ev.Text,
		}
	case live.EventTranscriptDelta:
		return encodeBridgeTranscriptEvent(ev)
	case live.EventVADSpeechStarted:
		return map[string]any{"type": "input_audio_buffer.speech_started", "item_id": ev.ItemID}
	case live.EventVADSpeechStopped:
		return map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": ev.ItemID}
	case live.EventVADSpeechPaused:
		return map[string]any{"type": "input_audio_buffer.speech_paused", "item_id": ev.ItemID}
	default:
		return encodeBridgeControlEvent(ev)
	}
}

func encodeBridgeTranscriptEvent(ev *live.Event) map[string]any {
	if ev.Transcript == nil {
		return nil
	}
	if ev.Transcript.Role == model.RoleUser {
		if ev.Transcript.Final {
			return map[string]any{
				"type":       "conversation.item.input_audio_transcription.completed",
				"item_id":    ev.Transcript.ItemID,
				"transcript": ev.Transcript.Text,
			}
		}
		return map[string]any{
			"type":    "conversation.item.input_audio_transcription.delta",
			"item_id": ev.Transcript.ItemID,
			"delta":   ev.Transcript.Text,
			"replace": ev.Transcript.Replace,
		}
	}
	if ev.Transcript.Final {
		return map[string]any{
			"type":        "response.output_audio_transcript.done",
			"response_id": ev.ResponseID,
			"item_id":     ev.Transcript.ItemID,
			"transcript":  ev.Transcript.Text,
		}
	}
	return map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": ev.ResponseID,
		"item_id":     ev.Transcript.ItemID,
		"delta":       ev.Transcript.Text,
	}
}

func encodeBridgeControlEvent(ev *live.Event) map[string]any {
	switch ev.Type {
	case live.EventToolCall:
		if ev.ToolCall == nil {
			return nil
		}
		return map[string]any{
			"type":        "response.function_call_arguments.done",
			"response_id": ev.ResponseID,
			"item_id":     ev.ToolCall.ItemID,
			"call_id":     ev.ToolCall.CallID,
			"name":        ev.ToolCall.Name,
			"arguments":   ev.ToolCall.Arguments,
		}
	case live.EventToolResult:
		if ev.ToolResult == nil {
			return nil
		}
		return map[string]any{
			"type":     "response.tool_result",
			"call_id":  ev.ToolResult.CallID,
			"name":     ev.ToolResult.Name,
			"output":   ev.ToolResult.Output,
			"is_error": ev.ToolResult.IsErr,
		}
	case live.EventDelegationRequested:
		if ev.Delegation == nil {
			return nil
		}
		return map[string]any{
			"type":       "session.delegation.created",
			"session_id": ev.SessionID,
			"delegation": ev.Delegation,
		}
	case live.EventWebSearchProgress:
		return map[string]any{
			"type":       "response.web_search_call.progress",
			"web_search": ev.WebSearch,
		}
	case live.EventInterrupted:
		return map[string]any{"type": "response.cancelled", "response_id": ev.ResponseID}
	case live.EventTurnComplete:
		return map[string]any{
			"type": "response.done",
			"response": map[string]any{
				"id":             ev.ResponseID,
				"status":         ev.Status,
				"status_details": ev.StatusDetail,
			},
		}
	case live.EventUsage:
		return map[string]any{"type": "session.usage", "usage": ev.Usage}
	case live.EventGoAway:
		return map[string]any{"type": "session.go_away", "go_away": ev.GoAway}
	case live.EventResumptionUpdate:
		return map[string]any{"type": "session.resumption.updated", "resumption": ev.Resumption}
	case live.EventError:
		if ev.Error == nil {
			return encodeBridgeError("live_error", "unknown error")
		}
		return encodeBridgeError(ev.Error.Code, ev.Error.Message)
	default:
		return nil
	}
}

func encodeBridgeError(code, msg string) map[string]any {
	return map[string]any{
		"type": "error",
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	}
}
