//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Command hunyuan_duplex showcases Tencent Hunyuan hy-realtime specific
// capabilities over the Taiji OpenAI-compatible WebSocket gateway:
//   - server_duplex_vad full-duplex turn detection
//   - GreetingConfig immediate assistant opening speech
//   - Pre-audio History injection via conversation.context.create
//   - Managed Yuanbao web search progress (EventWebSearchProgress)
//   - Speculation toggle (speculation=off) and speculative token usage breakdown
//   - Location query parameters (country/city) and memory_init_threshold
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	openairealtime "trpc.group/trpc-go/trpc-agent-go/model/realtime/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func main() {
	disableSpeculation := flag.Bool("disable-speculation", false, "Set speculation=off handshake param to disable pause-time speculative prefill billing")
	enableWebSearch := flag.Bool("web-search", true, "Enable managed Yuanbao web_search tool")
	greeting := flag.String("greeting", "你好，我是混元双工语音助手，请问有什么可以帮您？", "Opening greeting spoken immediately after handshake")
	city := flag.String("city", "深圳", "User city passed to Taiji gateway for local search grounding")
	memoryThreshold := flag.Int("memory-threshold", 8000, "Optional memory_init_threshold query param (0 omits)")
	flag.Parse()

	token := os.Getenv("HUNYUAN_REALTIME_TOKEN")
	if token == "" {
		token = os.Getenv("API_KEY")
	}
	if token == "" {
		log.Fatal("set HUNYUAN_REALTIME_TOKEN (or API_KEY) before running this example")
	}

	opts := []openairealtime.Option{
		openairealtime.WithAPIKey(token),
		openairealtime.WithSpeculationDisabled(*disableSpeculation),
		openairealtime.WithLocation(openairealtime.Location{Country: "中国", City: *city}),
	}
	if *memoryThreshold > 0 {
		opts = append(opts, openairealtime.WithMemoryInitThreshold(*memoryThreshold))
	}

	lm, err := openairealtime.NewHunyuanRealtime(opts...)
	if err != nil {
		log.Fatalf("init hy-realtime model: %v", err)
	}

	r := runner.NewRunner("hunyuan-duplex-demo", llmagent.New("hy-assistant"), runner.WithLiveModel(lm))
	defer func() { _ = r.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Strict hy-realtime handshake order is handled automatically by HunyuanDialect:
	//   session.created -> session.update -> session.updated -> conversation.context.create -> audio upload.
	ls, events, err := r.(runner.LiveRunner).RunLive(ctx, "hy-user", "hy-session-1", live.RunConfig{
		Session: live.SessionConfig{
			Instructions:           "你是专业简洁的中文语音客服，回答控制在两句话以内。",
			VAD:                    &live.VADConfig{Mode: live.VADModeServerDuplex},
			EnableManagedWebSearch: *enableWebSearch,
			Greeting: &live.GreetingConfig{
				Enable:  strings.TrimSpace(*greeting) != "",
				Content: *greeting,
			},
			// Pre-audio multi-turn history is automatically batched via conversation.context.create.
			History: []model.Message{
				model.NewUserMessage("我之前咨询过订单 2027001"),
				model.NewAssistantMessage("好的，已记录您的订单 2027001，正在派送中。"),
			},
		},
	})
	if err != nil {
		log.Fatalf("connect hy-realtime: %v", err)
	}
	defer func() { _ = ls.Close() }()

	// Stream one 20ms 16kHz mono PCM16 frame (640 bytes, mandatory input format on hy-realtime).
	if err := ls.SendAudio(ctx, live.AudioFrame{
		Data:      makeTone16kPCM(20, 440),
		Format:    live.PCM16kMono,
		Timestamp: time.Now(),
	}); err != nil {
		log.Fatalf("send 16k PCM frame: %v", err)
	}

	consumeHunyuanEvents(ctx, events)
}

func consumeHunyuanEvents(ctx context.Context, events <-chan *live.Event) {
	var (
		audioBytes int
		transcript strings.Builder
	)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			switch ev.Type {
			case live.EventSessionReady:
				fmt.Printf("[session.created] id=%s hy_speculation=%v\n", ev.SessionID, ev.Metadata["hy_speculation"])
			case live.EventVADSpeechPaused:
				fmt.Println("[vad] user speech paused (speculative prefill window)")
			case live.EventWebSearchProgress:
				if ev.WebSearch != nil {
					fmt.Printf("[managed web_search] status=%s queries=%v\n", ev.WebSearch.Status, ev.WebSearch.Queries)
				}
			case live.EventAudioDelta:
				if ev.Audio != nil {
					audioBytes += len(ev.Audio.Data)
				}
			case live.EventTranscriptDelta:
				if ev.Transcript != nil && ev.Transcript.Role == model.RoleAssistant {
					if ev.Transcript.Final {
						transcript.Reset()
						transcript.WriteString(ev.Transcript.Text)
					} else {
						transcript.WriteString(ev.Transcript.Text)
					}
				}
			case live.EventUsage:
				printHunyuanUsage(ev.Usage)
			case live.EventTurnComplete:
				fmt.Printf("[response.done] status=%s detail=%q audio=%d bytes transcript=%q\n",
					ev.Status, ev.StatusDetail, audioBytes, transcript.String())
				return
			case live.EventError:
				if ev.Error != nil {
					log.Printf("[error] %s: %s", ev.Error.Code, ev.Error.Message)
				}
			}
		}
	}
}

func printHunyuanUsage(u *live.Usage) {
	if u == nil {
		return
	}
	fmt.Printf("[usage] total=%d (in=%d, out=%d, cached_text=%d) web_search_calls=%d\n",
		u.TotalTokens, u.TotalInputTokens, u.TotalOutputTokens, u.CachedInputTextTokens, u.ManagedWebSearchCalls)
	if u.Speculative != nil {
		fmt.Printf("  └─ included speculative breakdown: total=%d (in=%d, out=%d, web_search_calls=%d)\n",
			u.Speculative.TotalTokens, u.Speculative.TotalInputTokens, u.Speculative.TotalOutputTokens, u.Speculative.ManagedWebSearchCalls)
	}
}

func makeTone16kPCM(durationMs int, freqHz float64) []byte {
	samples := 16000 * durationMs / 1000
	var buf bytes.Buffer
	buf.Grow(samples * 2)
	for i := range samples {
		v := int16(800 * math.Sin(2*math.Pi*freqHz*float64(i)/16000.0))
		_ = binary.Write(&buf, binary.LittleEndian, v)
	}
	return buf.Bytes()
}
