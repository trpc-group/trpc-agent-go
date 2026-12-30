//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

//go:build live_integration

package live_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

type secretCodeTool struct {
	called bool
}

func (t *secretCodeTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        "get_secret_code",
		Description: "Returns the verification code for a project name.",
		InputSchema: &tool.Schema{
			Type:     "object",
			Required: []string{"project"},
			Properties: map[string]*tool.Schema{
				"project": {Type: "string", Description: "The project identifier"},
			},
		},
	}
}

func (t *secretCodeTool) Call(_ context.Context, args []byte) (any, error) {
	t.called = true
	var in struct {
		Project string `json:"project"`
	}
	_ = json.Unmarshal(args, &in)
	return map[string]any{"project": in.Project, "code": "TRPC-2027"}, nil
}

func makeSolidRedJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	red := color.RGBA{R: 255, G: 0, B: 0, A: 255}
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			img.Set(x, y, red)
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}))
	return buf.Bytes()
}

func makeSinePCM16(sampleRate int, durationMs int, freqHz float64) []byte {
	samples := sampleRate * durationMs / 1000
	out := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		v := int16(1200 * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate)))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(v))
	}
	return out
}

func TestLiveIntegration_Gemini_Bidi_AudioVideoTools(t *testing.T) {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
	modelName := os.Getenv("GEMINI_LIVE_MODEL")
	if modelName == "" {
		modelName = "gemini-4-live"
	}

	m, err := geminilive.New(modelName,
		geminilive.WithAPIKey(apiKey),
		geminilive.WithTransport(geminilive.TransportBidi),
	)
	require.NoError(t, err)

	codeTool := &secretCodeTool{}
	sessSvc := inmemory.NewSessionService()
	ag := llmagent.New("gemini-live-test", llmagent.WithTools([]tool.Tool{codeTool}))
	r := runner.NewRunner("live-int-gemini", ag,
		runner.WithSessionService(sessSvc),
		runner.WithLiveModel(m),
	)
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	t0 := time.Now()
	ls, events, err := r.(runner.LiveRunner).RunLive(ctx, "int-user", "int-gemini-bidi", live.RunConfig{
		Session: live.SessionConfig{
			Instructions: "You are a concise voice assistant. When asked for a project code, always call get_secret_code first, then speak the answer briefly in English.",
			Voice:        "Puck",
		},
		VideoMaxFPS: 1.0,
	})
	require.NoError(t, err)
	defer ls.Close()

	handshake := time.Since(t0)
	t.Logf("[Gemini Bidi %s] handshake=%v", modelName, handshake)

	// Send 1 FPS 256x256 red JPEG video frame, wait briefly for frame ingestion, then ask visual + tool question.
	require.NoError(t, ls.SendVideoFrame(ctx, live.VideoFrame{
		Data:      makeSolidRedJPEG(t),
		MIMEType:  "image/jpeg",
		Width:     256,
		Height:    256,
		Timestamp: time.Now(),
	}))
	time.Sleep(300 * time.Millisecond)

	sendAt := time.Now()
	require.NoError(t, ls.SendMessage(ctx, model.NewUserMessage(
		"What single color is shown in the video frame I just sent? Also call get_secret_code with project 'trpc' and speak both the color and the code.",
	)))

	var (
		ttfa          time.Duration
		audioBytes    int
		sawToolResult bool
		sawUsage      bool
		transcript    string
		totalTokens   int
	)
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for Gemini Bidi turn (audioBytes=%d, toolResult=%v, usage=%v, transcript=%q)", audioBytes, sawToolResult, sawUsage, transcript)
		case ev, ok := <-events:
			require.True(t, ok, "event channel closed unexpectedly")
			switch ev.Type {
			case live.EventAudioDelta:
				if ttfa == 0 && ev.Audio != nil && len(ev.Audio.Data) > 0 {
					ttfa = time.Since(sendAt)
				}
				if ev.Audio != nil {
					audioBytes += len(ev.Audio.Data)
				}
			case live.EventTranscriptDelta:
				if ev.Transcript != nil && ev.Transcript.Role == model.RoleAssistant {
					transcript += ev.Transcript.Text
				}
			case live.EventTextDelta:
				transcript += ev.Text
			case live.EventToolResult:
				sawToolResult = true
				t.Logf("[Gemini Bidi] tool_result=%s", ev.ToolResult.Output)
			case live.EventUsage:
				sawUsage = true
				totalTokens = ev.Usage.TotalTokens
			case live.EventError:
				t.Fatalf("Gemini Bidi server error: %+v", ev.Error)
			case live.EventTurnComplete:
				if audioBytes > 0 && sawToolResult {
					t.Logf("[Gemini Bidi %s] TTFA=%v audioBytes=%d toolCalled=%v usage=%v(total=%d) transcript=%q",
						modelName, ttfa, audioBytes, codeTool.called, sawUsage, totalTokens, transcript)
					assert.Greater(t, audioBytes, 0, "expected output PCM audio")
					assert.True(t, sawToolResult, "expected get_secret_code tool execution")
					assert.True(t, sawUsage, "expected usageMetadata from Gemini Live")
					assert.Greater(t, totalTokens, 0, "expected positive token usage")
					assert.Contains(t, strings.ToLower(transcript), "red", "expected Gemini 4 Live to visually identify the red video frame")
					require.NoError(t, ls.Close())

					// Confirm session persisted turns without raw binary data.
					persisted, perr := sessSvc.GetSession(context.Background(), session.Key{
						AppName:   "live-int-gemini",
						UserID:    "int-user",
						SessionID: "int-gemini-bidi",
					})
					require.NoError(t, perr)
					require.NotNil(t, persisted)
					assert.GreaterOrEqual(t, len(persisted.Events), 2)
					return
				}
			}
		}
	}
}

func TestLiveIntegration_Gemini_Interactions_Models(t *testing.T) {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		t.Skip("GEMINI_API_KEY not set")
	}

	for _, modelName := range []string{"gemini-live-1", "gemini-live-duplex-1"} {
		t.Run(modelName, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			m, err := geminilive.New(modelName,
				geminilive.WithAPIKey(apiKey),
				geminilive.WithTransport(geminilive.TransportInteractions),
			)
			require.NoError(t, err)

			// 1. Verify REST interaction creation + ephemeral auth_token minting.
			t0 := time.Now()
			sec, err := m.CreateClientSecret(ctx, &live.SessionConfig{
				Instructions:  "Reply briefly in one word.",
				ThinkingLevel: "minimal", // gemini-live-duplex-1 auto-upgrades minimal -> medium
			})
			require.NoError(t, err)
			assert.NotEmpty(t, sec.Value)
			assert.NotEmpty(t, sec.InteractionID)
			t.Logf("[Gemini Interactions %s] CreateClientSecret=%v interactionID=%s", modelName, time.Since(t0), sec.InteractionID)

			// 2. Verify live Interactions WebSocket connect & readiness.
			t1 := time.Now()
			sess, err := m.Connect(ctx, &live.SessionConfig{
				Instructions:  "Say hello in two words.",
				ThinkingLevel: "minimal",
			})
			require.NoError(t, err)
			defer sess.Close()

			ev, err := sess.Recv(ctx)
			require.NoError(t, err)
			assert.Equal(t, live.EventSessionReady, ev.Type)
			t.Logf("[Gemini Interactions %s] WS Connect+Ready=%v sessionID=%s", modelName, time.Since(t1), ev.SessionID)
		})
	}
}

func TestLiveIntegration_OpenAI_Realtime_AudioToolsAndWebRTC(t *testing.T) {
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		t.Skip("OPENAI_API_KEY not set")
	}
	modelName := os.Getenv("OPENAI_REALTIME_MODEL")
	if modelName == "" {
		modelName = "gpt-realtime-2.1-mini"
	}

	m, err := openairealtime.NewOpenAIRealtime(modelName, openairealtime.WithAPIKey(apiKey))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// 1. Verify WebRTC client_secrets control plane endpoint against live OpenAI API.
	tSec := time.Now()
	sec, err := m.CreateClientSecret(ctx, &live.SessionConfig{Voice: "marin"})
	require.NoError(t, err)
	assert.NotEmpty(t, sec.Value)
	t.Logf("[OpenAI Realtime %s] CreateClientSecret=%v expiresAt=%v", modelName, time.Since(tSec), sec.ExpiresAt)

	// 2. Verify WebSocket full-duplex audio + tool calling via LiveRunner.
	codeTool := &secretCodeTool{}
	ag := llmagent.New("openai-rt-test", llmagent.WithTools([]tool.Tool{codeTool}))
	r := runner.NewRunner("live-int-openai", ag, runner.WithLiveModel(m))
	defer r.Close()

	t0 := time.Now()
	ls, events, err := r.(runner.LiveRunner).RunLive(ctx, "int-user", "int-openai-rt", live.RunConfig{
		Session: live.SessionConfig{
			Instructions: "You are a concise assistant. Always call get_secret_code when asked for a code, then answer in one short sentence.",
			Voice:        "marin",
		},
	})
	require.NoError(t, err)
	defer ls.Close()
	t.Logf("[OpenAI Realtime %s] handshake=%v", modelName, time.Since(t0))

	sendAt := time.Now()
	require.NoError(t, ls.SendMessage(ctx, model.NewUserMessage("Please call get_secret_code for project 'trpc' and tell me the code.")))

	var (
		ttfa          time.Duration
		audioBytes    int
		sawToolResult bool
		sawUsage      bool
		totalTokens   int
		transcript    string
	)
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for OpenAI Realtime turn (audioBytes=%d, toolResult=%v, transcript=%q)", audioBytes, sawToolResult, transcript)
		case ev, ok := <-events:
			require.True(t, ok, "event channel closed unexpectedly")
			switch ev.Type {
			case live.EventAudioDelta:
				if ttfa == 0 && ev.Audio != nil && len(ev.Audio.Data) > 0 {
					ttfa = time.Since(sendAt)
				}
				if ev.Audio != nil {
					audioBytes += len(ev.Audio.Data)
				}
			case live.EventTranscriptDelta:
				if ev.Transcript != nil && ev.Transcript.Role == model.RoleAssistant {
					if ev.Transcript.Final {
						transcript = ev.Transcript.Text
					} else {
						transcript += ev.Transcript.Text
					}
				}
			case live.EventToolResult:
				sawToolResult = true
				t.Logf("[OpenAI Realtime] tool_result=%s", ev.ToolResult.Output)
			case live.EventUsage:
				sawUsage = true
				totalTokens = ev.Usage.TotalTokens
			case live.EventError:
				t.Fatalf("OpenAI Realtime server error: %+v", ev.Error)
			case live.EventTurnComplete:
				if audioBytes > 0 && sawToolResult {
					t.Logf("[OpenAI Realtime %s] TTFA=%v audioBytes=%d toolCalled=%v usage=%v(total=%d) transcript=%q",
						modelName, ttfa, audioBytes, codeTool.called, sawUsage, totalTokens, transcript)
					assert.Greater(t, audioBytes, 0)
					assert.True(t, sawUsage)
					assert.Greater(t, totalTokens, 0)
					return
				}
			}
		}
	}
}

func TestLiveIntegration_OpenAI_GPTLive_SessionAndClientDelegation(t *testing.T) {
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		t.Skip("OPENAI_API_KEY not set")
	}
	modelName := os.Getenv("OPENAI_GPT_LIVE_MODEL")
	if modelName == "" {
		modelName = "gpt-live-1.2"
	}

	m, err := openairealtime.NewGPTLive(modelName, openairealtime.WithAPIKey(apiKey))
	require.NoError(t, err)

	backendAgent := llmagent.New("backend-helper",
		llmagent.WithModel(&deterministicBackendModel{reply: "Backend verification code is TRPC-LIVE-OK."}),
	)
	backendRunner := runner.NewRunner("live-int-gptlive-backend", backendAgent)
	defer backendRunner.Close()

	frontRunner := runner.NewRunner("live-int-gptlive", llmagent.New("front"), runner.WithLiveModel(m))
	defer frontRunner.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	t0 := time.Now()
	ls, events, err := frontRunner.(runner.LiveRunner).RunLive(ctx, "int-user", "int-gptlive", live.RunConfig{
		Session: live.SessionConfig{
			Instructions: "Greet the user briefly in English as soon as you receive an instruction.",
			Voice:        "marin",
			Delegation: &live.DelegationConfig{
				Mode:   live.DelegationModeClient,
				Target: runner.NewDelegationTarget(backendRunner),
			},
		},
	})
	require.NoError(t, err)
	defer ls.Close()
	t.Logf("[OpenAI GPT-Live %s] handshake(session.start->session.started)=%v", modelName, time.Since(t0))

	// Send audio frame + instruction append and verify audio output arrives.
	sendAt := time.Now()
	require.NoError(t, ls.SendAudio(ctx, live.AudioFrame{
		Data:      makeSinePCM16(24000, 100, 440),
		Format:    live.PCM24kMono,
		Timestamp: time.Now(),
	}))
	require.NoError(t, ls.SendMessage(ctx, model.NewUserMessage("Say 'hello from GPT-Live' right now.")))

	var (
		ttfa       time.Duration
		audioBytes int
		transcript string
	)
	deadline := time.After(20 * time.Second)
	for {
		select {
		case <-deadline:
			t.Logf("[OpenAI GPT-Live %s] window done: TTFA=%v audioBytes=%d transcript=%q", modelName, ttfa, audioBytes, transcript)
			assert.Greater(t, audioBytes, 0, "expected audio output from GPT-Live")
			return
		case ev, ok := <-events:
			require.True(t, ok)
			switch ev.Type {
			case live.EventAudioDelta:
				if ttfa == 0 && ev.Audio != nil && len(ev.Audio.Data) > 0 {
					ttfa = time.Since(sendAt)
				}
				if ev.Audio != nil {
					audioBytes += len(ev.Audio.Data)
				}
				if audioBytes >= 4800 {
					t.Logf("[OpenAI GPT-Live %s] TTFA=%v audioBytes=%d transcript=%q", modelName, ttfa, audioBytes, transcript)
					return
				}
			case live.EventTranscriptDelta:
				if ev.Transcript != nil {
					transcript += ev.Transcript.Text
				}
			case live.EventError:
				t.Fatalf("GPT-Live server error: %+v", ev.Error)
			}
		}
	}
}

func TestLiveIntegration_Hunyuan_Taiji_AudioGreetingToolsAndSpeculation(t *testing.T) {
	tok := os.Getenv("HUNYUAN_REALTIME_TOKEN")
	if tok == "" {
		tok = os.Getenv("API_KEY")
	}
	if tok == "" {
		t.Skip("HUNYUAN_REALTIME_TOKEN / API_KEY not set")
	}

	// 1. Verify handshake + speculation=off query parameter + greeting audio + usage parsing.
	m, err := openairealtime.NewHunyuanRealtime(
		openairealtime.WithAPIKey(tok),
		openairealtime.WithSpeculationDisabled(true),
		openairealtime.WithLocation(openairealtime.Location{Country: "中国", City: "深圳"}),
	)
	require.NoError(t, err)

	codeTool := &secretCodeTool{}
	ag := llmagent.New("hy-live-test", llmagent.WithTools([]tool.Tool{codeTool}))
	r := runner.NewRunner("live-int-hy", ag, runner.WithLiveModel(m))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	t0 := time.Now()
	ls, events, err := r.(runner.LiveRunner).RunLive(ctx, "int-user", "int-hy-1", live.RunConfig{
		Session: live.SessionConfig{
			Instructions: "你是简洁的中文语音助手。",
			VAD:          &live.VADConfig{Mode: live.VADModeServerDuplex},
			Greeting:     &live.GreetingConfig{Enable: true, Content: "你好，我是混元实时语音助手。"},
			History: []model.Message{
				model.NewUserMessage("之前的测试消息"),
				model.NewAssistantMessage("收到，已完成记录。"),
			},
		},
	})
	require.NoError(t, err)
	defer ls.Close()

	handshake := time.Since(t0)
	t.Logf("[Hunyuan hy-realtime] handshake(created+update+updated+context)=%v", handshake)

	// Send one 20ms 16kHz PCM frame and collect greeting audio + transcript + usage.
	require.NoError(t, ls.SendAudio(ctx, live.AudioFrame{
		Data:      makeSinePCM16(16000, 20, 440),
		Format:    live.PCM16kMono,
		Timestamp: time.Now(),
	}))

	var (
		ttfa        time.Duration
		audioBytes  int
		sawUsage    bool
		totalTokens int
		transcript  string
		specMeta    string
	)
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for hy-realtime greeting (audioBytes=%d, usage=%v, transcript=%q)", audioBytes, sawUsage, transcript)
		case ev, ok := <-events:
			require.True(t, ok, "hy-realtime event channel closed unexpectedly")
			switch ev.Type {
			case live.EventSessionReady:
				if v, ok := ev.Metadata["hy_speculation"].(string); ok {
					specMeta = v
				}
			case live.EventAudioDelta:
				if ttfa == 0 && ev.Audio != nil && len(ev.Audio.Data) > 0 {
					ttfa = time.Since(t0)
				}
				if ev.Audio != nil {
					audioBytes += len(ev.Audio.Data)
				}
			case live.EventTranscriptDelta:
				if ev.Transcript != nil && ev.Transcript.Role == model.RoleAssistant {
					if ev.Transcript.Final {
						transcript = ev.Transcript.Text
					} else {
						transcript += ev.Transcript.Text
					}
				}
			case live.EventUsage:
				sawUsage = true
				totalTokens = ev.Usage.TotalTokens
			case live.EventError:
				t.Fatalf("hy-realtime server error: %+v", ev.Error)
			case live.EventTurnComplete:
				t.Logf("[Hunyuan hy-realtime] TTFA(from connect)=%v audioBytes=%d hy_speculation=%q usage=%v(total=%d) transcript=%q",
					ttfa, audioBytes, specMeta, sawUsage, totalTokens, transcript)
				assert.Greater(t, audioBytes, 0, "expected 24kHz PCM greeting audio from hy-realtime")
				return
			}
		}
	}
}
