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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/live"
)

const maxControlPlaneBodyBytes = 1 << 20

func (s *Server) handleClientSecrets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "client_secrets requires POST")
		return
	}
	if s.opts.negotiator == nil {
		writeJSONError(w, http.StatusNotImplemented, "webrtc_not_configured", "WebRTC negotiator is not configured")
		return
	}
	userID, ok := s.authenticate(w, r)
	if !ok {
		return
	}

	var cfg live.SessionConfig
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxControlPlaneBodyBytes))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "read_body_failed", err.Error())
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &cfg); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
				return
			}
		}
	}
	if cfg.UserID == "" {
		cfg.UserID = userID
	}

	secret, err := s.opts.negotiator.CreateClientSecret(r.Context(), &cfg)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, live.ErrUnsupported) {
			status = http.StatusNotImplemented
		}
		writeJSONError(w, status, "client_secret_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, secret)
}

func (s *Server) handleSDP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "sdp endpoint requires POST")
		return
	}
	if s.opts.negotiator == nil {
		writeJSONError(w, http.StatusNotImplemented, "webrtc_not_configured", "WebRTC negotiator is not configured")
		return
	}
	userID, ok := s.authenticate(w, r)
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxControlPlaneBodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "read_body_failed", err.Error())
		return
	}

	var req live.SDPRequest
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/sdp") {
		req.OfferSDP = string(body)
	} else {
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
	}
	if strings.TrimSpace(req.OfferSDP) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_offer_sdp", "offer_sdp is required")
		return
	}
	if req.Session != nil && req.Session.UserID == "" {
		req.Session.UserID = userID
	}

	ans, err := s.opts.negotiator.NegotiateSDP(r.Context(), &req)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, live.ErrUnsupported) {
			status = http.StatusNotImplemented
		}
		writeJSONError(w, status, "sdp_negotiation_failed", err.Error())
		return
	}

	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/sdp") {
		w.Header().Set("Content-Type", "application/sdp")
		if ans.CallID != "" {
			w.Header().Set("X-Realtime-Call-ID", ans.CallID)
		}
		if ans.SessionID != "" {
			w.Header().Set("X-Realtime-Session-ID", ans.SessionID)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(ans.AnswerSDP))
		return
	}
	writeJSON(w, http.StatusOK, ans)
}
