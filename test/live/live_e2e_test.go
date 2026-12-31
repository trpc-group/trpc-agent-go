//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package live_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	geminilive "trpc.group/trpc-go/trpc-agent-go/model/gemini/live"
	openairealtime "trpc.group/trpc-go/trpc-agent-go/model/realtime/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	realtime "trpc.group/trpc-go/trpc-agent-go/server/realtime"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	redissession "trpc.group/trpc-go/trpc-agent-go/session/redis"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type e2eWeatherTool struct{}

func (e2eWeatherTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        "get_weather",
		Description: "Returns current weather for a city.",
		InputSchema: &tool.Schema{
			Type:       "object",
			Required:   []string{"city"},
			Properties: map[string]*tool.Schema{"city": {Type: "string"}},
		},
	}
}

func (e2eWeatherTool) Call(_ context.Context, args []byte) (any, error) {
	var in struct {
		City string `json:"city"`
	}
	_ = json.Unmarshal(args, &in)
	return map[string]any{"city": in.City, "temp_c": 26, "condition": "sunny"}, nil
}

// deterministicBackendModel is an offline model.Model powering a real LLMAgent
// for Mode 3 Dual-Layer Delegation E2E tests.
type deterministicBackendModel struct {
	reply string
}

func (m *deterministicBackendModel) Info() model.Info { return model.Info{Name: "fake-backend-llm"} }

func (m *deterministicBackendModel) GenerateContent(
	_ context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 1)
	ch <- &model.Response{
		ID:      "backend-resp-1",
		Object:  model.ObjectTypeChatCompletion,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage(m.reply)}},
	}
	close(ch)
	return ch, nil
}

func TestE2E_ServerRealtime_GeminiLive_AudioVideoTools_And_RedisSession(t *testing.T) {
	mr := miniredis.RunT(t)
	redisSvc, err := redissession.NewService(redissession.WithRedisClientURL("redis://" + mr.Addr()))
	require.NoError(t, err)
	defer redisSvc.Close()

	upgrader := gws.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := upgrader.Upgrade(w, r, nil)
		if uerr != nil {
			return
		}
		defer conn.Close()
		// 1. Setup handshake.
		if _, _, rerr := conn.ReadMessage(); rerr != nil {
			return
		}
		_ = conn.WriteMessage(gws.TextMessage, []byte(`{"setupComplete":{}}`))

		// 2. React to incoming video frame & tool response.
		for {
			_, raw, rerr := conn.ReadMessage()
			if rerr != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(raw, &msg)
			if rt, ok := msg["realtimeInput"].(map[string]any); ok {
				if _, hasVideo := rt["video"]; hasVideo {
					_ = conn.WriteMessage(gws.TextMessage, []byte(`{"serverContent":{"inputTranscription":{"text":"What is the weather in Shenzhen?"}}}`))
					_ = conn.WriteMessage(gws.TextMessage, []byte(`{"toolCall":{"functionCalls":[{"id":"fc-e2e-1","name":"get_weather","args":{"city":"Shenzhen"}}]}}`))
				}
			}
			if _, hasToolResp := msg["toolResponse"]; hasToolResp {
				pcm := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4, 5, 6})
				_ = conn.WriteMessage(gws.TextMessage, []byte(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"`+pcm+`"}}]},"outputTranscription":{"text":"Shenzhen is 26C and sunny."}}}`))
				_ = conn.WriteMessage(gws.TextMessage, []byte(`{"sessionResumptionUpdate":{"newHandle":"gem-h-1","resumable":true}}`))
				_ = conn.WriteMessage(gws.TextMessage, []byte(`{"usageMetadata":{"promptTokenCount":80,"responseTokenCount":20,"totalTokenCount":100}}`))
				_ = conn.WriteMessage(gws.TextMessage, []byte(`{"serverContent":{"turnComplete":true}}`))
			}
		}
	}))
	defer mockGemini.Close()

	gemModel, err := geminilive.New("gemini-4-live",
		geminilive.WithAPIKey("test-key"),
		geminilive.WithBaseURL(mockGemini.URL),
		geminilive.WithPingInterval(0),
	)
	require.NoError(t, err)

	ag := llmagent.New("voice-agent", llmagent.WithTools([]tool.Tool{e2eWeatherTool{}}))
	r := runner.NewRunner("e2e-gemini-app", ag,
		runner.WithSessionService(redisSvc),
		runner.WithLiveModel(gemModel),
	)
	defer r.Close()

	srv, err := realtime.New(realtime.WithLiveRunner(r.(runner.LiveRunner)))
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime?user_id=u1&session_id=s-redis-1"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	require.NoError(t, err)

	// Send audio + 1 FPS JPEG video frame.
	audioB64 := base64.StdEncoding.EncodeToString(make([]byte, 640))
	imgB64 := base64.StdEncoding.EncodeToString([]byte("fake-jpeg-frame"))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"input_audio_buffer.append","sample_rate":16000,"audio":"`+audioB64+`"}`)))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"input_video_frame","mime_type":"image/jpeg","data":"`+imgB64+`"}`)))

	seen := map[string]bool{}
	for !(seen["session.created"] && seen["response.output_audio.delta"] && seen["response.tool_result"] && seen["session.usage"] && seen["session.resumption.updated"] && seen["response.done"]) {
		_, data, rerr := conn.Read(ctx)
		require.NoError(t, rerr)
		var env map[string]any
		require.NoError(t, json.Unmarshal(data, &env))
		typ, _ := env["type"].(string)
		seen[typ] = true
	}

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
	require.Eventually(t, func() bool { return srv.ActiveConnections() == 0 }, 2*time.Second, 10*time.Millisecond)

	// Verify discrete transcripts & tool results persisted to Redis (no raw binary frames!).
	sess, err := redisSvc.GetSession(ctx, session.Key{
		AppName:   "e2e-gemini-app",
		UserID:    "u1",
		SessionID: "s-redis-1",
	})
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.GreaterOrEqual(t, len(sess.Events), 2)
	for _, ev := range sess.Events {
		if ev.Response != nil && len(ev.Choices) > 0 {
			assert.NotContains(t, ev.Choices[0].Message.Content, "fake-jpeg-frame")
		}
	}
}

func TestE2E_ServerRealtime_HunyuanRealtime_AutoContinueAndSpeculativeUsage(t *testing.T) {
	var sentTypesMu sync.Mutex
	var sentTypes []string

	mockTaiji := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if uerr != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		ctx := r.Context()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.created","session":{"id":"hy-e2e-1"}}`))

		for {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(data, &msg)
			typ, _ := msg["type"].(string)
			sentTypesMu.Lock()
			sentTypes = append(sentTypes, typ)
			sentTypesMu.Unlock()

			switch typ {
			case "session.update":
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.updated","session":{"id":"hy-e2e-1"}}`))
			case "input_audio_buffer.append":
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"u1","delta":"深圳天气"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"u1","transcript":"深圳天气怎么样"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.function_call_arguments.done","response_id":"r1","item_id":"fc1","call_id":"hy-c1","name":"get_weather","arguments":"{\"city\":\"深圳\"}"}`))
			case "conversation.item.create":
				// hy-realtime auto-continues without response.create.
				pcm := base64.StdEncoding.EncodeToString([]byte{9, 8, 7, 6})
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_audio.delta","response_id":"r1","item_id":"a1","delta":"`+pcm+`"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_audio_transcript.done","response_id":"r1","item_id":"a1","transcript":"深圳今天26度晴天"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.done","response":{"id":"r1","status":"completed","usage":{"total_tokens":"320","input_tokens":"200","output_tokens":"120"}}}`))
			}
		}
	}))
	defer mockTaiji.Close()

	hyModel, err := openairealtime.NewHunyuanRealtime(
		openairealtime.WithAPIKey("taiji-e2e"),
		openairealtime.WithBaseURL("ws"+strings.TrimPrefix(mockTaiji.URL, "http")),
		openairealtime.WithPingInterval(0),
	)
	require.NoError(t, err)

	sessSvc := inmemory.NewSessionService()
	ag := llmagent.New("hy-agent", llmagent.WithTools([]tool.Tool{e2eWeatherTool{}}))
	r := runner.NewRunner("e2e-hy-app", ag,
		runner.WithSessionService(sessSvc),
		runner.WithLiveModel(hyModel),
	)
	defer r.Close()

	srv, err := realtime.New(
		realtime.WithLiveRunner(r.(runner.LiveRunner)),
		realtime.WithDefaultRunConfig(live.RunConfig{
			Session: live.SessionConfig{
				VAD: &live.VADConfig{Mode: live.VADModeServerDuplex},
			},
		}),
	)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/v1/realtime?user_id=u1&session_id=s-hy-1", nil)
	require.NoError(t, err)

	pcm16 := base64.StdEncoding.EncodeToString(make([]byte, 640))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"input_audio_buffer.append","sample_rate":16000,"audio":"`+pcm16+`"}`)))

	seen := map[string]bool{}
	for !(seen["response.output_audio.delta"] && seen["response.tool_result"] && seen["session.usage"] && seen["response.done"]) {
		_, data, rerr := conn.Read(ctx)
		require.NoError(t, rerr)
		var env map[string]any
		require.NoError(t, json.Unmarshal(data, &env))
		typ, _ := env["type"].(string)
		seen[typ] = true
	}

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
	require.Eventually(t, func() bool { return srv.ActiveConnections() == 0 }, 2*time.Second, 10*time.Millisecond)

	// Confirm NO response.create was sent after function_call_output on hy-realtime.
	sentTypesMu.Lock()
	for _, typ := range sentTypes {
		assert.NotEqual(t, "response.create", typ)
	}
	sentTypesMu.Unlock()
}

func TestE2E_DualLayerDelegation_GPTLive_To_RealLLMAgent(t *testing.T) {
	gotAppended := make(chan string, 1)

	mockGPTLive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if uerr != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		ctx := r.Context()

		// Wait session.start -> reply session.started -> immediately emit delegation request.
		if _, _, rerr := conn.Read(ctx); rerr != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.started","session_id":"live-dlg-1"}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.delegation.created","session_id":"live-dlg-1","delegation":{"call_id":"dlg-99","status":"initiated","intent":"fix failing auth tests"}}`))

		for {
			_, raw, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(raw, &msg)
			if msg["type"] == "session.instructions.append" {
				if instr, ok := msg["instructions"].(string); ok {
					gotAppended <- instr
				}
			}
		}
	}))
	defer mockGPTLive.Close()

	// Real backend Runner driving a real LLMAgent (with deterministic offline model).
	backendAgent := llmagent.New("coder-agent",
		llmagent.WithModel(&deterministicBackendModel{reply: "Fixed 3 failing tests in auth_test.go"}),
	)
	backendRunner := runner.NewRunner("backend-coder-app", backendAgent)
	defer backendRunner.Close()

	liveModel, err := openairealtime.NewGPTLive("gpt-live-1.2",
		openairealtime.WithAPIKey("sk-test"),
		openairealtime.WithBaseURL("ws"+strings.TrimPrefix(mockGPTLive.URL, "http")),
		openairealtime.WithPingInterval(0),
	)
	require.NoError(t, err)

	frontRunner := runner.NewRunner("concierge-app", llmagent.New("front"), runner.WithLiveModel(liveModel))
	defer frontRunner.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ls, _, err := frontRunner.(runner.LiveRunner).RunLive(ctx, "u1", "s-dlg-1", live.RunConfig{
		Session: live.SessionConfig{
			Delegation: &live.DelegationConfig{
				Mode:   live.DelegationModeClient,
				Target: runner.NewDelegationTarget(backendRunner),
			},
		},
	})
	require.NoError(t, err)
	defer ls.Close()

	select {
	case instr := <-gotAppended:
		assert.Contains(t, instr, "Fixed 3 failing tests in auth_test.go")
	case <-ctx.Done():
		t.Fatal("timed out waiting for backend LLMAgent result injected via session.instructions.append")
	}
}

func TestE2E_WebRTCControlPlane_OpenAI_And_Gemini(t *testing.T) {
	mockProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/realtime/client_secrets":
			_, _ = w.Write([]byte(`{"value":"ek_oai_1","expires_at":1800000000}`))
		case "/v1/live/sessions":
			_, _ = w.Write([]byte(`{"id":"oai_rtc_1","sdp":"v=0\r\no=oai-answer"}`))
		case "/v1beta/interactions":
			_, _ = w.Write([]byte(`{"id":"gem_inter_1"}`))
		case "/v1beta/interactions/gem_inter_1/auth_tokens":
			_, _ = w.Write([]byte(`{"token":"gem_ek_1","expire_time":"2030-01-01T00:00:00Z"}`))
		case "/v1beta/interactions/gem_inter_1:webrtc":
			_, _ = w.Write([]byte(`{"sdp":"v=0\r\no=gem-answer"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockProvider.Close()

	// 1. OpenAI GPT-Live via server/realtime control plane.
	oaiLive, err := openairealtime.NewGPTLive("gpt-live-1.2",
		openairealtime.WithAPIKey("sk-test"),
		openairealtime.WithHTTPBaseURL(mockProvider.URL+"/v1"),
	)
	require.NoError(t, err)
	oaiSrv, err := realtime.New(realtime.WithWebRTCNegotiator(oaiLive))
	require.NoError(t, err)
	oaiTS := httptest.NewServer(oaiSrv.Handler())
	defer oaiTS.Close()

	resp, err := http.Post(oaiTS.URL+"/v1/realtime/sdp", "application/json", strings.NewReader(`{"offer_sdp":"v=0\r\no=browser"}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var oaiAns live.SDPResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&oaiAns))
	assert.Equal(t, "v=0\r\no=oai-answer", oaiAns.AnswerSDP)

	// 2. Gemini Live Interactions via server/realtime control plane.
	gemLive, err := geminilive.New("gemini-live-duplex-1",
		geminilive.WithAPIKey("gem-key"),
		geminilive.WithBaseURL(mockProvider.URL),
	)
	require.NoError(t, err)
	gemSrv, err := realtime.New(realtime.WithWebRTCNegotiator(gemLive))
	require.NoError(t, err)
	gemTS := httptest.NewServer(gemSrv.Handler())
	defer gemTS.Close()

	secResp, err := http.Post(gemTS.URL+"/v1/realtime/client_secrets", "application/json", strings.NewReader(`{"thinking_level":"minimal"}`))
	require.NoError(t, err)
	defer secResp.Body.Close()
	assert.Equal(t, http.StatusOK, secResp.StatusCode)
	var gemSec live.ClientSecret
	require.NoError(t, json.NewDecoder(secResp.Body).Decode(&gemSec))
	assert.Equal(t, "gem_ek_1", gemSec.Value)
	assert.Equal(t, "gem_inter_1", gemSec.InteractionID)
}
