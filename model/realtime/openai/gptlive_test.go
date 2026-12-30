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
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/live"
)

func TestGPTLive_SessionStart_Audio_And_ClientDelegation(t *testing.T) {
	gotInstructions := make(chan string, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		ctx := r.Context()

		// 1. Must receive session.start first.
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var start map[string]any
		_ = json.Unmarshal(data, &start)
		assert.Equal(t, "session.start", start["type"])

		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.started","session_id":"live_sess_1"}`))

		for {
			_, frame, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(frame, &msg)
			switch msg["type"] {
			case "session.input_audio.append":
				outPCM := base64.StdEncoding.EncodeToString([]byte{5, 6, 7, 8})
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.output_audio.delta","session_id":"live_sess_1","delta":"`+outPCM+`"}`))
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.delegation.created","session_id":"live_sess_1","delegation":{"call_id":"dlg_77","status":"initiated","intent":"check account"}}`))
			case "session.instructions.append":
				gotInstructions <- msg["instructions"].(string)
			}
		}
	}))
	defer srv.Close()

	m, err := NewGPTLive("gpt-live-1.2", WithAPIKey("sk-live"), WithBaseURL("ws"+strings.TrimPrefix(srv.URL, "http")), WithPingInterval(0))
	require.NoError(t, err)
	assert.True(t, m.Capabilities().FullDuplex)
	assert.True(t, m.Capabilities().SupportsDelegation)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := m.Connect(ctx, &live.SessionConfig{
		Instructions: "You are a concise concierge.",
		Voice:        "marin",
		Delegation:   &live.DelegationConfig{Mode: live.DelegationModeClient},
	})
	require.NoError(t, err)
	defer sess.Close()

	ev, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventSessionReady, ev.Type)
	assert.Equal(t, "live_sess_1", ev.SessionID)

	// Video frames over WS are rejected with ErrUnsupported (WebRTC video track required).
	err = sess.Send(ctx, live.Input{Video: &live.VideoFrame{Data: []byte("jpg"), MIMEType: "image/jpeg"}})
	assert.ErrorIs(t, err, live.ErrUnsupported)

	// Stream audio and receive output audio + delegation event.
	require.NoError(t, sess.Send(ctx, live.Input{Audio: &live.AudioFrame{Data: []byte{1, 2}, Format: live.PCM24kMono}}))

	ev1, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventAudioDelta, ev1.Type)
	assert.Equal(t, []byte{5, 6, 7, 8}, ev1.Audio.Data)

	ev2, err := sess.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, live.EventDelegationRequested, ev2.Type)
	require.NotNil(t, ev2.Delegation)
	assert.Equal(t, "dlg_77", ev2.Delegation.CallID)

	// Push backend delegation update back via session.instructions.append.
	require.NoError(t, sess.Send(ctx, live.Input{
		DelegationUpdate: &live.DelegationUpdate{CallID: "dlg_77", Instructions: "Account balance is $500.", Final: true},
	}))

	select {
	case instr := <-gotInstructions:
		assert.Equal(t, "Account balance is $500.", instr)
	case <-ctx.Done():
		t.Fatal("timed out waiting for session.instructions.append")
	}
}

func TestGPTLive_WebRTCSDPNegotiation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/live/sessions", r.URL.Path)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "webrtc", body["type"])
		assert.Equal(t, "v=0\r\no=live-offer", body["sdp"])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"live_rtc_1","sdp":"v=0\r\no=live-answer"}`))
	}))
	defer srv.Close()

	m, err := NewGPTLive("gpt-live-1.2", WithAPIKey("sk-live"), WithHTTPBaseURL(srv.URL+"/v1"))
	require.NoError(t, err)

	ans, err := m.NegotiateSDP(context.Background(), &live.SDPRequest{
		OfferSDP: "v=0\r\no=live-offer",
		Session:  &live.SessionConfig{Voice: "marin", Delegation: &live.DelegationConfig{Mode: live.DelegationModeClient}},
	})
	require.NoError(t, err)
	assert.Equal(t, "live_rtc_1", ans.SessionID)
	assert.Equal(t, "v=0\r\no=live-answer", ans.AnswerSDP)
}

func TestGPTLive_PatchEncodeAndDecodeVariants(t *testing.T) {
	d := NewGPTLiveDialect()

	instr := "be brief"
	patchFrame, err := d.EncodeSessionPatch(live.SessionPatch{Instructions: &instr})
	require.NoError(t, err)
	assert.Contains(t, string(patchFrame), "session.instructions.append")

	voice := "cedar"
	patchFrame, err = d.EncodeSessionPatch(live.SessionPatch{Voice: &voice})
	require.NoError(t, err)
	assert.Contains(t, string(patchFrame), "session.update")

	frames, err := d.EncodeInput(live.Input{CommitTurn: true})
	require.NoError(t, err)
	assert.Empty(t, frames)

	frames, err = d.EncodeInput(live.Input{Interrupt: &live.InterruptSignal{}})
	require.NoError(t, err)
	require.Len(t, frames, 1)
	assert.Contains(t, string(frames[0]), "response.cancel")

	frames, err = d.EncodeInput(live.Input{ToolResult: &live.ToolResultInput{CallID: "c1", Name: "fn", Output: "ok"}})
	require.NoError(t, err)
	assert.Contains(t, string(frames[0]), "session.instructions.append")

	cases := []struct {
		raw      string
		wantType live.EventType
	}{
		{`{"type":"session.output_audio_transcript.delta","session_id":"s1","delta":"hi"}`, live.EventTranscriptDelta},
		{`{"type":"session.input_audio_transcription.completed","session_id":"s1","transcript":"hi!"}`, live.EventTranscriptDelta},
		{`{"type":"error","error":{"code":"err","message":"bad"}}`, live.EventError},
	}
	for _, tc := range cases {
		evs, derr := d.DecodeServerEvent([]byte(tc.raw))
		require.NoError(t, derr)
		require.Len(t, evs, 1)
		assert.Equal(t, tc.wantType, evs[0].Type)
	}
}
