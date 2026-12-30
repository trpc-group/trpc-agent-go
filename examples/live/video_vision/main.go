//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Command video_vision demonstrates real-time video frame streaming (1 FPS)
// with FrameSampler rate limiting and a custom FrameFilter privacy/size guard.
//
// - Gemini Live (gemini-4-live): continuous 1 FPS JPEG frames via realtimeInput.video.
// - OpenAI Realtime (gpt-realtime-2.1): discrete image snapshot via input_image.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	geminilive "trpc.group/trpc-go/trpc-agent-go/model/gemini/live"
	openairealtime "trpc.group/trpc-go/trpc-agent-go/model/realtime/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func main() {
	provider := flag.String("provider", "gemini", "Visual provider: gemini | openai")
	modelName := flag.String("model", "", "Override model name")
	imagePath := flag.String("image", "", "Optional path to a JPEG/PNG image (defaults to a synthetic red/blue split frame)")
	question := flag.String("question", "Describe the colors and layout you see in the image in one concise sentence.", "Visual question to ask")
	maxFPS := flag.Float64("max-fps", 1.0, "Maximum outgoing video frames per second enforced by FrameSampler")
	flag.Parse()

	lm, err := buildVisionModel(*provider, *modelName)
	if err != nil {
		log.Fatalf("init vision model: %v", err)
	}

	frameBytes, mimeType, err := loadOrSynthesizeFrame(*imagePath)
	if err != nil {
		log.Fatalf("load image frame: %v", err)
	}

	var inspectedCount atomic.Int64
	// FrameFilter lets applications redact PII, drop blank frames, or cap payload size
	// right before FrameSampler forwards a frame over the wire.
	privacyFilter := func(f live.VideoFrame) (live.VideoFrame, bool) {
		inspectedCount.Add(1)
		if len(f.Data) > 2*1024*1024 {
			log.Printf("[FrameFilter] dropped oversized frame (%d bytes)", len(f.Data))
			return live.VideoFrame{}, false
		}
		return f, true
	}

	r := runner.NewRunner("video-vision-demo", llmagent.New("vision-agent"), runner.WithLiveModel(lm))
	defer func() { _ = r.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	ls, events, err := r.(runner.LiveRunner).RunLive(ctx, "vision-user", "vision-session", live.RunConfig{
		Session: live.SessionConfig{
			Instructions: "You are a real-time visual assistant. Answer concisely based only on what you see.",
		},
		VideoMaxFPS: *maxFPS,
		VideoFilter: privacyFilter,
	})
	if err != nil {
		log.Fatalf("start live vision session: %v", err)
	}
	defer func() { _ = ls.Close() }()

	// Simulate a 3-frame burst in 100ms: with VideoMaxFPS=1.0, FrameSampler forwards
	// the first frame immediately and throttles excess burst frames automatically.
	for i := range 3 {
		if err := ls.SendVideoFrame(ctx, live.VideoFrame{
			Data:      frameBytes,
			MIMEType:  mimeType,
			Timestamp: time.Now(),
		}); err != nil {
			log.Fatalf("send video frame #%d: %v", i+1, err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	log.Printf("submitted 3 burst frames (filter inspected=%d, FrameSampler throttled to %.1f FPS)", inspectedCount.Load(), *maxFPS)

	// Allow brief ingestion window so the realtime video frame lands before the question.
	time.Sleep(300 * time.Millisecond)
	if err := ls.SendMessage(ctx, model.NewUserMessage(*question)); err != nil {
		log.Fatalf("send question: %v", err)
	}

	waitForVisionReply(ctx, events)
}

func buildVisionModel(provider, modelName string) (live.Model, error) {
	switch provider {
	case "gemini":
		if modelName == "" {
			modelName = "gemini-4-live"
		}
		return geminilive.New(modelName)
	case "openai":
		if modelName == "" {
			modelName = "gpt-realtime-2.1"
		}
		return openairealtime.NewOpenAIRealtime(modelName)
	default:
		return nil, fmt.Errorf("unsupported visual provider %q (expected gemini|openai)", provider)
	}
}

func loadOrSynthesizeFrame(path string) ([]byte, string, error) {
	if strings.TrimSpace(path) != "" {
		raw, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return nil, "", err
		}
		mime := "image/jpeg"
		if strings.HasSuffix(strings.ToLower(path), ".png") {
			mime = "image/png"
		}
		return raw, mime, nil
	}

	// Generate a clear 256x256 two-tone test image (left red, right blue).
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			if x < 128 {
				img.Set(x, y, color.RGBA{R: 235, G: 30, B: 30, A: 255})
			} else {
				img.Set(x, y, color.RGBA{R: 30, G: 80, B: 235, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "image/jpeg", nil
}

func waitForVisionReply(ctx context.Context, events <-chan *live.Event) {
	var (
		audioBytes int
		transcript strings.Builder
	)
	for {
		select {
		case <-ctx.Done():
			log.Printf("timeout (audio=%d bytes, transcript=%q)", audioBytes, transcript.String())
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			switch ev.Type {
			case live.EventAudioDelta:
				if ev.Audio != nil {
					audioBytes += len(ev.Audio.Data)
				}
			case live.EventTranscriptDelta:
				if ev.Transcript != nil && ev.Transcript.Role == model.RoleAssistant {
					transcript.WriteString(ev.Transcript.Text)
				}
			case live.EventTextDelta:
				transcript.WriteString(ev.Text)
			case live.EventUsage:
				if ev.Usage != nil {
					fmt.Printf("[usage] total=%d tokens\n", ev.Usage.TotalTokens)
				}
			case live.EventError:
				if ev.Error != nil {
					log.Fatalf("server error: %s: %s", ev.Error.Code, ev.Error.Message)
				}
			case live.EventTurnComplete:
				if audioBytes > 0 || transcript.Len() > 0 {
					fmt.Printf("[vision reply] %s (audio=%d bytes)\n", strings.TrimSpace(transcript.String()), audioBytes)
					return
				}
			}
		}
	}
}
