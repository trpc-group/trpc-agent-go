//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Command realtime_server demonstrates a production-ready WebSocket Bridge
// server built on server/realtime + runner.LiveRunner, complete with an
// embedded zero-build browser UI supporting microphone PCM streaming,
// 1 FPS webcam snapshots, tool execution, and barge-in interruption.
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
	"strings"
	"syscall"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/live"
	geminilive "trpc.group/trpc-go/trpc-agent-go/model/gemini/live"
	openairealtime "trpc.group/trpc-go/trpc-agent-go/model/realtime/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	realtime "trpc.group/trpc-go/trpc-agent-go/server/realtime"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

//go:embed static/index.html
var demoPageHTML []byte

type serverClockTool struct{}

func (serverClockTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        "get_current_time",
		Description: "Returns the current server timestamp in RFC3339 format.",
		InputSchema: &tool.Schema{Type: "object"},
	}
}

func (serverClockTool) Call(_ context.Context, _ []byte) (any, error) {
	return map[string]any{"now": time.Now().Format(time.RFC3339)}, nil
}

func main() {
	provider := flag.String("provider", "gemini", "Provider: gemini | openai | gptlive | hunyuan")
	modelName := flag.String("model", "", "Override model name")
	addr := flag.String("addr", ":8080", "HTTP listen address")
	voice := flag.String("voice", "", "Optional output voice")
	authToken := flag.String("auth-token", "", "Optional shared token required via ?token=... or Authorization: Bearer ...")
	instructions := flag.String("instructions", "You are a concise, friendly multimodal live assistant.", "System instructions")
	flag.Parse()

	lm, err := buildServerModel(*provider, *modelName)
	if err != nil {
		log.Fatalf("init live model: %v", err)
	}

	ag := llmagent.New("realtime-server-agent", llmagent.WithTools([]tool.Tool{serverClockTool{}}))
	r := runner.NewRunner("realtime-server-demo", ag, runner.WithLiveModel(lm))
	defer func() { _ = r.Close() }()

	opts := []realtime.Option{
		realtime.WithLiveRunner(r.(runner.LiveRunner)),
		realtime.WithDefaultRunConfig(live.RunConfig{
			Session: live.SessionConfig{
				Instructions: *instructions,
				Voice:        *voice,
			},
			VideoMaxFPS: 1.0,
			IdleTimeout: 5 * time.Minute,
		}),
	}
	if strings.TrimSpace(*authToken) != "" {
		expected := *authToken
		opts = append(opts, realtime.WithAuthFunc(func(req *http.Request) (string, error) {
			tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			if tok == "" {
				tok = req.URL.Query().Get("token")
			}
			if tok != expected {
				return "", errors.New("invalid auth token")
			}
			return "authenticated-user", nil
		}))
	}

	rtSrv, err := realtime.New(opts...)
	if err != nil {
		log.Fatalf("create realtime server: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/v1/realtime", rtSrv.Handler())
	mux.Handle("/v1/realtime/", rtSrv.Handler())
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(demoPageHTML)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":             "ok",
			"provider":           *provider,
			"model":              lm.Info().Name,
			"capabilities":       lm.Capabilities(),
			"active_connections": rtSrv.ActiveConnections(),
		})
	})

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	rtSrv.RegisterOnShutdown(httpSrv)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		_ = rtSrv.Shutdown(ctx)
	}()

	log.Printf("Realtime Bridge server listening on http://localhost%s (provider=%s, model=%s)", *addr, *provider, lm.Info().Name)
	log.Printf("Open http://localhost%s in a browser or connect ws://localhost%s/v1/realtime", *addr, *addr)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("http server failed: %v", err)
	}
}

func buildServerModel(provider, modelName string) (live.Model, error) {
	switch provider {
	case "gemini":
		if modelName == "" {
			modelName = "gemini-4-live"
		}
		return geminilive.New(modelName)
	case "openai":
		if modelName == "" {
			modelName = "gpt-realtime-2.1-mini"
		}
		return openairealtime.NewOpenAIRealtime(modelName)
	case "gptlive":
		if modelName == "" {
			modelName = "gpt-live-1.2"
		}
		return openairealtime.NewGPTLive(modelName)
	case "hunyuan":
		return openairealtime.NewHunyuanRealtime()
	default:
		return nil, fmt.Errorf("unsupported provider %q (expected gemini|openai|gptlive|hunyuan)", provider)
	}
}
