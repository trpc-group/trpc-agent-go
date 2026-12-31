//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package realtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type stubAgent struct {
	name  string
	tools []tool.Tool
}

func (a *stubAgent) Run(_ context.Context, _ *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event)
	close(ch)
	return ch, nil
}
func (a *stubAgent) Tools() []tool.Tool              { return a.tools }
func (a *stubAgent) Info() agent.Info                { return agent.Info{Name: a.name} }
func (a *stubAgent) SubAgents() []agent.Agent        { return nil }
func (a *stubAgent) FindSubAgent(string) agent.Agent { return nil }

type stubTool struct {
	name string
}

func (t *stubTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: t.name, Description: "test tool"}
}

func (t *stubTool) Call(_ context.Context, args []byte) (any, error) {
	return map[string]any{"echo": string(args)}, nil
}

type fakeModel struct {
	onConnect func(s *fakeSession)
}

func (m *fakeModel) Info() model.Info { return model.Info{Name: "fake-live"} }
func (m *fakeModel) Capabilities() live.Capabilities {
	return live.Capabilities{
		InputAudioFormats:  []live.AudioFormat{live.PCM24kMono},
		OutputAudioFormats: []live.AudioFormat{live.PCM24kMono},
		VideoInputMode:     live.VideoInputContinuousFrames,
		SupportsTools:      true,
		SupportsTruncate:   true,
	}
}
func (m *fakeModel) Connect(_ context.Context, _ *live.SessionConfig) (live.Session, error) {
	s := &fakeSession{
		events: make(chan *live.Event, 32),
		done:   make(chan struct{}),
	}
	if m.onConnect != nil {
		m.onConnect(s)
	}
	return s, nil
}

type fakeSession struct {
	mu      sync.Mutex
	sent    []live.Input
	patches []live.SessionPatch
	closed  bool
	events  chan *live.Event
	done    chan struct{}
}

func (s *fakeSession) Send(_ context.Context, in live.Input) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return live.ErrSessionClosed
	}
	s.sent = append(s.sent, in)
	return nil
}

func (s *fakeSession) Recv(ctx context.Context) (*live.Event, error) {
	select {
	case ev := <-s.events:
		return ev, nil
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case ev := <-s.events:
		return ev, nil
	case <-s.done:
		return nil, io.EOF
	}
}

func (s *fakeSession) UpdateSession(_ context.Context, patch live.SessionPatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patches = append(s.patches, patch)
	return nil
}

func (s *fakeSession) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
	return nil
}

type stubNegotiator struct {
	secretErr error
	sdpErr    error
}

func (n *stubNegotiator) CreateClientSecret(_ context.Context, cfg *live.SessionConfig) (*live.ClientSecret, error) {
	if n.secretErr != nil {
		return nil, n.secretErr
	}
	return &live.ClientSecret{
		Value:         "ek_secret_" + cfg.UserID,
		ExpiresAt:     time.Unix(1800000000, 0),
		InteractionID: "inter_1",
	}, nil
}

func (n *stubNegotiator) NegotiateSDP(_ context.Context, req *live.SDPRequest) (*live.SDPResponse, error) {
	if n.sdpErr != nil {
		return nil, n.sdpErr
	}
	return &live.SDPResponse{
		AnswerSDP: "v=0\r\nanswer-for-" + req.OfferSDP,
		CallID:    "call_123",
		SessionID: "sess_rtc_1",
	}, nil
}

func TestServer_NewRequiresAtLeastOneMode(t *testing.T) {
	_, err := New()
	require.Error(t, err)
}

func TestServer_ExactPathMatching_And_OriginPolicy(t *testing.T) {
	var activeSess *fakeSession
	r := runner.NewRunner("srv-app", &stubAgent{name: "bot"}, runner.WithLiveModel(&fakeModel{
		onConnect: func(s *fakeSession) {
			activeSess = s
			s.events <- &live.Event{Type: live.EventSessionReady, SessionID: "s1"}
		},
	}))
	defer r.Close()

	srv, err := New(
		WithLiveRunner(r.(runner.LiveRunner)),
		WithOriginPatterns("allowed.example.com"),
	)
	require.NoError(t, err)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Exact path matching: extra path segment must return 404.
	resp, err := http.Get(ts.URL + "/v1/realtime/extra")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime"

	// 1. Disallowed browser Origin must be rejected.
	_, badResp, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example.com"}},
	})
	require.Error(t, err)
	if badResp != nil {
		badResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, badResp.StatusCode)
	}

	// 2. Non-browser client WITHOUT Origin header MUST be accepted (PR #2328 regression).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	require.NoError(t, err)
	_, data, err := conn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"type":"session.created"`)
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "bye"))
	_ = activeSess

	require.Eventually(t, func() bool {
		return srv.ActiveConnections() == 0
	}, 2*time.Second, 10*time.Millisecond)
}

func TestServer_BridgeMode_AudioVideoToolsTruncateAndPersistence(t *testing.T) {
	sessSvc := inmemory.NewSessionService()
	var modelSess *fakeSession
	r := runner.NewRunner(
		"bridge-app",
		&stubAgent{name: "bot", tools: []tool.Tool{&stubTool{name: "lookup"}}},
		runner.WithSessionService(sessSvc),
		runner.WithLiveModel(&fakeModel{
			onConnect: func(s *fakeSession) {
				modelSess = s
				s.events <- &live.Event{Type: live.EventSessionReady, SessionID: "s-bridge"}
			},
		}),
	)
	defer r.Close()

	srv, err := New(
		WithLiveRunner(r.(runner.LiveRunner)),
		WithAuthFunc(func(r *http.Request) (string, error) {
			if r.Header.Get("Authorization") != "Bearer ok" {
				return "", errors.New("bad token")
			}
			return "alice", nil
		}),
	)
	require.NoError(t, err)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/realtime?session_id=s-bridge"

	// Missing auth rejected with 401.
	_, unauthResp, err := websocket.Dial(context.Background(), wsURL, nil)
	require.Error(t, err)
	if unauthResp != nil {
		unauthResp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer ok"}},
	})
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	// Read session.created.
	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"type":"session.created"`)

	// Send audio, video frame, text message, session.update, truncate, and malformed JSON.
	audioB64 := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
	imgB64 := base64.StdEncoding.EncodeToString([]byte("jpeg-bytes"))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"input_audio_buffer.append","audio":"`+audioB64+`"}`)))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"input_video_frame","mime_type":"image/jpeg","data":"`+imgB64+`"}`)))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"check order"}]}}`)))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.update","session":{"instructions":"be brief"}}`)))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"conversation.item.truncate","audio_end_ms":750}`)))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{bad json`)))

	// Wait until bridge processes the user message so user turn precedes assistant persistence.
	require.Eventually(t, func() bool {
		modelSess.mu.Lock()
		defer modelSess.mu.Unlock()
		for _, in := range modelSess.sent {
			if in.Message != nil && in.Message.Content == "check order" {
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)

	// Trigger model audio delta + tool call + turn complete.
	modelSess.events <- &live.Event{
		Type:       live.EventAudioDelta,
		ResponseID: "r1",
		ItemID:     "i1",
		Audio:      &live.AudioFrame{Data: []byte{9, 8}, Format: live.PCM24kMono},
	}
	modelSess.events <- &live.Event{
		Type:       live.EventToolCall,
		ResponseID: "r1",
		ToolCall:   &live.ToolCall{CallID: "c1", Name: "lookup", Arguments: `{"id":1}`},
	}
	modelSess.events <- &live.Event{
		Type:       live.EventTranscriptDelta,
		ResponseID: "r1",
		Transcript: &live.TranscriptDelta{ItemID: "i1", Role: model.RoleAssistant, Text: "Done.", Final: true},
	}
	modelSess.events <- &live.Event{Type: live.EventTurnComplete, ResponseID: "r1", Status: "completed"}

	seen := map[string]bool{}
	for !(seen["response.output_audio.delta"] && seen["response.function_call_arguments.done"] && seen["response.tool_result"] && seen["response.done"] && seen["error"]) {
		_, msg, rerr := conn.Read(ctx)
		require.NoError(t, rerr)
		var env map[string]any
		require.NoError(t, json.Unmarshal(msg, &env))
		typ, _ := env["type"].(string)
		seen[typ] = true
	}

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "bye"))
	require.Eventually(t, func() bool { return srv.ActiveConnections() == 0 }, 2*time.Second, 10*time.Millisecond)

	// Verify session.Service persisted discrete milestones (user text + tool result + assistant text).
	persisted, err := sessSvc.GetSession(context.Background(), session.Key{
		AppName:   "bridge-app",
		UserID:    "alice",
		SessionID: "s-bridge",
	})
	require.NoError(t, err)
	require.NotNil(t, persisted)
	assert.GreaterOrEqual(t, len(persisted.Events), 2)
}

func TestServer_ProxyMode_FragmentedFrames_DownstreamCancelDial_And_MaxSize(t *testing.T) {
	t.Run("preserves RFC 6455 fragmented frames and keeps upstream credentials server-side", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer secret-upstream-key", r.Header.Get("Authorization"))
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "done")
			for {
				typ, data, rerr := conn.Read(r.Context())
				if rerr != nil {
					return
				}
				// Echo back as fragmented frames via Writer.
				wr, werr := conn.Writer(r.Context(), typ)
				if werr != nil {
					return
				}
				mid := len(data) / 2
				_, _ = wr.Write(data[:mid])
				_, _ = wr.Write(data[mid:])
				_ = wr.Close()
			}
		}))
		defer upstream.Close()

		srv, err := New(
			WithProxyTarget(func(_ context.Context, _ *http.Request) (string, http.Header, error) {
				return "ws" + strings.TrimPrefix(upstream.URL, "http"),
					http.Header{"Authorization": []string{"Bearer secret-upstream-key"}}, nil
			}),
			WithMaxMessageBytes(1024),
		)
		require.NoError(t, err)

		proxyTS := httptest.NewServer(srv.Handler())
		defer proxyTS.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(proxyTS.URL, "http")+"/v1/realtime", nil)
		require.NoError(t, err)
		defer conn.Close(websocket.StatusNormalClosure, "done")

		// Send fragmented client message across two writes before closing frame.
		wr, err := conn.Writer(ctx, websocket.MessageText)
		require.NoError(t, err)
		_, err = wr.Write([]byte(`{"part":1,`))
		require.NoError(t, err)
		_, err = wr.Write([]byte(`"part2":"complete"}`))
		require.NoError(t, err)
		require.NoError(t, wr.Close())

		typ, echoed, err := conn.Read(ctx)
		require.NoError(t, err)
		assert.Equal(t, websocket.MessageText, typ)
		assert.Equal(t, `{"part":1,"part2":"complete"}`, string(echoed))

		// Exceeding MaxMessageBytes closes the connection cleanly.
		oversized := bytes.Repeat([]byte("a"), 2048)
		_ = conn.Write(ctx, websocket.MessageText, oversized)
		_, _, err = conn.Read(ctx)
		require.Error(t, err)
	})

	t.Run("downstream disconnect immediately cancels in-flight blocked upstream DialContext", func(t *testing.T) {
		dialStarted := make(chan struct{})
		dialCanceledErr := make(chan error, 1)

		// Upstream handler intentionally stalls forever until request context is canceled.
		stalledUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(dialStarted)
			<-r.Context().Done()
			dialCanceledErr <- r.Context().Err()
		}))
		defer stalledUpstream.Close()

		srv, err := New(
			WithDialTimeout(10*time.Second),
			WithProxyTarget(func(_ context.Context, _ *http.Request) (string, http.Header, error) {
				return "ws" + strings.TrimPrefix(stalledUpstream.URL, "http"), nil, nil
			}),
		)
		require.NoError(t, err)

		proxyTS := httptest.NewServer(srv.Handler())
		defer proxyTS.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(proxyTS.URL, "http")+"/v1/realtime", nil)
		require.NoError(t, err)

		// Wait until proxy has actually started the blocked upstream dial.
		<-dialStarted

		// Close downstream client immediately and assert upstream dial cancels promptly!
		startClose := time.Now()
		require.NoError(t, conn.Close(websocket.StatusNormalClosure, "client abort"))

		select {
		case derr := <-dialCanceledErr:
			assert.ErrorIs(t, derr, context.Canceled)
			assert.Less(t, time.Since(startClose), 2*time.Second)
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight upstream DialContext was not canceled on downstream disconnect")
		}
		require.Eventually(t, func() bool { return srv.ActiveConnections() == 0 }, 2*time.Second, 10*time.Millisecond)
	})
}

func TestServer_ShutdownDrainsActiveWebSocketsAndHTTPServer(t *testing.T) {
	r := runner.NewRunner("shutdown-app", &stubAgent{name: "bot"}, runner.WithLiveModel(&fakeModel{
		onConnect: func(s *fakeSession) {
			s.events <- &live.Event{Type: live.EventSessionReady, SessionID: "s-drain"}
		},
	}))
	defer r.Close()

	srv, err := New(WithLiveRunner(r.(runner.LiveRunner)))
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpSrv := &http.Server{Handler: srv.Handler()}
	srv.RegisterOnShutdown(httpSrv)
	go func() { _ = httpSrv.Serve(ln) }()

	wsURL := "ws://" + ln.Addr().String() + "/v1/realtime"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Open 2 concurrent active WS sessions.
	c1, _, err := websocket.Dial(ctx, wsURL, nil)
	require.NoError(t, err)
	defer c1.Close(websocket.StatusNormalClosure, "")
	_, _, err = c1.Read(ctx)
	require.NoError(t, err)

	c2, _, err := websocket.Dial(ctx, wsURL, nil)
	require.NoError(t, err)
	defer c2.Close(websocket.StatusNormalClosure, "")
	_, _, err = c2.Read(ctx)
	require.NoError(t, err)

	assert.Equal(t, 2, srv.ActiveConnections())

	// Calling httpSrv.Shutdown triggers RegisterOnShutdown to drain hijacked WS connections.
	// Calling srv.Shutdown directly also waits synchronously until all connections drain.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	require.NoError(t, httpSrv.Shutdown(shutCtx))
	require.Eventually(t, func() bool {
		return srv.ActiveConnections() == 0
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, srv.Shutdown(shutCtx))
	assert.Equal(t, 0, srv.ActiveConnections())

	// Subsequent requests after Shutdown must fail fast with 503.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	srv.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestServer_WebRTCControlPlane(t *testing.T) {
	neg := &stubNegotiator{}
	srv, err := New(
		WithWebRTCNegotiator(neg),
		WithAuthFunc(func(r *http.Request) (string, error) {
			if r.Header.Get("X-Token") != "valid" {
				return "", errors.New("denied")
			}
			return "u42", nil
		}),
	)
	require.NoError(t, err)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. POST /v1/realtime/client_secrets -> returns ephemeral secret scoped to userID.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/realtime/client_secrets", strings.NewReader(`{"voice":"marin"}`))
	req.Header.Set("X-Token", "valid")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var sec live.ClientSecret
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&sec))
	assert.Equal(t, "ek_secret_u42", sec.Value)
	assert.Equal(t, "inter_1", sec.InteractionID)

	// 2. POST /v1/realtime/sdp with JSON request/response.
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/realtime/sdp", strings.NewReader(`{"offer_sdp":"offer1","session":{"voice":"marin"}}`))
	req2.Header.Set("X-Token", "valid")
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	defer resp2.Body.Close()
	assert.Equal(t, http.StatusOK, resp2.StatusCode)
	var ans live.SDPResponse
	require.NoError(t, json.NewDecoder(resp2.Body).Decode(&ans))
	assert.Equal(t, "v=0\r\nanswer-for-offer1", ans.AnswerSDP)
	assert.Equal(t, "call_123", ans.CallID)

	// 3. POST /v1/realtime/sdp with raw application/sdp request + Accept: application/sdp.
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/realtime/sdp", strings.NewReader("raw-offer"))
	req3.Header.Set("X-Token", "valid")
	req3.Header.Set("Content-Type", "application/sdp")
	req3.Header.Set("Accept", "application/sdp")
	resp3, err := http.DefaultClient.Do(req3)
	require.NoError(t, err)
	defer resp3.Body.Close()
	assert.Equal(t, http.StatusOK, resp3.StatusCode)
	assert.Equal(t, "application/sdp", resp3.Header.Get("Content-Type"))
	assert.Equal(t, "call_123", resp3.Header.Get("X-Realtime-Call-ID"))
	rawAns, _ := io.ReadAll(resp3.Body)
	assert.Equal(t, "v=0\r\nanswer-for-raw-offer", string(rawAns))

	// 4. Unsupported negotiator error maps to 501 Not Implemented.
	neg.secretErr = live.ErrUnsupported
	req4, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/realtime/client_secrets", nil)
	req4.Header.Set("X-Token", "valid")
	resp4, err := http.DefaultClient.Do(req4)
	require.NoError(t, err)
	resp4.Body.Close()
	assert.Equal(t, http.StatusNotImplemented, resp4.StatusCode)

	// 5. Wrong HTTP method returns 405.
	resp5, err := http.Get(ts.URL + "/v1/realtime/client_secrets")
	require.NoError(t, err)
	resp5.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp5.StatusCode)
}
