//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Command webrtc_control_plane demonstrates using server/realtime purely as a
// lightweight, zero-media-relay WebRTC Control Plane:
//   - POST /v1/realtime/client_secrets mints short-lived ephemeral credentials
//   - POST /v1/realtime/sdp exchanges browser SDP offers for provider SDP answers
//
// Provider API keys never leave the Go backend, while browser clients stream
// Opus audio and H.264 camera/screen video directly to OpenAI GPT-Live /
// OpenAI Realtime or Gemini Live Interactions media edges.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/live"
	geminilive "trpc.group/trpc-go/trpc-agent-go/model/gemini/live"
	openairealtime "trpc.group/trpc-go/trpc-agent-go/model/realtime/openai"
	realtime "trpc.group/trpc-go/trpc-agent-go/server/realtime"
)

//go:embed static/index.html
var webrtcDemoHTML []byte

func main() {
	provider := flag.String("provider", "gptlive", "WebRTC provider: gptlive | openai | gemini")
	modelName := flag.String("model", "", "Override model name (defaults: gpt-live-1.2, gpt-realtime-2.1, gemini-live-duplex-1)")
	addr := flag.String("addr", ":8090", "HTTP listen address")
	flag.Parse()

	negotiator, resolvedModel, err := buildNegotiator(*provider, *modelName)
	if err != nil {
		log.Fatalf("init WebRTC negotiator: %v", err)
	}

	rtSrv, err := realtime.New(
		realtime.WithWebRTCNegotiator(negotiator),
	)
	if err != nil {
		log.Fatalf("create WebRTC control plane server: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/v1/realtime/", rtSrv.Handler())
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(webrtcDemoHTML)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   "ok",
			"mode":     "webrtc_control_plane",
			"provider": *provider,
			"model":    resolvedModel,
		})
	})

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	log.Printf("WebRTC Control Plane listening on http://localhost%s (provider=%s, model=%s)", *addr, *provider, resolvedModel)
	log.Printf("Endpoints: POST /v1/realtime/client_secrets | POST /v1/realtime/sdp")
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("http server failed: %v", err)
	}
}

func buildNegotiator(provider, modelName string) (live.WebRTCNegotiator, string, error) {
	switch provider {
	case "gptlive":
		if modelName == "" {
			modelName = "gpt-live-1.2"
		}
		m, err := openairealtime.NewGPTLive(modelName)
		return m, modelName, err
	case "openai":
		if modelName == "" {
			modelName = "gpt-realtime-2.1"
		}
		m, err := openairealtime.NewOpenAIRealtime(modelName)
		return m, modelName, err
	case "gemini":
		if modelName == "" {
			modelName = "gemini-live-duplex-1"
		}
		m, err := geminilive.New(modelName, geminilive.WithTransport(geminilive.TransportInteractions))
		return m, modelName, err
	default:
		return nil, "", fmt.Errorf("unsupported WebRTC provider %q (expected gptlive|openai|gemini)", provider)
	}
}
