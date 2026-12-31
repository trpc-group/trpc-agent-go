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

func TestHunyuanRealtime_ProtocolDifferencesAndExtensions(t *testing.T) {
	var sentMu sync.Mutex
	var sentOrder []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "hy-realtime", q.Get("model"))
		assert.Equal(t, "taiji-tok", q.Get("token"))
		assert.Equal(t, "off", q.Get("speculation"))
		assert.Equal(t, "8000", q.Get("memory_init_threshold"))
		assert.Equal(t, "深圳", q.Get("city"))

		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		ctx := r.Context()

		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.created","session":{"id":"oai-hy-1","hy_speculation":"off"}}`))

		for {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(data, &msg)
			typ, _ := msg["type"].(string)
			sentMu.Lock()
			sentOrder = append(sentOrder, typ)
			sentMu.Unlock()

			switch typ {
			case "session.update":
				sessObj := msg["session"].(map[string]any)
				audioObj := sessObj["audio"].(map[string]any)
				inObj := audioObj["input"].(map[string]any)
				tdObj := inObj["turn_detection"].(map[string]any)
				assert.Equal(t, "server_duplex_vad", tdObj["type"])
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.updated","session":{"id":"oai-hy-1","hy_speculation":"off"}}`))
			case "conversation.context.create":
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.context.created","count":2}`))
			case "input_audio_buffer.append":
				// Emit hy-realtime full-replacement user delta, managed web_search, function call, audio, string usage.
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"u1","delta":"查订单"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.web_search_call.searching","response_id":"resp_1","call_id":"ws_1","queries":["深圳天气"]}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.function_call_arguments.done","response_id":"resp_1","item_id":"fc1","call_id":"call_hy_1","name":"query_order","arguments":"{\"id\":\"123\"}"}`))
			case "conversation.item.create":
				// Server automatically continues after function_call_output without requiring response.create!
				pcm := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_audio.delta","response_id":"resp_1","item_id":"a1","delta":"`+pcm+`"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{
					"type":"response.done",
					"response":{
						"id":"resp_1",
						"status":"incomplete",
						"status_details":"max_output_tokens",
						"usage":{
							"total_tokens":"4059",
							"input_tokens":"2600",
							"output_tokens":"1459",
							"input_token_details":{"text_tokens":"2528","audio_tokens":"72","cached_tokens":"2368","cached_tokens_details":{"text_tokens":"2368","audio_tokens":"0"}},
							"output_token_details":{"text_tokens":"173","audio_tokens":"1286"},
							"speculative_token_details":{
								"total_tokens":"1788","input_tokens":"1286","output_tokens":"502",
								"input_token_details":{"text_tokens":"1264","audio_tokens":"22","cached_tokens":"1216","cached_tokens_details":{"text_tokens":"1216","audio_tokens":"0"}},
								"output_token_details":{"text_tokens":"67","audio_tokens":"435"}
							},
							"web_search":{"calls":2,"queries":3,"speculative":{"calls":1,"queries":1}}
						}
					}
				}`))
			}
		}
	}))
	defer srv.Close()

	m, err := NewHunyuanRealtime(
		WithAPIKey("taiji-tok"),
		WithBaseURL("ws"+strings.TrimPrefix(srv.URL, "http")),
		WithSpeculationDisabled(true),
		WithMemoryInitThreshold(8000),
		WithLocation(Location{Country: "中国", City: "深圳"}),
		WithPingInterval(0),
	)
	require.NoError(t, err)
	assert.Equal(t, live.VideoInputNone, m.Capabilities().VideoInputMode)
	assert.False(t, m.Capabilities().SupportsTruncate)
	assert.True(t, m.Capabilities().SupportsManagedWebSearch)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := m.Connect(ctx, &live.SessionConfig{
		Instructions:           "你是客服助手",
		VAD:                    &live.VADConfig{Mode: live.VADModeSemantic}, // auto-maps to server_duplex_vad
		EnableManagedWebSearch: true,
		Greeting:               &live.GreetingConfig{Enable: true, Content: "你好，请问有什么可以帮您？"},
		Tools:                  []tool.Tool{&stubTool{name: "query_order"}},
		History: []model.Message{
			model.NewUserMessage("订单123"),
			model.NewAssistantMessage("已签收"),
		},
	})
	require.NoError(t, err)

	readyEv, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventSessionReady, readyEv.Type)
	assert.Equal(t, "off", readyEv.Metadata["hy_speculation"])

	// Unsupported video & wrong audio rate must fail fast.
	assert.ErrorIs(t, sess.Send(ctx, live.Input{Video: &live.VideoFrame{Data: []byte("jpg")}}), live.ErrUnsupported)
	assert.ErrorIs(t, sess.Send(ctx, live.Input{Audio: &live.AudioFrame{Data: make([]byte, 640), Format: live.PCM24kMono}}), live.ErrInvalidAudioFormat)

	// Send valid 16kHz PCM audio chunk.
	require.NoError(t, sess.Send(ctx, live.Input{Audio: &live.AudioFrame{Data: make([]byte, 640), Format: live.PCM16kMono}}))

	var sawUserReplace, sawSearch, sawTool, sawUsage, sawTurnDone bool
	for !sawTurnDone {
		ev, rerr := sess.Recv(ctx)
		require.NoError(t, rerr)
		switch ev.Type {
		case live.EventTranscriptDelta:
			if ev.Transcript.Role == model.RoleUser {
				sawUserReplace = ev.Transcript.Replace
				assert.Equal(t, "查订单", ev.Transcript.Text)
			}
		case live.EventWebSearchProgress:
			sawSearch = true
			assert.Equal(t, "searching", ev.WebSearch.Status)
			assert.Equal(t, []string{"深圳天气"}, ev.WebSearch.Queries)
		case live.EventToolCall:
			sawTool = true
			assert.Equal(t, "call_hy_1", ev.ToolCall.CallID)
			require.NoError(t, sess.Send(ctx, live.Input{ToolResult: &live.ToolResultInput{CallID: "call_hy_1", Output: `{"status":"delivered"}`}}))
		case live.EventUsage:
			sawUsage = true
			assert.Equal(t, 4059, ev.Usage.TotalTokens)
			assert.Equal(t, 2368, ev.Usage.CachedInputTextTokens)
			assert.Equal(t, 2, ev.Usage.ManagedWebSearchCalls)
			assert.Equal(t, 3, ev.Usage.ManagedWebSearchQueries)
			require.NotNil(t, ev.Usage.Speculative)
			assert.Equal(t, 1788, ev.Usage.Speculative.TotalTokens)
			assert.Equal(t, 1, ev.Usage.Speculative.ManagedWebSearchCalls)
		case live.EventTurnComplete:
			sawTurnDone = true
			assert.Equal(t, "incomplete", ev.Status)
			assert.Equal(t, "max_output_tokens", ev.StatusDetail)
		}
	}
	assert.True(t, sawUserReplace && sawSearch && sawTool && sawUsage && sawTurnDone)
	require.NoError(t, sess.Close())

	// Verify strict protocol ordering: session.update -> conversation.context.create -> input_audio_buffer.append -> conversation.item.create (and NO response.create!).
	sentMu.Lock()
	assert.Equal(t, []string{
		"session.update",
		"conversation.context.create",
		"input_audio_buffer.append",
		"conversation.item.create",
	}, sentOrder)
	sentMu.Unlock()
}

func TestHunyuanRealtime_AuthFailureAndValidation(t *testing.T) {
	// Auth failure: Taiji accepts WS upgrade then closes before session.created.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusPolicyViolation, "Authentication failed")
	}))
	defer srv.Close()

	m, err := NewHunyuanRealtime(WithAPIKey("bad"), WithBaseURL("ws"+strings.TrimPrefix(srv.URL, "http")), WithPingInterval(0))
	require.NoError(t, err)

	_, err = m.Connect(context.Background(), &live.SessionConfig{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Authentication failed")

	// Reserved tool name "web_search" must be rejected.
	d := NewHunyuanDialect()
	_, err = d.buildSessionUpdate(&live.SessionConfig{
		Tools: []tool.Tool{&stubTool{name: "web_search"}},
	})
	assert.ErrorIs(t, err, live.ErrUnsupported)

	// WebRTC control plane is unsupported on Taiji WS endpoint.
	_, err = m.CreateClientSecret(context.Background(), &live.SessionConfig{})
	assert.ErrorIs(t, err, live.ErrUnsupported)
}

func TestHunyuanRealtime_PatchInputsAndEventVariants(t *testing.T) {
	d := NewHunyuanDialect()

	// SessionPatch maps to session.update.
	hyInstr := "更新系统提示词"
	patchFrame, err := d.EncodeSessionPatch(live.SessionPatch{
		Instructions: &hyInstr,
		ToolChoice:   ptrString("auto"),
	})
	require.NoError(t, err)
	assert.Contains(t, string(patchFrame), "session.update")

	// CommitTurn emits commit + response.create; Interrupt emits response.cancel (no truncate).
	frames, err := d.EncodeInput(live.Input{CommitTurn: true})
	require.NoError(t, err)
	assert.Len(t, frames, 2)

	frames, err = d.EncodeInput(live.Input{Interrupt: &live.InterruptSignal{ItemID: "a1", PlaybackOffset: time.Second}})
	require.NoError(t, err)
	require.Len(t, frames, 1)
	assert.Contains(t, string(frames[0]), "response.cancel")

	// Message injection, DeleteItemID supported, image message rejected.
	msg := model.NewUserMessage("你好")
	frames, err = d.EncodeInput(live.Input{Message: &msg})
	require.NoError(t, err)
	assert.Contains(t, string(frames[0]), "conversation.item.create")

	frames, err = d.EncodeInput(live.Input{DeleteItemID: "item1"})
	require.NoError(t, err)
	assert.Contains(t, string(frames[0]), "conversation.item.delete")

	imgMsg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeImage, Image: &model.Image{Data: []byte("jpg"), Format: "jpeg"}},
		},
	}
	_, err = d.EncodeInput(live.Input{Message: &imgMsg})
	assert.ErrorIs(t, err, live.ErrUnsupported)

	// Decode hy-realtime specific events: speech_paused, transcription completed, assistant transcript.
	evs, err := d.DecodeServerEvent([]byte(`{"type":"input_audio_buffer.speech_paused","item_id":"u1"}`))
	require.NoError(t, err)
	require.Len(t, evs, 1)
	assert.Equal(t, live.EventVADSpeechPaused, evs[0].Type)

	evs, err = d.DecodeServerEvent([]byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"u1","transcript":"完整句子"}`))
	require.NoError(t, err)
	require.Len(t, evs, 1)
	assert.Equal(t, live.EventTranscriptDelta, evs[0].Type)
	assert.True(t, evs[0].Transcript.Final)
	assert.Equal(t, "完整句子", evs[0].Transcript.Text)
}
