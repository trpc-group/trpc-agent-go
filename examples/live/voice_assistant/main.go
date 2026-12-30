//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Command voice_assistant demonstrates direct SDK usage of runner.LiveRunner:
// bidirectional audio/text streaming, non-blocking async tool calls, optional
// WAV output recording, and discrete session.Service transcript persistence.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	geminilive "trpc.group/trpc-go/trpc-agent-go/model/gemini/live"
	openairealtime "trpc.group/trpc-go/trpc-agent-go/model/realtime/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type weatherTool struct{}

func (weatherTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        "get_weather",
		Description: "Returns current weather conditions for a given city.",
		InputSchema: &tool.Schema{
			Type:     "object",
			Required: []string{"city"},
			Properties: map[string]*tool.Schema{
				"city": {Type: "string", Description: "City name"},
			},
		},
	}
}

func (weatherTool) Call(_ context.Context, args []byte) (any, error) {
	var in struct {
		City string `json:"city"`
	}
	_ = json.Unmarshal(args, &in)
	if in.City == "" {
		in.City = "Shenzhen"
	}
	return map[string]any{
		"city":      in.City,
		"temp_c":    26,
		"condition": "sunny",
		"checked":   time.Now().Format(time.Kitchen),
	}, nil
}

func main() {
	provider := flag.String("provider", "gemini", "Provider: gemini | openai | hunyuan")
	modelName := flag.String("model", "", "Override model name")
	voice := flag.String("voice", "", "Optional output voice name")
	prompt := flag.String("prompt", "", "Single-turn prompt (leave empty for interactive stdin mode)")
	outWAV := flag.String("out-wav", "", "Optional path to save model output PCM audio as a 24kHz mono WAV file")
	flag.Parse()

	lm, err := buildLiveModel(*provider, *modelName)
	if err != nil {
		log.Fatalf("init live model: %v", err)
	}

	sessSvc := inmemory.NewSessionService()
	ag := llmagent.New("voice-assistant", llmagent.WithTools([]tool.Tool{weatherTool{}}))
	r := runner.NewRunner("voice-assistant-demo", ag,
		runner.WithSessionService(sessSvc),
		runner.WithLiveModel(lm),
	)
	defer func() { _ = r.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ls, events, err := r.(runner.LiveRunner).RunLive(ctx, "demo-user", "demo-session", live.RunConfig{
		Session: live.SessionConfig{
			Instructions: "You are a concise real-time voice assistant. Use get_weather when asked about weather.",
			Voice:        *voice,
		},
		IdleTimeout: 3 * time.Minute,
	})
	if err != nil {
		log.Fatalf("start live session: %v", err)
	}
	defer func() { _ = ls.Close() }()

	var (
		audioMu  sync.Mutex
		audioBuf bytes.Buffer
		turnDone = make(chan struct{}, 4)
	)

	go consumeEvents(events, &audioMu, &audioBuf, turnDone)

	if strings.TrimSpace(*prompt) != "" {
		runSingleTurn(ctx, ls, *prompt, turnDone)
	} else {
		runInteractiveLoop(ctx, ls)
	}

	_ = ls.Close()
	if *outWAV != "" {
		audioMu.Lock()
		pcm := append([]byte(nil), audioBuf.Bytes()...)
		audioMu.Unlock()
		if err := writePCM24kWAV(*outWAV, pcm); err != nil {
			log.Printf("save wav failed: %v", err)
		} else {
			log.Printf("saved %d PCM bytes to %s", len(pcm), *outWAV)
		}
	}

	printPersistedSession(sessSvc, "voice-assistant-demo", "demo-user", "demo-session")
}

func buildLiveModel(provider, modelName string) (live.Model, error) {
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
	case "hunyuan":
		return openairealtime.NewHunyuanRealtime()
	default:
		return nil, fmt.Errorf("unsupported provider %q (expected gemini|openai|hunyuan)", provider)
	}
}

func consumeEvents(
	events <-chan *live.Event,
	audioMu *sync.Mutex,
	audioBuf *bytes.Buffer,
	turnDone chan<- struct{},
) {
	var totalBytes int
	for ev := range events {
		switch ev.Type {
		case live.EventSessionReady:
			fmt.Printf("[ready] session=%s\n", ev.SessionID)
		case live.EventAudioDelta:
			if ev.Audio != nil {
				audioMu.Lock()
				_, _ = audioBuf.Write(ev.Audio.Data)
				audioMu.Unlock()
				totalBytes += len(ev.Audio.Data)
			}
		case live.EventTranscriptDelta:
			if ev.Transcript != nil {
				fmt.Printf("[%s transcript] %s\n", ev.Transcript.Role, ev.Transcript.Text)
			}
		case live.EventTextDelta:
			fmt.Print(ev.Text)
		case live.EventToolCall:
			if ev.ToolCall != nil {
				fmt.Printf("\n[tool call] %s(%s)\n", ev.ToolCall.Name, ev.ToolCall.Arguments)
			}
		case live.EventToolResult:
			if ev.ToolResult != nil {
				fmt.Printf("[tool result] %s => %s\n", ev.ToolResult.Name, ev.ToolResult.Output)
			}
		case live.EventUsage:
			if ev.Usage != nil {
				fmt.Printf("[usage] total=%d input=%d output=%d\n",
					ev.Usage.TotalTokens, ev.Usage.TotalInputTokens, ev.Usage.TotalOutputTokens)
			}
		case live.EventTurnComplete:
			fmt.Printf("[turn complete] received_audio=%d bytes\n", totalBytes)
			select {
			case turnDone <- struct{}{}:
			default:
			}
		case live.EventError:
			if ev.Error != nil {
				fmt.Printf("[error] %s: %s\n", ev.Error.Code, ev.Error.Message)
			}
		}
	}
}

func runSingleTurn(ctx context.Context, ls runner.LiveSession, prompt string, turnDone <-chan struct{}) {
	if err := ls.SendMessage(ctx, model.NewUserMessage(prompt)); err != nil {
		log.Fatalf("send message: %v", err)
	}
	select {
	case <-turnDone:
	case <-time.After(30 * time.Second):
		log.Println("timed out waiting for turn completion")
	case <-ctx.Done():
	}
}

func runInteractiveLoop(ctx context.Context, ls runner.LiveSession) {
	fmt.Println("Interactive Live Voice Assistant. Type a message and press Enter ('/interrupt' to barge in, '/quit' to exit):")
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch line {
		case "":
			continue
		case "/quit", "/exit":
			return
		case "/interrupt":
			_ = ls.Interrupt(ctx, 0)
			fmt.Println("[sent barge-in interrupt]")
		default:
			if err := ls.SendMessage(ctx, model.NewUserMessage(line)); err != nil {
				log.Printf("send error: %v", err)
				return
			}
		}
	}
}

func printPersistedSession(svc session.Service, app, userID, sessionID string) {
	sess, err := svc.GetSession(context.Background(), session.Key{
		AppName: app, UserID: userID, SessionID: sessionID,
	})
	if err != nil || sess == nil {
		return
	}
	fmt.Printf("\n[session.Service] persisted %d discrete milestone events (zero raw audio stored):\n", len(sess.Events))
	for i, ev := range sess.Events {
		if ev.Response != nil && len(ev.Choices) > 0 {
			m := ev.Choices[0].Message
			fmt.Printf("  #%d role=%s content=%q\n", i+1, m.Role, m.Content)
		}
	}
}

func writePCM24kWAV(path string, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	const (
		sampleRate    = 24000
		numChannels   = 1
		bitsPerSample = 16
	)
	byteRate := uint32(sampleRate * numChannels * bitsPerSample / 8)
	blockAlign := uint16(numChannels * bitsPerSample / 8)
	if len(pcm) > math.MaxUint32-36 {
		return fmt.Errorf("pcm buffer too large for WAV header: %d bytes", len(pcm))
	}
	dataSize := uint32(len(pcm)) // #nosec G115 -- bounds checked above
	chunkSize := 36 + dataSize

	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, chunkSize)
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(numChannels))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, byteRate)
	_ = binary.Write(&buf, binary.LittleEndian, blockAlign)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, dataSize)
	buf.Write(pcm)
	return os.WriteFile(path, buf.Bytes(), 0o600)
}
