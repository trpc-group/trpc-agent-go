//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package live

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/genai"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func (m *Model) connectBidi(ctx context.Context, modelName string, cfg *live.SessionConfig) (live.Session, error) {
	wsURL, headers, err := m.buildBidiEndpoint(ctx, cfg)
	if err != nil {
		return nil, err
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 30 * time.Second,
	}
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("gemini live dial: %w", err)
	}
	conn.SetReadLimit(m.opts.readLimit)

	setupMsg := m.buildBidiSetupMessage(modelName, cfg)
	setupBytes, err := json.Marshal(setupMsg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := writeWithContext(ctx, conn, setupBytes); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("gemini live write setup: %w", err)
	}

	// Wait for setupComplete before starting background pumps.
	rawAck, err := readWithContext(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("gemini live wait setupComplete: %w", err)
	}
	var ack map[string]any
	if err := json.Unmarshal(rawAck, &ack); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("gemini live decode setupComplete: %w", err)
	}
	if errVal, hasErr := ack["error"]; hasErr && errVal != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("gemini live setup error: %v", errVal)
	}

	// Replay initial history as clientContent (turnComplete=false) if supplied.
	if len(cfg.History) > 0 {
		histBytes, err := encodeGeminiClientContent(cfg.History, false)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if len(histBytes) > 0 {
			if err := writeWithContext(ctx, conn, histBytes); err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("gemini live inject history: %w", err)
			}
		}
	}

	return newGeminiWSSession(conn, cfg.SessionID, m.opts), nil
}

func (m *Model) buildBidiEndpoint(ctx context.Context, cfg *live.SessionConfig) (string, http.Header, error) {
	headers := make(http.Header)
	for k, vals := range m.opts.headers {
		for _, v := range vals {
			headers.Add(k, v)
		}
	}
	for k, v := range cfg.Headers {
		headers.Set(k, v)
	}

	if m.opts.baseURL != "" {
		u, err := url.Parse(m.opts.baseURL)
		if err != nil {
			return "", nil, fmt.Errorf("gemini live parse base url: %w", err)
		}
		if u.Scheme == "https" {
			u.Scheme = "wss"
		} else if u.Scheme == "http" {
			u.Scheme = "ws"
		}
		if m.opts.backend == genai.BackendVertexAI {
			if err := m.attachVertexAuth(ctx, headers); err != nil {
				return "", nil, err
			}
		} else if m.opts.apiKey != "" {
			headers.Set("x-goog-api-key", m.opts.apiKey)
		}
		return u.String(), headers, nil
	}

	if m.opts.backend == genai.BackendVertexAI {
		if err := m.attachVertexAuth(ctx, headers); err != nil {
			return "", nil, err
		}
		loc := m.opts.location
		if loc == "" {
			loc = "us-central1"
		}
		u := url.URL{
			Scheme: "wss",
			Host:   loc + "-aiplatform.googleapis.com",
			Path:   path.Join("/", fmt.Sprintf("ws/google.cloud.aiplatform.%s.LlmBidiService/BidiGenerateContent", m.opts.apiVersion)),
		}
		return u.String(), headers, nil
	}

	if m.opts.apiKey != "" {
		headers.Set("x-goog-api-key", m.opts.apiKey)
	}
	u := url.URL{
		Scheme: "wss",
		Host:   defaultGeminiHost,
		Path:   path.Join("/", fmt.Sprintf("ws/google.ai.generativelanguage.%s.GenerativeService.BidiGenerateContent", m.opts.apiVersion)),
	}
	return u.String(), headers, nil
}

func (m *Model) attachVertexAuth(ctx context.Context, headers http.Header) error {
	if headers.Get("Authorization") != "" {
		return nil
	}
	if m.opts.tokenProvider == nil {
		return errors.New("gemini live: vertex backend requires WithTokenProvider or Authorization header")
	}
	tok, err := m.opts.tokenProvider(ctx)
	if err != nil {
		return fmt.Errorf("gemini live vertex token: %w", err)
	}
	headers.Set("Authorization", "Bearer "+tok)
	return nil
}

func (m *Model) buildBidiSetupMessage(modelName string, cfg *live.SessionConfig) map[string]any {
	fullModel := m.fullModelResourceName(modelName)
	genCfg := buildGeminiGenerationConfig(cfg, m.opts.enableAffective)
	setup := map[string]any{
		"model":            fullModel,
		"generationConfig": genCfg,
	}
	if strings.TrimSpace(cfg.Instructions) != "" {
		setup["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": cfg.Instructions}},
		}
	}
	if decls := encodeGeminiFunctionDeclarations(cfg.Tools); len(decls) > 0 {
		setup["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	if cfg.EnableContextCompaction == nil || *cfg.EnableContextCompaction {
		setup["contextWindowCompression"] = map[string]any{
			"slidingWindow": map[string]any{},
		}
	}
	if cfg.ResumptionHandle != "" {
		setup["sessionResumption"] = map[string]any{"handle": cfg.ResumptionHandle}
	} else {
		setup["sessionResumption"] = map[string]any{}
	}
	if cfg.EnableInputTranscript == nil || *cfg.EnableInputTranscript {
		setup["inputAudioTranscription"] = map[string]any{}
	}
	if cfg.EnableOutputTranscript == nil || *cfg.EnableOutputTranscript {
		setup["outputAudioTranscription"] = map[string]any{}
	}
	if cfg.VAD != nil {
		setup["realtimeInputConfig"] = buildGeminiVADConfig(cfg.VAD)
	}
	if m.opts.enableProactive {
		setup["proactivity"] = map[string]any{"proactiveAudio": true}
	}
	for k, v := range cfg.Extra {
		setup[k] = v
	}
	return map[string]any{"setup": setup}
}

func (m *Model) fullModelResourceName(modelName string) string {
	if strings.HasPrefix(modelName, "models/") || strings.HasPrefix(modelName, "projects/") {
		return modelName
	}
	if m.opts.backend == genai.BackendVertexAI {
		loc := m.opts.location
		if loc == "" {
			loc = "us-central1"
		}
		return fmt.Sprintf("projects/%s/locations/%s/publishers/google/models/%s", m.opts.project, loc, modelName)
	}
	return "models/" + modelName
}

func buildGeminiGenerationConfig(cfg *live.SessionConfig, affective bool) map[string]any {
	mods := []string{"AUDIO"}
	if len(cfg.Modalities) > 0 {
		mods = make([]string, len(cfg.Modalities))
		for i, mod := range cfg.Modalities {
			mods[i] = strings.ToUpper(string(mod))
		}
	}
	gc := map[string]any{"responseModalities": mods}
	if cfg.Voice != "" {
		gc["speechConfig"] = map[string]any{
			"voiceConfig": map[string]any{
				"prebuiltVoiceConfig": map[string]any{"voiceName": cfg.Voice},
			},
		}
	}
	if cfg.ThinkingLevel != "" {
		gc["thinkingConfig"] = map[string]any{
			"thinkingLevel": strings.ToLower(cfg.ThinkingLevel),
		}
	}
	if affective {
		gc["enableAffectiveDialog"] = true
	}
	return gc
}

func buildGeminiVADConfig(vad *live.VADConfig) map[string]any {
	aad := map[string]any{}
	if vad.Mode == live.VADModeNone {
		aad["disabled"] = true
	}
	if vad.PrefixPaddingMs > 0 {
		aad["prefixPaddingMs"] = vad.PrefixPaddingMs
	}
	if vad.SilenceDurationMs > 0 {
		aad["silenceDurationMs"] = vad.SilenceDurationMs
	}
	return map[string]any{"automaticActivityDetection": aad}
}

func encodeGeminiFunctionDeclarations(tools []tool.Tool) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		if t == nil || t.Declaration() == nil || t.Declaration().Name == "" {
			continue
		}
		decl := t.Declaration()
		entry := map[string]any{
			"name":        decl.Name,
			"description": decl.Description,
		}
		if decl.InputSchema != nil {
			entry["parameters"] = geminiSchemaToMap(decl.InputSchema)
		}
		out = append(out, entry)
	}
	return out
}

func geminiSchemaToMap(s *tool.Schema) map[string]any {
	if s == nil {
		return nil
	}
	m := map[string]any{}
	if s.Type != "" {
		m["type"] = strings.ToUpper(s.Type)
	}
	if s.Description != "" {
		m["description"] = s.Description
	}
	if len(s.Required) > 0 {
		m["required"] = s.Required
	}
	if len(s.Properties) > 0 {
		props := make(map[string]any, len(s.Properties))
		for k, v := range s.Properties {
			props[k] = geminiSchemaToMap(v)
		}
		m["properties"] = props
	}
	if s.Items != nil {
		m["items"] = geminiSchemaToMap(s.Items)
	}
	return m
}

func encodeGeminiInput(in live.Input) ([]byte, error) {
	switch {
	case in.Audio != nil:
		rate := in.Audio.Format.SampleRate
		if rate <= 0 {
			rate = 16000
		}
		return json.Marshal(map[string]any{
			"realtimeInput": map[string]any{
				"audio": map[string]any{
					"mimeType": fmt.Sprintf("audio/pcm;rate=%d", rate),
					"data":     base64.StdEncoding.EncodeToString(in.Audio.Data),
				},
			},
		})
	case in.Video != nil:
		mime := in.Video.MIMEType
		if mime == "" {
			mime = "image/jpeg"
		}
		return json.Marshal(map[string]any{
			"realtimeInput": map[string]any{
				"video": map[string]any{
					"mimeType": mime,
					"data":     base64.StdEncoding.EncodeToString(in.Video.Data),
				},
			},
		})
	case in.AudioStreamEnd:
		return json.Marshal(map[string]any{
			"realtimeInput": map[string]any{"audioStreamEnd": true},
		})
	case in.Message != nil:
		// Plain user text turns use realtimeInput.text so they stay correlated with
		// live realtimeInput.video and realtimeInput.audio streams without interleaving
		// clientContent (which Gemini Live warns can drop/uncorrelate realtime media).
		if in.Message.Role == model.RoleUser && len(in.Message.ContentParts) == 0 && strings.TrimSpace(in.Message.Content) != "" {
			return json.Marshal(map[string]any{
				"realtimeInput": map[string]any{"text": in.Message.Content},
			})
		}
		return encodeGeminiClientContent([]model.Message{*in.Message}, true)
	case len(in.HistoryBatch) > 0:
		return encodeGeminiClientContent(in.HistoryBatch, false)
	case in.ToolResult != nil:
		var respObj any = map[string]any{"result": in.ToolResult.Output}
		if in.ToolResult.IsErr {
			respObj = map[string]any{"error": in.ToolResult.Output}
		} else {
			var parsed map[string]any
			if json.Unmarshal([]byte(in.ToolResult.Output), &parsed) == nil && parsed != nil {
				respObj = parsed
			}
		}
		return json.Marshal(map[string]any{
			"toolResponse": map[string]any{
				"functionResponses": []map[string]any{{
					"id":       in.ToolResult.CallID,
					"name":     in.ToolResult.Name,
					"response": respObj,
				}},
			},
		})
	case in.DelegationUpdate != nil:
		return json.Marshal(map[string]any{
			"realtimeInput": map[string]any{
				"text": "[Background Task Update] " + in.DelegationUpdate.Instructions,
			},
		})
	case in.Interrupt != nil:
		// Gemini Live handles barge-in natively on realtime audio input; no explicit cancel frame exists.
		return nil, nil
	case in.CommitTurn:
		return json.Marshal(map[string]any{
			"clientContent": map[string]any{"turnComplete": true},
		})
	default:
		return nil, live.ErrEmptyInput
	}
}

func encodeGeminiClientContent(msgs []model.Message, turnComplete bool) ([]byte, error) {
	turns := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		role := "user"
		if msg.Role == model.RoleAssistant {
			role = "model"
		}
		var parts []map[string]any
		if strings.TrimSpace(msg.Content) != "" {
			parts = append(parts, map[string]any{"text": msg.Content})
		}
		for _, p := range msg.ContentParts {
			if p.Type == model.ContentTypeText && p.Text != nil {
				parts = append(parts, map[string]any{"text": *p.Text})
			} else if p.Type == model.ContentTypeImage && p.Image != nil && len(p.Image.Data) > 0 {
				mime := p.Image.Format
				if mime == "" {
					mime = "image/jpeg"
				} else if !strings.Contains(mime, "/") {
					mime = "image/" + mime
				}
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": mime,
						"data":     base64.StdEncoding.EncodeToString(p.Image.Data),
					},
				})
			}
		}
		if len(parts) > 0 {
			turns = append(turns, map[string]any{"role": role, "parts": parts})
		}
	}
	if len(turns) == 0 {
		return nil, nil
	}
	return json.Marshal(map[string]any{
		"clientContent": map[string]any{
			"turns":        turns,
			"turnComplete": turnComplete,
		},
	})
}

type geminiServerEnvelope struct {
	SetupComplete *struct{} `json:"setupComplete"`
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				Text       string `json:"text"`
				InlineData *struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"modelTurn"`
		TurnComplete       bool `json:"turnComplete"`
		Interrupted        bool `json:"interrupted"`
		InputTranscription *struct {
			Text string `json:"text"`
		} `json:"inputTranscription"`
		OutputTranscription *struct {
			Text string `json:"text"`
		} `json:"outputTranscription"`
	} `json:"serverContent"`
	ToolCall *struct {
		FunctionCalls []struct {
			ID   string         `json:"id"`
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
	ToolCallCancellation *struct {
		IDs []string `json:"ids"`
	} `json:"toolCallCancellation"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		ResponseTokenCount      int `json:"responseTokenCount"`
		TotalTokenCount         int `json:"totalTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	GoAway *struct {
		TimeLeft string `json:"timeLeft"`
	} `json:"goAway"`
	SessionResumptionUpdate *struct {
		NewHandle string `json:"newHandle"`
		Resumable bool   `json:"resumable"`
	} `json:"sessionResumptionUpdate"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

func decodeGeminiServerMessage(raw []byte) ([]*live.Event, error) {
	var env geminiServerEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	now := time.Now()
	var out []*live.Event

	if env.Error != nil {
		out = append(out, &live.Event{
			Type:      live.EventError,
			Timestamp: now,
			Error: &live.ErrorDetail{
				Type:    env.Error.Status,
				Code:    fmt.Sprintf("%d", env.Error.Code),
				Message: env.Error.Message,
			},
		})
	}
	if env.SetupComplete != nil {
		out = append(out, &live.Event{Type: live.EventSessionReady, Timestamp: now})
	}
	if env.ServerContent != nil {
		scEvents, err := decodeGeminiServerContent(&env, now)
		if err != nil {
			return nil, err
		}
		out = append(out, scEvents...)
	}
	if env.ToolCall != nil {
		for _, fc := range env.ToolCall.FunctionCalls {
			argsBytes, _ := json.Marshal(fc.Args)
			out = append(out, &live.Event{
				Type:      live.EventToolCall,
				Timestamp: now,
				ToolCall: &live.ToolCall{
					CallID:    fc.ID,
					Name:      fc.Name,
					Arguments: string(argsBytes),
				},
			})
		}
	}
	if env.ToolCallCancellation != nil && len(env.ToolCallCancellation.IDs) > 0 {
		out = append(out, &live.Event{
			Type:                 live.EventToolCallCancelled,
			Timestamp:            now,
			ToolCallCancellation: &live.ToolCallCancellation{CallIDs: env.ToolCallCancellation.IDs},
		})
	}
	if env.UsageMetadata != nil {
		u := &live.Usage{
			TotalInputTokens:      env.UsageMetadata.PromptTokenCount,
			TotalOutputTokens:     env.UsageMetadata.ResponseTokenCount,
			TotalTokens:           env.UsageMetadata.TotalTokenCount,
			CachedInputTextTokens: env.UsageMetadata.CachedContentTokenCount,
		}
		u.Normalize()
		out = append(out, &live.Event{Type: live.EventUsage, Timestamp: now, Usage: u})
	}
	if env.GoAway != nil {
		tl, _ := time.ParseDuration(env.GoAway.TimeLeft)
		out = append(out, &live.Event{Type: live.EventGoAway, Timestamp: now, GoAway: &live.GoAway{TimeLeft: tl}})
	}
	if env.SessionResumptionUpdate != nil && env.SessionResumptionUpdate.NewHandle != "" {
		out = append(out, &live.Event{
			Type:      live.EventResumptionUpdate,
			Timestamp: now,
			Resumption: &live.ResumptionUpdate{
				Handle:    env.SessionResumptionUpdate.NewHandle,
				Resumable: env.SessionResumptionUpdate.Resumable,
			},
		})
	}
	return out, nil
}

func decodeGeminiServerContent(env *geminiServerEnvelope, now time.Time) ([]*live.Event, error) {
	sc := env.ServerContent
	var out []*live.Event
	if sc.ModelTurn != nil {
		for _, part := range sc.ModelTurn.Parts {
			if part.Text != "" {
				out = append(out, &live.Event{Type: live.EventTextDelta, Text: part.Text, Timestamp: now})
			}
			if part.InlineData != nil && part.InlineData.Data != "" {
				rawBytes, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
				if err != nil {
					return nil, fmt.Errorf("gemini live decode inline audio: %w", err)
				}
				out = append(out, &live.Event{
					Type:      live.EventAudioDelta,
					Timestamp: now,
					Audio:     &live.AudioFrame{Data: rawBytes, Format: live.PCM24kMono, Timestamp: now},
				})
			}
		}
	}
	if sc.InputTranscription != nil && sc.InputTranscription.Text != "" {
		out = append(out, &live.Event{
			Type:       live.EventTranscriptDelta,
			Timestamp:  now,
			Transcript: &live.TranscriptDelta{Role: model.RoleUser, Text: sc.InputTranscription.Text},
		})
	}
	if sc.OutputTranscription != nil && sc.OutputTranscription.Text != "" {
		out = append(out, &live.Event{
			Type:       live.EventTranscriptDelta,
			Timestamp:  now,
			Transcript: &live.TranscriptDelta{Role: model.RoleAssistant, Text: sc.OutputTranscription.Text},
		})
	}
	if sc.Interrupted {
		out = append(out, &live.Event{Type: live.EventInterrupted, Timestamp: now})
	}
	if sc.TurnComplete {
		out = append(out, &live.Event{Type: live.EventTurnComplete, Status: "completed", Timestamp: now})
	}
	return out, nil
}

// geminiWSSession serializes all WebSocket writes via one writePump goroutine.
type geminiWSSession struct {
	conn         *websocket.Conn
	sessionID    string
	ctx          context.Context
	cancel       context.CancelFunc
	sendCh       chan []byte
	recvCh       chan *live.Event
	pingInterval time.Duration
	writeTimeout time.Duration

	errMu    sync.Mutex
	fatalErr error

	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newGeminiWSSession(conn *websocket.Conn, sessionID string, opts options) *geminiWSSession {
	ctx, cancel := context.WithCancel(context.Background())
	s := &geminiWSSession{
		conn:         conn,
		sessionID:    sessionID,
		ctx:          ctx,
		cancel:       cancel,
		sendCh:       make(chan []byte, opts.sendQueueSize),
		recvCh:       make(chan *live.Event, opts.recvQueueSize),
		pingInterval: opts.pingInterval,
		writeTimeout: opts.writeTimeout,
	}
	s.recvCh <- &live.Event{Type: live.EventSessionReady, SessionID: sessionID, Timestamp: time.Now()}
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		s.writePump()
	}()
	go func() {
		defer s.wg.Done()
		s.readPump()
	}()
	return s
}

func (s *geminiWSSession) Send(ctx context.Context, in live.Input) error {
	if !in.HasPayload() {
		return live.ErrEmptyInput
	}
	payload, err := encodeGeminiInput(in)
	if err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	select {
	case <-s.ctx.Done():
		return live.ErrSessionClosed
	case <-ctx.Done():
		return ctx.Err()
	case s.sendCh <- payload:
		return nil
	}
}

func (s *geminiWSSession) UpdateSession(_ context.Context, _ live.SessionPatch) error {
	return fmt.Errorf("%w: gemini live session parameters are fixed after setup; reconnect with SessionResumption handle", live.ErrUnsupported)
}

func (s *geminiWSSession) Recv(ctx context.Context) (*live.Event, error) {
	select {
	case ev, ok := <-s.recvCh:
		if !ok {
			s.errMu.Lock()
			err := s.fatalErr
			s.errMu.Unlock()
			if err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		return ev, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *geminiWSSession) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.conn.SetWriteDeadline(time.Now().Add(time.Second))
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		closeErr = s.conn.Close()
		s.wg.Wait()
	})
	return closeErr
}

func (s *geminiWSSession) writePump() {
	var pingTicker *time.Ticker
	var pingC <-chan time.Time
	if s.pingInterval > 0 {
		pingTicker = time.NewTicker(s.pingInterval)
		pingC = pingTicker.C
		defer pingTicker.Stop()
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case payload := <-s.sendCh:
			_ = s.conn.SetWriteDeadline(time.Now().Add(s.writeTimeout))
			if err := s.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				if s.ctx.Err() == nil {
					s.setFatalErr(fmt.Errorf("gemini live write: %w", err))
					s.cancel()
				}
				return
			}
		case <-pingC:
			if err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(s.writeTimeout)); err != nil {
				if s.ctx.Err() == nil {
					s.setFatalErr(fmt.Errorf("gemini live ping: %w", err))
					s.cancel()
				}
				return
			}
		}
	}
}

func (s *geminiWSSession) readPump() {
	defer close(s.recvCh)
	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			if s.ctx.Err() == nil && !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				s.setFatalErr(err)
			}
			s.cancel()
			return
		}
		events, derr := decodeGeminiServerMessage(data)
		if derr != nil {
			s.push(&live.Event{
				Type:      live.EventError,
				SessionID: s.sessionID,
				Timestamp: time.Now(),
				Error:     &live.ErrorDetail{Type: "decode_error", Message: derr.Error()},
			})
			continue
		}
		for _, ev := range events {
			if ev.SessionID == "" {
				ev.SessionID = s.sessionID
			}
			if !s.push(ev) {
				return
			}
		}
	}
}

func (s *geminiWSSession) push(ev *live.Event) bool {
	select {
	case s.recvCh <- ev:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *geminiWSSession) setFatalErr(err error) {
	s.errMu.Lock()
	if s.fatalErr == nil {
		s.fatalErr = err
	}
	s.errMu.Unlock()
}

func writeWithContext(ctx context.Context, conn *websocket.Conn, payload []byte) error {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetWriteDeadline(deadline)
	} else {
		_ = conn.SetWriteDeadline(time.Now().Add(defaultWriteTimeout))
	}
	return conn.WriteMessage(websocket.TextMessage, payload)
}

func readWithContext(ctx context.Context, conn *websocket.Conn) ([]byte, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
	} else {
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	}
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	_, data, err := conn.ReadMessage()
	return data, err
}
