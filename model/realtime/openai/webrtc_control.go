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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/live"
)

// CreateClientSecret implements live.WebRTCNegotiator via POST /v1/realtime/client_secrets.
func (m *Model) CreateClientSecret(ctx context.Context, cfg *live.SessionConfig) (*live.ClientSecret, error) {
	if !m.Capabilities().SupportsWebRTC {
		return nil, fmt.Errorf("%w: dialect %s does not support WebRTC client secrets", live.ErrUnsupported, m.opts.dialect.Name())
	}
	if cfg == nil {
		cfg = &live.SessionConfig{}
	}
	modelName := cfg.Model
	if modelName == "" {
		modelName = m.name
	}

	sess := map[string]any{
		"type":  "realtime",
		"model": modelName,
	}
	if cfg.Instructions != "" {
		sess["instructions"] = cfg.Instructions
	}
	if cfg.Voice != "" {
		sess["audio"] = map[string]any{"output": map[string]any{"voice": cfg.Voice}}
	}
	bodyBytes, err := json.Marshal(map[string]any{"session": sess})
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(m.opts.httpBaseURL, "/") + "/realtime/client_secrets"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	m.applyHTTPHeaders(req, "application/json")

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai client_secrets request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("openai client_secrets status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		Value        string `json:"value"`
		ExpiresAt    int64  `json:"expires_at"`
		ClientSecret *struct {
			Value     string `json:"value"`
			ExpiresAt int64  `json:"expires_at"`
		} `json:"client_secret"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode client_secrets response: %w", err)
	}
	val := parsed.Value
	exp := parsed.ExpiresAt
	if val == "" && parsed.ClientSecret != nil {
		val = parsed.ClientSecret.Value
		exp = parsed.ClientSecret.ExpiresAt
	}
	out := &live.ClientSecret{
		Value:    val,
		Endpoint: strings.TrimRight(m.opts.httpBaseURL, "/") + "/realtime/calls",
	}
	if exp > 0 {
		out.ExpiresAt = time.Unix(exp, 0).UTC()
	}
	return out, nil
}

// NegotiateSDP implements live.WebRTCNegotiator.
// For GPTLiveDialect it posts JSON to /v1/live/sessions; for OpenAIRealtimeDialect
// it posts multipart SDP + session JSON to /v1/realtime/calls.
func (m *Model) NegotiateSDP(ctx context.Context, sdpReq *live.SDPRequest) (*live.SDPResponse, error) {
	if !m.Capabilities().SupportsWebRTC {
		return nil, fmt.Errorf("%w: dialect %s does not support WebRTC SDP negotiation", live.ErrUnsupported, m.opts.dialect.Name())
	}
	if sdpReq == nil || strings.TrimSpace(sdpReq.OfferSDP) == "" {
		return nil, errors.New("openai webrtc: offer_sdp is required")
	}
	if m.opts.dialect.Name() == "openai-gpt-live" {
		return m.negotiateGPTLiveSDP(ctx, sdpReq)
	}
	return m.negotiateRealtimeCallSDP(ctx, sdpReq)
}

func (m *Model) negotiateGPTLiveSDP(ctx context.Context, sdpReq *live.SDPRequest) (*live.SDPResponse, error) {
	cfg := sdpReq.Session
	if cfg == nil {
		cfg = &live.SessionConfig{}
	}
	modelName := cfg.Model
	if modelName == "" {
		modelName = m.name
	}
	startMap := buildGPTLiveSessionStart(modelName, cfg)
	payload := map[string]any{
		"type":    "webrtc",
		"sdp":     sdpReq.OfferSDP,
		"session": startMap["session"],
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(m.opts.httpBaseURL, "/") + "/live/sessions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	m.applyHTTPHeaders(req, "application/json")

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("gpt-live webrtc request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gpt-live webrtc status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		ID  string `json:"id"`
		SDP string `json:"sdp"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		// Some gateways return raw application/sdp directly.
		return &live.SDPResponse{AnswerSDP: string(respBytes)}, nil
	}
	return &live.SDPResponse{
		AnswerSDP: parsed.SDP,
		SessionID: parsed.ID,
	}, nil
}

func (m *Model) negotiateRealtimeCallSDP(ctx context.Context, sdpReq *live.SDPRequest) (*live.SDPResponse, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	sdpHeader := make(textproto.MIMEHeader)
	sdpHeader.Set("Content-Disposition", `form-data; name="sdp"`)
	sdpHeader.Set("Content-Type", "application/sdp")
	sdpPart, err := mw.CreatePart(sdpHeader)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(sdpPart, sdpReq.OfferSDP); err != nil {
		return nil, err
	}

	cfg := sdpReq.Session
	if cfg == nil {
		cfg = &live.SessionConfig{}
	}
	modelName := cfg.Model
	if modelName == "" {
		modelName = m.name
	}
	sessJSON, err := json.Marshal(map[string]any{
		"type":         "realtime",
		"model":        modelName,
		"instructions": cfg.Instructions,
	})
	if err != nil {
		return nil, err
	}
	sessHeader := make(textproto.MIMEHeader)
	sessHeader.Set("Content-Disposition", `form-data; name="session"`)
	sessHeader.Set("Content-Type", "application/json")
	sessPart, err := mw.CreatePart(sessHeader)
	if err != nil {
		return nil, err
	}
	if _, err := sessPart.Write(sessJSON); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(m.opts.httpBaseURL, "/") + "/realtime/calls"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return nil, err
	}
	m.applyHTTPHeaders(req, mw.FormDataContentType())

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai realtime calls request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("openai realtime calls status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	callID := ""
	if loc := resp.Header.Get("Location"); loc != "" {
		parts := strings.Split(strings.TrimRight(loc, "/"), "/")
		callID = parts[len(parts)-1]
	}
	return &live.SDPResponse{
		AnswerSDP: string(respBytes),
		CallID:    callID,
	}, nil
}

func (m *Model) httpClient() *http.Client {
	if m.opts.httpClient != nil {
		return m.opts.httpClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (m *Model) applyHTTPHeaders(req *http.Request, contentType string) {
	req.Header.Set("Content-Type", contentType)
	if m.opts.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.opts.apiKey)
	}
	for k, vals := range m.opts.headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
}
