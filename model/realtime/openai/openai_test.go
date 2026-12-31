//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type stubTool struct {
	name string
}

func (s *stubTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        s.name,
		Description: "stub tool",
		InputSchema: &tool.Schema{
			Type:     "object",
			Required: []string{"q"},
			Properties: map[string]*tool.Schema{
				"q": {Type: "string"},
			},
		},
	}
}

func TestOpenAIRealtime_FullDuplex_Tools_Truncate_And_ConcurrentSend(t *testing.T) {
	var receivedMu sync.Mutex
	var received []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		assert.Equal(t, "gpt-realtime-2.1", r.URL.Query().Get("model"))

		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")

		ctx := r.Context()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.created","session":{"id":"sess_oai_1"}}`))

		// Read client frames and respond on audio/tool/interrupt.
		for {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(data, &msg)
			receivedMu.Lock()
			received = append(received, msg)
			receivedMu.Unlock()

			switch msg["type"] {
			case "session.update":
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.updated","session":{"id":"sess_oai_1"}}`))
			case "input_audio_buffer.append":
				audioOut := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_audio.delta","response_id":"r1","item_id":"i1","delta":"`+audioOut+`"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.function_call_arguments.done","response_id":"r1","item_id":"i2","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"go\"}"}`))
			case "response.create":
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.done","response":{"id":"r1","status":"completed","usage":{"total_tokens":300,"input_tokens":200,"output_tokens":100,"input_token_details":{"text_tokens":150,"audio_tokens":50,"cached_tokens":100},"output_token_details":{"text_tokens":20,"audio_tokens":80}}}}`))
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	m, err := NewOpenAIRealtime("gpt-realtime-2.1", WithAPIKey("test-key"), WithBaseURL(wsURL), WithPingInterval(0))
	require.NoError(t, err)
	assert.True(t, m.Capabilities().SupportsTruncate)
	assert.True(t, m.Capabilities().SupportsWebRTC)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := m.Connect(ctx, &live.SessionConfig{
		Instructions: "be concise",
		Voice:        "marin",
		Tools:        []tool.Tool{&stubTool{name: "lookup"}},
		History:      []model.Message{model.NewUserMessage("prior hello")},
	})
	require.NoError(t, err)

	// First event should be EventSessionReady.
	ev, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventSessionReady, ev.Type)
	assert.Equal(t, "sess_oai_1", ev.SessionID)

	// Concurrent sends (audio + discrete image + tool result + interrupt truncate).
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		assert.NoError(t, sess.Send(ctx, live.Input{Audio: &live.AudioFrame{Data: []byte{9, 8, 7, 6}, Format: live.PCM24kMono}}))
	}()
	go func() {
		defer wg.Done()
		assert.NoError(t, sess.Send(ctx, live.Input{Video: &live.VideoFrame{Data: []byte("jpeg"), MIMEType: "image/jpeg"}}))
	}()
	go func() {
		defer wg.Done()
		assert.NoError(t, sess.Send(ctx, live.Input{Interrupt: &live.InterruptSignal{ItemID: "i1", PlaybackOffset: 1200 * time.Millisecond}}))
	}()
	wg.Wait()

	// Collect events until tool call, then return tool result and wait for usage + turn complete.
	var sawAudio, sawTool, sawUsage, sawDone bool
	for !sawDone {
		ev, rerr := sess.Recv(ctx)
		require.NoError(t, rerr)
		switch ev.Type {
		case live.EventAudioDelta:
			sawAudio = true
			assert.Equal(t, []byte{1, 2, 3, 4}, ev.Audio.Data)
		case live.EventToolCall:
			sawTool = true
			assert.Equal(t, "call_1", ev.ToolCall.CallID)
			require.NoError(t, sess.Send(ctx, live.Input{ToolResult: &live.ToolResultInput{CallID: "call_1", Output: `{"ok":true}`}}))
		case live.EventUsage:
			sawUsage = true
			assert.Equal(t, 300, ev.Usage.TotalTokens)
			assert.Equal(t, 50, ev.Usage.InputAudioTokens)
			assert.Equal(t, 80, ev.Usage.OutputAudioTokens)
		case live.EventTurnComplete:
			sawDone = true
		}
	}
	assert.True(t, sawAudio && sawTool && sawUsage && sawDone)
	require.NoError(t, sess.Close())

	// Verify conversation.item.truncate and response.create after tool output were transmitted.
	receivedMu.Lock()
	var sawTruncate, sawRespCreate bool
	for _, msg := range received {
		if msg["type"] == "conversation.item.truncate" {
			sawTruncate = true
			assert.Equal(t, float64(1200), msg["audio_end_ms"])
		}
		if msg["type"] == "response.create" {
			sawRespCreate = true
		}
	}
	receivedMu.Unlock()
	assert.True(t, sawTruncate)
	assert.True(t, sawRespCreate)
}

func TestOpenAIRealtime_WebRTCControlPlane(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/realtime/client_secrets":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":"ek_ephemeral_123","expires_at":1800000000}`))
		case "/v1/realtime/calls":
			assert.True(t, strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data"))
			w.Header().Set("Location", "/v1/realtime/calls/call_rtc_99")
			w.Header().Set("Content-Type", "application/sdp")
			_, _ = w.Write([]byte("v=0\r\no=answer"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	m, err := NewOpenAIRealtime("gpt-realtime-2.1", WithAPIKey("sk-test"), WithHTTPBaseURL(srv.URL+"/v1"))
	require.NoError(t, err)

	sec, err := m.CreateClientSecret(context.Background(), &live.SessionConfig{Voice: "marin"})
	require.NoError(t, err)
	assert.Equal(t, "ek_ephemeral_123", sec.Value)
	assert.False(t, sec.ExpiresAt.IsZero())

	ans, err := m.NegotiateSDP(context.Background(), &live.SDPRequest{
		OfferSDP: "v=0\r\no=offer",
		Session:  &live.SessionConfig{Instructions: "hi"},
	})
	require.NoError(t, err)
	assert.Equal(t, "v=0\r\no=answer", ans.AnswerSDP)
	assert.Equal(t, "call_rtc_99", ans.CallID)
}

func TestOpenAIRealtime_CancelDialRespectsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	m, err := NewOpenAIRealtime("gpt-realtime-2.1", WithBaseURL("ws://127.0.0.1:1/v1/realtime"))
	require.NoError(t, err)

	_, err = m.Connect(ctx, &live.SessionConfig{})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestOpenAIRealtime_CleanEOFOnServerClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"session.created","session":{"id":"s1"}}`))
		_ = conn.Close(websocket.StatusNormalClosure, "bye")
	}))
	defer srv.Close()

	m, err := NewOpenAIRealtime("gpt-realtime-2.1", WithBaseURL("ws"+strings.TrimPrefix(srv.URL, "http")), WithPingInterval(0))
	require.NoError(t, err)

	sess, err := m.Connect(context.Background(), &live.SessionConfig{})
	require.NoError(t, err)
	defer sess.Close()

	ev, err := sess.Recv(context.Background())
	require.NoError(t, err)
	assert.Equal(t, live.EventSessionReady, ev.Type)

	_, err = sess.Recv(context.Background())
	assert.ErrorIs(t, err, io.EOF)
}

func TestOpenAIRealtime_EncodeDecodeAndPatchCoverage(t *testing.T) {
	m, err := NewOpenAIRealtime("gpt-realtime-2.1",
		WithAPIKey("sk-cov"),
		WithHTTPClient(&http.Client{Timeout: 2 * time.Second}),
		WithHeaders(http.Header{"X-Custom": []string{"v1"}}),
		WithReadLimit(4<<20),
	)
	require.NoError(t, err)
	assert.Equal(t, "gpt-realtime-2.1", m.Info().Name)

	d := NewOpenAIRealtimeDialect()

	// Audio format mapping.
	assert.Equal(t, "audio/pcmu", openAIAudioFormat(live.AudioFormat{Codec: live.AudioCodecPCMU, SampleRate: 8000, Channels: 1})["type"])
	assert.Equal(t, "audio/pcma", openAIAudioFormat(live.AudioFormat{Codec: live.AudioCodecPCMA, SampleRate: 8000, Channels: 1})["type"])
	assert.Equal(t, "audio/pcm", openAIAudioFormat(live.PCM24kMono)["type"])

	// EncodeSessionPatch.
	patchFrame, err := d.EncodeSessionPatch(live.SessionPatch{
		Instructions: ptrString("new instr"),
		Voice:        ptrString("cedar"),
		Tools:        []tool.Tool{&stubTool{name: "t1"}},
		ToolsSet:     true,
		ToolChoice:   ptrString("auto"),
	})
	require.NoError(t, err)
	assert.Contains(t, string(patchFrame), "session.update")
	assert.Contains(t, string(patchFrame), "cedar")

	// EncodeInput: CommitTurn, DeleteItemID, Message with text+image, DelegationUpdate.
	frames, err := d.EncodeInput(live.Input{CommitTurn: true})
	require.NoError(t, err)
	assert.Len(t, frames, 2)

	frames, err = d.EncodeInput(live.Input{DeleteItemID: "item_del_1"})
	require.NoError(t, err)
	assert.Contains(t, string(frames[0]), "conversation.item.delete")

	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: ptrString("look")},
			{Type: model.ContentTypeImage, Image: &model.Image{Data: []byte("img"), Format: "png"}},
		},
	}
	frames, err = d.EncodeInput(live.Input{Message: &msg})
	require.NoError(t, err)
	assert.Contains(t, string(frames[0]), "input_image")

	frames, err = d.EncodeInput(live.Input{DelegationUpdate: &live.DelegationUpdate{Instructions: "bg result", Final: true}})
	require.NoError(t, err)
	assert.Len(t, frames, 2)

	// DecodeServerEvent variants.
	cases := []struct {
		raw      string
		wantType live.EventType
	}{
		{`{"type":"input_audio_buffer.speech_started","item_id":"u1"}`, live.EventVADSpeechStarted},
		{`{"type":"input_audio_buffer.speech_stopped","item_id":"u1"}`, live.EventVADSpeechStopped},
		{`{"type":"conversation.item.input_audio_transcription.delta","item_id":"u1","delta":"hi"}`, live.EventTranscriptDelta},
		{`{"type":"conversation.item.input_audio_transcription.completed","item_id":"u1","transcript":"hi there"}`, live.EventTranscriptDelta},
		{`{"type":"response.output_audio_transcript.delta","response_id":"r1","item_id":"a1","delta":"yo"}`, live.EventTranscriptDelta},
		{`{"type":"response.output_audio_transcript.done","response_id":"r1","item_id":"a1","transcript":"yo!"}`, live.EventTranscriptDelta},
		{`{"type":"response.output_text.delta","response_id":"r1","item_id":"a1","delta":"txt"}`, live.EventTextDelta},
		{`{"type":"response.cancelled","response_id":"r1"}`, live.EventInterrupted},
		{`{"type":"error","error":{"type":"invalid_request","code":"bad","message":"oops"}}`, live.EventError},
	}
	for _, tc := range cases {
		evs, derr := d.DecodeServerEvent([]byte(tc.raw))
		require.NoError(t, derr)
		require.Len(t, evs, 1)
		assert.Equal(t, tc.wantType, evs[0].Type)
	}

	// flexInt / flexStatusDetails JSON decoding.
	var fi flexInt
	require.NoError(t, json.Unmarshal([]byte(`"42"`), &fi))
	assert.Equal(t, 42, int(fi))
	require.NoError(t, json.Unmarshal([]byte(`null`), &fi))
	assert.Equal(t, 0, int(fi))

	var sd flexStatusDetails
	require.NoError(t, json.Unmarshal([]byte(`{"type":"incomplete","reason":"max_output_tokens"}`), &sd))
	assert.Equal(t, "max_output_tokens", string(sd))
}

func ptrString(s string) *string { return &s }
