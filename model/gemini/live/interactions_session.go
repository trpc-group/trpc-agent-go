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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"trpc.group/trpc-go/trpc-agent-go/live"
)

func (m *Model) interactionsHTTPBase() string {
	if m.opts.baseURL != "" {
		base := strings.TrimRight(m.opts.baseURL, "/")
		base = strings.Replace(base, "wss://", "https://", 1)
		base = strings.Replace(base, "ws://", "http://", 1)
		return base
	}
	return "https://" + defaultGeminiHost
}

func (m *Model) createInteraction(ctx context.Context, modelName string, cfg *live.SessionConfig) (string, error) {
	payload := map[string]any{
		"model": modelName,
		"store": false,
	}
	if strings.TrimSpace(cfg.Instructions) != "" {
		payload["system_instruction"] = cfg.Instructions
	}
	thinking := normalizeInteractionsThinkingLevel(modelName, cfg.ThinkingLevel)
	if thinking != "" {
		payload["generation_config"] = map[string]any{
			"thinking_level": thinking,
		}
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s/%s/interactions", m.interactionsHTTPBase(), m.opts.apiVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	m.applyRESTHeaders(req)

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("gemini interactions create: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("gemini interactions create status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", fmt.Errorf("decode interaction response: %w", err)
	}
	if parsed.ID != "" {
		return parsed.ID, nil
	}
	return parsed.Name, nil
}

func (m *Model) mintInteractionAuthToken(ctx context.Context, interactionID string) (*live.ClientSecret, error) {
	endpoint := fmt.Sprintf("%s/%s/interactions/%s/auth_tokens", m.interactionsHTTPBase(), m.opts.apiVersion, url.PathEscape(interactionID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return nil, err
	}
	m.applyRESTHeaders(req)

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini interactions auth_tokens: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gemini auth_tokens status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		Name       string `json:"name"`
		Token      string `json:"token"`
		AuthToken  string `json:"auth_token"`
		ExpireTime string `json:"expire_time"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode auth_tokens response: %w", err)
	}
	val := parsed.Token
	if val == "" {
		val = parsed.AuthToken
	}
	if val == "" {
		val = parsed.Name
	}
	sec := &live.ClientSecret{
		Value:         val,
		InteractionID: interactionID,
		Endpoint:      fmt.Sprintf("%s/%s/interactions/%s:webrtc", m.interactionsHTTPBase(), m.opts.apiVersion, url.PathEscape(interactionID)),
	}
	if parsed.ExpireTime != "" {
		if ts, err := time.Parse(time.RFC3339, parsed.ExpireTime); err == nil {
			sec.ExpiresAt = ts
		}
	}
	return sec, nil
}

func (m *Model) connectInteractions(ctx context.Context, modelName string, cfg *live.SessionConfig) (live.Session, error) {
	interactionID, err := m.createInteraction(ctx, modelName, cfg)
	if err != nil {
		return nil, err
	}
	sec, err := m.mintInteractionAuthToken(ctx, interactionID)
	if err != nil {
		return nil, err
	}

	wsBase := strings.Replace(m.interactionsHTTPBase(), "https://", "wss://", 1)
	wsBase = strings.Replace(wsBase, "http://", "ws://", 1)
	wsURL := fmt.Sprintf("%s/%s/interactions/live?auth_token=%s&interaction_id=%s",
		wsBase, m.opts.apiVersion, url.QueryEscape(sec.Value), url.QueryEscape(interactionID))

	headers := make(http.Header)
	if m.opts.apiKey != "" {
		headers.Set("x-goog-api-key", m.opts.apiKey)
	}
	for k, vals := range m.opts.headers {
		for _, v := range vals {
			headers.Add(k, v)
		}
	}

	dialer := websocket.Dialer{HandshakeTimeout: 30 * time.Second}
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("gemini interactions ws dial: %w", err)
	}
	conn.SetReadLimit(m.opts.readLimit)

	return newGeminiWSSession(conn, interactionID, m.opts), nil
}

// CreateClientSecret implements live.WebRTCNegotiator by creating an interaction
// and minting an interaction-scoped ephemeral auth token.
func (m *Model) CreateClientSecret(ctx context.Context, cfg *live.SessionConfig) (*live.ClientSecret, error) {
	if cfg == nil {
		cfg = &live.SessionConfig{}
	}
	modelName := cfg.Model
	if modelName == "" {
		modelName = m.name
	}
	id, err := m.createInteraction(ctx, modelName, cfg)
	if err != nil {
		return nil, err
	}
	return m.mintInteractionAuthToken(ctx, id)
}

// NegotiateSDP implements live.WebRTCNegotiator via POST /v1beta/interactions/{id}:webrtc.
func (m *Model) NegotiateSDP(ctx context.Context, sdpReq *live.SDPRequest) (*live.SDPResponse, error) {
	if sdpReq == nil || strings.TrimSpace(sdpReq.OfferSDP) == "" {
		return nil, errors.New("gemini live webrtc: offer_sdp is required")
	}
	interactionID := sdpReq.InteractionID
	if interactionID == "" {
		cfg := sdpReq.Session
		if cfg == nil {
			cfg = &live.SessionConfig{}
		}
		modelName := cfg.Model
		if modelName == "" {
			modelName = m.name
		}
		var err error
		interactionID, err = m.createInteraction(ctx, modelName, cfg)
		if err != nil {
			return nil, err
		}
	}

	bodyBytes, err := json.Marshal(map[string]any{"sdp": sdpReq.OfferSDP})
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/%s/interactions/%s:webrtc", m.interactionsHTTPBase(), m.opts.apiVersion, url.PathEscape(interactionID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	m.applyRESTHeaders(req)

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini webrtc sdp negotiate: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gemini webrtc sdp status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		SDP string `json:"sdp"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil || parsed.SDP == "" {
		return &live.SDPResponse{AnswerSDP: string(respBytes), InteractionID: interactionID}, nil
	}
	return &live.SDPResponse{AnswerSDP: parsed.SDP, InteractionID: interactionID}, nil
}

func (m *Model) applyRESTHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	if m.opts.apiKey != "" {
		req.Header.Set("x-goog-api-key", m.opts.apiKey)
	}
	for k, vals := range m.opts.headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
}

func normalizeInteractionsThinkingLevel(modelName, level string) string {
	lvl := strings.ToLower(strings.TrimSpace(level))
	if strings.Contains(strings.ToLower(modelName), "duplex") {
		if lvl == "" || lvl == "minimal" {
			return "medium"
		}
	}
	return lvl
}
