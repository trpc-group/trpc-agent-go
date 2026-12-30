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
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type geminiStubTool struct{ name string }

func (g *geminiStubTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        g.name,
		Description: "gemini test tool",
		InputSchema: &tool.Schema{
			Type:       "object",
			Required:   []string{"city"},
			Properties: map[string]*tool.Schema{"city": {Type: "string"}},
		},
	}
}

func TestGeminiLive_BidiGenerateContent_AudioVideoToolsAndResumption(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var clientMsgsMu sync.Mutex
	var clientMsgs []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "gem-key", r.Header.Get("x-goog-api-key"))
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// 1. Read setup and reply setupComplete.
		_, setupRaw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var setup map[string]any
		_ = json.Unmarshal(setupRaw, &setup)
		clientMsgsMu.Lock()
		clientMsgs = append(clientMsgs, setup)
		clientMsgsMu.Unlock()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"setupComplete":{}}`))

		// 2. Read subsequent realtime inputs & tool responses.
		for {
			_, raw, rerr := conn.ReadMessage()
			if rerr != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(raw, &msg)
			clientMsgsMu.Lock()
			clientMsgs = append(clientMsgs, msg)
			clientMsgsMu.Unlock()

			if rt, ok := msg["realtimeInput"].(map[string]any); ok {
				if _, hasVideo := rt["video"]; hasVideo {
					pcm := base64.StdEncoding.EncodeToString([]byte{10, 20, 30, 40})
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"`+pcm+`"}}]},"outputTranscription":{"text":"I see a red apple."}}}`))
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"toolCall":{"functionCalls":[{"id":"fc-1","name":"lookup_price","args":{"city":"Shenzhen"}}]}}`))
				}
			}
			if _, ok := msg["toolResponse"]; ok {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"sessionResumptionUpdate":{"newHandle":"gem-resume-99","resumable":true}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"usageMetadata":{"promptTokenCount":120,"responseTokenCount":45,"totalTokenCount":165,"cachedContentTokenCount":30}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"goAway":{"timeLeft":"45s"}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"serverContent":{"turnComplete":true}}`))
			}
		}
	}))
	defer srv.Close()

	m, err := New("gemini-4-live",
		WithAPIKey("gem-key"),
		WithBaseURL(srv.URL),
		WithAffectiveDialog(true),
		WithProactiveAudio(true),
		WithPingInterval(0),
	)
	require.NoError(t, err)
	assert.Equal(t, live.VideoInputContinuousFrames, m.Capabilities().VideoInputMode)
	assert.True(t, m.Capabilities().SupportsResumption)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := m.Connect(ctx, &live.SessionConfig{
		Instructions: "describe what you see",
		Voice:        "Puck",
		Tools:        []tool.Tool{&geminiStubTool{name: "lookup_price"}},
		History:      []model.Message{model.NewUserMessage("hi")},
	})
	require.NoError(t, err)
	defer sess.Close()

	ready, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventSessionReady, ready.Type)

	// Send audio + 1 FPS JPEG video concurrently.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		assert.NoError(t, sess.Send(ctx, live.Input{Audio: &live.AudioFrame{Data: make([]byte, 640), Format: live.PCM16kMono}}))
	}()
	go func() {
		defer wg.Done()
		assert.NoError(t, sess.Send(ctx, live.Input{Video: &live.VideoFrame{Data: []byte("fake-jpeg"), MIMEType: "image/jpeg"}}))
	}()
	wg.Wait()

	var sawAudio, sawTrans, sawTool, sawResume, sawUsage, sawGoAway, sawDone bool
	for !sawDone {
		ev, rerr := sess.Recv(ctx)
		require.NoError(t, rerr)
		switch ev.Type {
		case live.EventAudioDelta:
			sawAudio = true
			assert.Equal(t, []byte{10, 20, 30, 40}, ev.Audio.Data)
		case live.EventTranscriptDelta:
			sawTrans = true
			assert.Equal(t, "I see a red apple.", ev.Transcript.Text)
		case live.EventToolCall:
			sawTool = true
			assert.Equal(t, "fc-1", ev.ToolCall.CallID)
			require.NoError(t, sess.Send(ctx, live.Input{ToolResult: &live.ToolResultInput{CallID: "fc-1", Name: "lookup_price", Output: `{"price":5}`}}))
		case live.EventResumptionUpdate:
			sawResume = true
			assert.Equal(t, "gem-resume-99", ev.Resumption.Handle)
		case live.EventUsage:
			sawUsage = true
			assert.Equal(t, 165, ev.Usage.TotalTokens)
			assert.Equal(t, 30, ev.Usage.CachedInputTextTokens)
		case live.EventGoAway:
			sawGoAway = true
			assert.Equal(t, 45*time.Second, ev.GoAway.TimeLeft)
		case live.EventTurnComplete:
			sawDone = true
		}
	}
	assert.True(t, sawAudio && sawTrans && sawTool && sawResume && sawUsage && sawGoAway && sawDone)
}

func TestGeminiLive_InteractionsAPI_DuplexAndWebRTCControlPlane(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, false, body["store"])
			// gemini-live-duplex-1 must automatically upgrade "minimal" -> "medium".
			gc := body["generation_config"].(map[string]any)
			assert.Equal(t, "medium", gc["thinking_level"])
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"inter_duplex_1"}`))

		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions/inter_duplex_1/auth_tokens":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"ephem_gem_tok","expire_time":"2030-01-01T00:00:00Z"}`))

		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions/inter_duplex_1:webrtc":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sdp":"v=0\r\no=gem-answer"}`))

		case r.URL.Path == "/v1beta/interactions/live":
			assert.Equal(t, "ephem_gem_tok", r.URL.Query().Get("auth_token"))
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"serverContent":{"interrupted":true}}`))
			_, _, _ = conn.ReadMessage()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// gemini-live-duplex-1 auto-routes to TransportInteractions.
	m, err := New("gemini-live-duplex-1", WithAPIKey("gem-key"), WithBaseURL(srv.URL), WithPingInterval(0))
	require.NoError(t, err)
	assert.True(t, m.Capabilities().FullDuplex)
	assert.Equal(t, TransportInteractions, m.effectiveTransport("gemini-live-duplex-1"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. WebRTC control plane: ClientSecret + SDP negotiation.
	sec, err := m.CreateClientSecret(ctx, &live.SessionConfig{ThinkingLevel: "minimal"})
	require.NoError(t, err)
	assert.Equal(t, "ephem_gem_tok", sec.Value)
	assert.Equal(t, "inter_duplex_1", sec.InteractionID)

	sdpResp, err := m.NegotiateSDP(ctx, &live.SDPRequest{
		OfferSDP:      "v=0\r\no=offer",
		InteractionID: sec.InteractionID,
	})
	require.NoError(t, err)
	assert.Equal(t, "v=0\r\no=gem-answer", sdpResp.AnswerSDP)

	// 2. Live Interactions WS session.
	sess, err := m.Connect(ctx, &live.SessionConfig{ThinkingLevel: "minimal"})
	require.NoError(t, err)
	defer sess.Close()

	ev1, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventSessionReady, ev1.Type)
	assert.Equal(t, "inter_duplex_1", ev1.SessionID)

	ev2, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventInterrupted, ev2.Type)
}

func TestGeminiLive_VertexEndpointConstruction(t *testing.T) {
	m, err := New("gemini-4-live",
		WithBackend(genai.BackendVertexAI),
		WithProject("my-proj"),
		WithLocation("us-central1"),
		WithTokenProvider(func(context.Context) (string, error) { return "oauth-tok", nil }),
	)
	require.NoError(t, err)

	u, h, err := m.buildBidiEndpoint(context.Background(), &live.SessionConfig{})
	require.NoError(t, err)
	assert.Contains(t, u, "us-central1-aiplatform.googleapis.com")
	assert.Contains(t, u, "LlmBidiService/BidiGenerateContent")
	assert.Equal(t, "Bearer oauth-tok", h.Get("Authorization"))
	assert.Equal(t, "projects/my-proj/locations/us-central1/publishers/google/models/gemini-4-live", m.fullModelResourceName("gemini-4-live"))
}

func TestGeminiLive_OptionsEncodeDecodeAndVADCoverage(t *testing.T) {
	m, err := New("gemini-4-live",
		WithAPIKey("k"),
		WithAPIVersion("v1alpha"),
		WithTransport(TransportBidi),
		WithHTTPClient(&http.Client{Timeout: 3 * time.Second}),
		WithHeaders(http.Header{"X-Test": []string{"1"}}),
	)
	require.NoError(t, err)
	assert.Equal(t, "gemini-4-live", m.Info().Name)

	// Setup with VAD config + resumption handle.
	setup := m.buildBidiSetupMessage("gemini-4-live", &live.SessionConfig{
		Instructions:     "sys",
		Voice:            "Kore",
		ResumptionHandle: "resume-h",
		VAD: &live.VADConfig{
			Mode:              live.VADModeServer,
			SilenceDurationMs: 600,
			PrefixPaddingMs:   200,
		},
	})
	setupMap := setup["setup"].(map[string]any)
	assert.NotNil(t, setupMap["realtimeInputConfig"])
	assert.NotNil(t, setupMap["sessionResumption"])

	// Encode inputs: AudioStreamEnd, CommitTurn, Interrupt, Message (text+image), DelegationUpdate, ToolResult error.
	p, err := encodeGeminiInput(live.Input{AudioStreamEnd: true})
	require.NoError(t, err)
	assert.Contains(t, string(p), "audioStreamEnd")

	p, err = encodeGeminiInput(live.Input{CommitTurn: true})
	require.NoError(t, err)
	assert.Contains(t, string(p), "turnComplete")

	p, err = encodeGeminiInput(live.Input{Interrupt: &live.InterruptSignal{}})
	require.NoError(t, err)
	assert.Empty(t, p)

	imgMsg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: ptrGemString("what is this")},
			{Type: model.ContentTypeImage, Image: &model.Image{Data: []byte("jpg"), Format: "jpeg"}},
		},
	}
	p, err = encodeGeminiInput(live.Input{Message: &imgMsg})
	require.NoError(t, err)
	assert.Contains(t, string(p), "inlineData")

	// Plain user text message uses realtimeInput.text to stay correlated with realtimeInput.video.
	txtMsg := model.NewUserMessage("what color is this?")
	p, err = encodeGeminiInput(live.Input{Message: &txtMsg})
	require.NoError(t, err)
	assert.Contains(t, string(p), `"realtimeInput"`)
	assert.Contains(t, string(p), `"text":"what color is this?"`)

	p, err = encodeGeminiInput(live.Input{DelegationUpdate: &live.DelegationUpdate{Instructions: "done", Final: true}})
	require.NoError(t, err)
	assert.Contains(t, string(p), `"realtimeInput"`)
	assert.Contains(t, string(p), "done")

	p, err = encodeGeminiInput(live.Input{ToolResult: &live.ToolResultInput{CallID: "c1", Name: "fn", IsErr: true, Output: "boom"}})
	require.NoError(t, err)
	assert.Contains(t, string(p), "error")

	// Decode toolCallCancellation + inputTranscription + text part.
	evs, err := decodeGeminiServerMessage([]byte(`{"toolCallCancellation":{"ids":["c1","c2"]}}`))
	require.NoError(t, err)
	require.Len(t, evs, 1)
	assert.Equal(t, live.EventToolCallCancelled, evs[0].Type)
	assert.Equal(t, []string{"c1", "c2"}, evs[0].ToolCallCancellation.CallIDs)

	evs, err = decodeGeminiServerMessage([]byte(`{"serverContent":{"inputTranscription":{"text":"hello"},"modelTurn":{"parts":[{"text":"world"}]}}}`))
	require.NoError(t, err)
	require.Len(t, evs, 2)
	assert.Equal(t, live.EventTextDelta, evs[0].Type)
	assert.Equal(t, "world", evs[0].Text)
	assert.Equal(t, live.EventTranscriptDelta, evs[1].Type)
	assert.Equal(t, model.RoleUser, evs[1].Transcript.Role)

	// UpdateSession returns ErrUnsupported on Gemini Bidi.
	s := &geminiWSSession{}
	assert.ErrorIs(t, s.UpdateSession(context.Background(), live.SessionPatch{}), live.ErrUnsupported)
}

func ptrGemString(s string) *string { return &s }
