//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type fakeLiveModel struct {
	caps      live.Capabilities
	mu        sync.Mutex
	connects  int
	cfgs      []*live.SessionConfig
	sessions  []*fakeLiveSession
	onConnect func(attempt int, cfg *live.SessionConfig, s *fakeLiveSession)
}

func (m *fakeLiveModel) Connect(_ context.Context, cfg *live.SessionConfig) (live.Session, error) {
	m.mu.Lock()
	m.connects++
	attempt := m.connects
	cp := *cfg
	m.cfgs = append(m.cfgs, &cp)
	s := newFakeLiveSession()
	m.sessions = append(m.sessions, s)
	cb := m.onConnect
	m.mu.Unlock()
	if cb != nil {
		cb(attempt, &cp, s)
	}
	return s, nil
}

func (m *fakeLiveModel) Info() model.Info                { return model.Info{Name: "fake-live"} }
func (m *fakeLiveModel) Capabilities() live.Capabilities { return m.caps }

type fakeLiveSession struct {
	mu      sync.Mutex
	sent    []live.Input
	patches []live.SessionPatch
	closed  bool
	events  chan *live.Event
	errCh   chan error
	done    chan struct{}
}

func newFakeLiveSession() *fakeLiveSession {
	return &fakeLiveSession{
		events: make(chan *live.Event, 64),
		errCh:  make(chan error, 4),
		done:   make(chan struct{}),
	}
}

func (s *fakeLiveSession) Send(_ context.Context, in live.Input) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return live.ErrSessionClosed
	}
	s.sent = append(s.sent, in)
	return nil
}

func (s *fakeLiveSession) Recv(ctx context.Context) (*live.Event, error) {
	// Drain buffered events before reporting EOF on close.
	select {
	case ev := <-s.events:
		return ev, nil
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-s.errCh:
		return nil, err
	case ev := <-s.events:
		return ev, nil
	case <-s.done:
		select {
		case ev := <-s.events:
			return ev, nil
		default:
		}
		return nil, io.EOF
	}
}

func (s *fakeLiveSession) UpdateSession(_ context.Context, patch live.SessionPatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return live.ErrSessionClosed
	}
	s.patches = append(s.patches, patch)
	return nil
}

func (s *fakeLiveSession) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
	return nil
}

func (s *fakeLiveSession) sentInputs() []live.Input {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]live.Input, len(s.sent))
	copy(out, s.sent)
	return out
}

type liveTestAgent struct {
	name  string
	tools []tool.Tool
}

func (a *liveTestAgent) Run(_ context.Context, _ *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event)
	close(ch)
	return ch, nil
}
func (a *liveTestAgent) Tools() []tool.Tool              { return a.tools }
func (a *liveTestAgent) Info() agent.Info                { return agent.Info{Name: a.name} }
func (a *liveTestAgent) SubAgents() []agent.Agent        { return nil }
func (a *liveTestAgent) FindSubAgent(string) agent.Agent { return nil }

type liveTestCallableTool struct {
	name string
	fn   func(ctx context.Context, args []byte) (any, error)
}

func (t *liveTestCallableTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: t.name, Description: "test tool"}
}

func (t *liveTestCallableTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	return t.fn(ctx, jsonArgs)
}

type fakeDelegationTarget struct {
	mu       sync.Mutex
	runs     []string
	steered  []string
	canceled []string
	reply    string
	delay    time.Duration
}

func (f *fakeDelegationTarget) RunDelegated(
	ctx context.Context,
	_, _, requestID, _ string,
	msg model.Message,
) (<-chan *event.Event, error) {
	f.mu.Lock()
	f.runs = append(f.runs, requestID+":"+msg.Content)
	reply := f.reply
	delay := f.delay
	f.mu.Unlock()

	ch := make(chan *event.Event, 4)
	go func() {
		defer close(ch)
		if delay > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
		ch <- event.NewResponseEvent("inv-1", "backend", &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage(reply)}},
			Done:    true,
		})
	}()
	return ch, nil
}

func (f *fakeDelegationTarget) SteerDelegated(requestID string, msg model.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steered = append(f.steered, requestID+":"+msg.Content)
	return nil
}

func (f *fakeDelegationTarget) CancelDelegated(requestID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, requestID)
	return true
}

func TestLiveRunner_S2S_AsyncTools_And_TranscriptPersistence(t *testing.T) {
	sessSvc := inmemory.NewSessionService()
	var modelSess *fakeLiveSession
	lm := &fakeLiveModel{
		caps: live.Capabilities{SupportsTools: true},
		onConnect: func(_ int, _ *live.SessionConfig, s *fakeLiveSession) {
			modelSess = s
		},
	}

	toolCalled := make(chan string, 1)
	weatherTool := &liveTestCallableTool{
		name: "get_weather",
		fn: func(_ context.Context, args []byte) (any, error) {
			var p struct {
				City string `json:"city"`
			}
			_ = json.Unmarshal(args, &p)
			toolCalled <- p.City
			return map[string]string{"city": p.City, "temp": "26C"}, nil
		},
	}

	r := NewRunner("live-app", &liveTestAgent{name: "voice-bot", tools: []tool.Tool{weatherTool}},
		WithSessionService(sessSvc),
		WithLiveModel(lm),
	)
	defer r.Close()

	lr, ok := r.(LiveRunner)
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ls, events, err := lr.RunLive(ctx, "u1", "s1", live.RunConfig{
		VideoMaxFPS: 1.0,
	})
	require.NoError(t, err)
	require.NotNil(t, modelSess)

	// Send audio + two video frames rapidly (second should be rate-limited).
	require.NoError(t, ls.SendAudio(ctx, live.AudioFrame{Data: make([]byte, 640), Format: live.PCM16kMono}))
	require.NoError(t, ls.SendVideoFrame(ctx, live.VideoFrame{Data: []byte("jpg1"), MIMEType: "image/jpeg"}))
	require.NoError(t, ls.SendVideoFrame(ctx, live.VideoFrame{Data: []byte("jpg2"), MIMEType: "image/jpeg"}))

	// Simulate user replacement transcript (hy-realtime style), tool call, audio delta, assistant transcript, turn complete.
	modelSess.events <- &live.Event{
		Type:       live.EventTranscriptDelta,
		Transcript: &live.TranscriptDelta{ItemID: "u-item", Role: model.RoleUser, Text: "深圳", Replace: true},
	}
	modelSess.events <- &live.Event{
		Type:       live.EventTranscriptDelta,
		Transcript: &live.TranscriptDelta{ItemID: "u-item", Role: model.RoleUser, Text: "深圳天气", Replace: true, Final: true},
	}
	modelSess.events <- &live.Event{
		Type:     live.EventToolCall,
		ToolCall: &live.ToolCall{CallID: "call-1", Name: "get_weather", Arguments: `{"city":"Shenzhen"}`},
	}
	modelSess.events <- &live.Event{
		Type:   live.EventAudioDelta,
		ItemID: "a-item",
		Audio:  &live.AudioFrame{Data: make([]byte, 4800), Format: live.PCM24kMono},
	}
	modelSess.events <- &live.Event{
		Type:       live.EventTranscriptDelta,
		Transcript: &live.TranscriptDelta{ItemID: "a-item", Role: model.RoleAssistant, Text: "深圳今天26度。", Final: true},
	}
	modelSess.events <- &live.Event{Type: live.EventTurnComplete}

	// Wait for tool execution.
	select {
	case city := <-toolCalled:
		assert.Equal(t, "Shenzhen", city)
	case <-ctx.Done():
		t.Fatal("timed out waiting for tool call")
	}

	// Wait for tool result event on output channel.
	var sawToolResult bool
	deadline := time.After(2 * time.Second)
	for !sawToolResult {
		select {
		case ev := <-events:
			if ev != nil && ev.Type == live.EventToolResult {
				sawToolResult = true
				require.NotNil(t, ev.ToolResult)
				assert.Equal(t, "call-1", ev.ToolResult.CallID)
				assert.Contains(t, ev.ToolResult.Output, "26C")
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventToolResult")
		}
	}

	require.NoError(t, ls.Close())

	// Verify only 1 video frame was forwarded (rate limited to 1 FPS) and tool result was sent back.
	inputs := modelSess.sentInputs()
	var videoCount, toolResCount int
	for _, in := range inputs {
		if in.Video != nil {
			videoCount++
		}
		if in.ToolResult != nil && in.ToolResult.CallID == "call-1" {
			toolResCount++
		}
	}
	assert.Equal(t, 1, videoCount)
	assert.Equal(t, 1, toolResCount)

	// Verify session persisted transcripts & tool result (and NO raw PCM audio).
	persisted, err := sessSvc.GetSession(context.Background(), session.Key{
		AppName: "live-app", UserID: "u1", SessionID: "s1",
	})
	require.NoError(t, err)
	require.NotNil(t, persisted)
	var contents []string
	for _, e := range persisted.GetEvents() {
		if e.Response != nil && len(e.Choices) > 0 {
			contents = append(contents, string(e.Choices[0].Message.Role)+":"+e.Choices[0].Message.Content)
			assert.Empty(t, e.Choices[0].Message.ContentParts)
		}
	}
	assert.Contains(t, contents, "user:深圳天气")
	assert.Contains(t, contents, "assistant:深圳今天26度。")
}

func TestLiveRunner_BargeIn_TruncatesPersistedAssistantTranscript(t *testing.T) {
	sessSvc := inmemory.NewSessionService()
	var modelSess *fakeLiveSession
	lm := &fakeLiveModel{
		onConnect: func(_ int, _ *live.SessionConfig, s *fakeLiveSession) {
			modelSess = s
		},
	}

	r := NewRunner("barge-app", &liveTestAgent{name: "bot"}, WithSessionService(sessSvc), WithLiveModel(lm))
	defer r.Close()

	lr := r.(LiveRunner)
	ctx := context.Background()
	ls, events, err := lr.RunLive(ctx, "u1", "s-barge", live.RunConfig{})
	require.NoError(t, err)

	// Establish a user turn first (session.ApplyEventFiltering retains turns anchored by a user message).
	require.NoError(t, ls.SendMessage(ctx, model.NewUserMessage("讲个故事")))

	// Model emits 1 second of 24kHz PCM audio (48,000 bytes) + 4 runes of Chinese text.
	modelSess.events <- &live.Event{
		Type:   live.EventAudioDelta,
		ItemID: "a1",
		Audio:  &live.AudioFrame{Data: make([]byte, 48000), Format: live.PCM24kMono},
	}
	modelSess.events <- &live.Event{
		Type:       live.EventTranscriptDelta,
		Transcript: &live.TranscriptDelta{ItemID: "a1", Role: model.RoleAssistant, Text: "你好世界"},
	}
	// Drain those two events so counters are updated.
	<-events
	<-events

	// User interrupts at 500ms playback offset (50% of 1s audio => should keep "你好").
	require.NoError(t, ls.Interrupt(ctx, 500*time.Millisecond))
	modelSess.events <- &live.Event{Type: live.EventInterrupted}
	<-events

	require.NoError(t, ls.Close())

	persisted, err := sessSvc.GetSession(ctx, session.Key{AppName: "barge-app", UserID: "u1", SessionID: "s-barge"})
	require.NoError(t, err)
	require.Len(t, persisted.GetEvents(), 2)
	assert.Equal(t, "讲个故事", persisted.GetEvents()[0].Choices[0].Message.Content)
	assert.Equal(t, "你好", persisted.GetEvents()[1].Choices[0].Message.Content)
}

func TestLiveRunner_ReconnectOnGoAway_And_ResumptionHandle(t *testing.T) {
	lm := &fakeLiveModel{
		caps: live.Capabilities{SupportsResumption: true},
		onConnect: func(attempt int, cfg *live.SessionConfig, s *fakeLiveSession) {
			if attempt == 1 {
				s.events <- &live.Event{
					Type:       live.EventResumptionUpdate,
					Resumption: &live.ResumptionUpdate{Handle: "resume-tok-42", Resumable: true},
				}
				s.events <- &live.Event{
					Type:   live.EventGoAway,
					GoAway: &live.GoAway{TimeLeft: 10 * time.Second},
				}
			} else if attempt == 2 {
				s.events <- &live.Event{Type: live.EventSessionReady}
				s.Close()
			}
		},
	}

	r := NewRunner("reconn-app", &liveTestAgent{name: "bot"}, WithLiveModel(lm))
	defer r.Close()

	ls, events, err := r.(LiveRunner).RunLive(context.Background(), "u1", "s1", live.RunConfig{
		Reconnect: live.ReconnectPolicy{Enabled: true, MaxAttempts: 2, InitialDelay: 5 * time.Millisecond},
	})
	require.NoError(t, err)

	var gotReadyAfterReconnect bool
	for ev := range events {
		if ev.Type == live.EventSessionReady {
			gotReadyAfterReconnect = true
		}
	}
	require.NoError(t, ls.Close())
	assert.True(t, gotReadyAfterReconnect)
	lm.mu.Lock()
	require.Equal(t, 2, lm.connects)
	assert.Equal(t, "resume-tok-42", lm.cfgs[1].ResumptionHandle)
	lm.mu.Unlock()
}

func TestLiveRunner_DualLayerDelegation_NativeAndToolEmulated(t *testing.T) {
	t.Run("native gpt-live client delegation", func(t *testing.T) {
		var modelSess *fakeLiveSession
		lm := &fakeLiveModel{
			caps: live.Capabilities{SupportsDelegation: true},
			onConnect: func(_ int, _ *live.SessionConfig, s *fakeLiveSession) {
				modelSess = s
			},
		}
		target := &fakeDelegationTarget{reply: "All unit tests pass."}
		r := NewRunner("dlg-app", &liveTestAgent{name: "bot"}, WithLiveModel(lm))
		defer r.Close()

		ls, _, err := r.(LiveRunner).RunLive(context.Background(), "u1", "s1", live.RunConfig{
			Session: live.SessionConfig{
				Delegation: &live.DelegationConfig{
					Mode:   live.DelegationModeClient,
					Target: target,
				},
			},
		})
		require.NoError(t, err)

		modelSess.events <- &live.Event{
			Type:       live.EventDelegationRequested,
			Delegation: &live.DelegationRequest{CallID: "dlg-1", Intent: "run unit tests"},
		}

		require.Eventually(t, func() bool {
			for _, in := range modelSess.sentInputs() {
				if in.DelegationUpdate != nil && in.DelegationUpdate.Final {
					return assert.Contains(t, in.DelegationUpdate.Instructions, "All unit tests pass.")
				}
			}
			return false
		}, 2*time.Second, 10*time.Millisecond)
		require.NoError(t, ls.Close())
	})

	t.Run("tool-emulated Voice Concierge delegation + steer + cancel", func(t *testing.T) {
		var modelSess *fakeLiveSession
		lm := &fakeLiveModel{
			caps: live.Capabilities{SupportsTools: true, SupportsDelegation: false},
			onConnect: func(_ int, _ *live.SessionConfig, s *fakeLiveSession) {
				modelSess = s
			},
		}
		target := &fakeDelegationTarget{reply: "Refactor complete.", delay: 40 * time.Millisecond}
		r := NewRunner("vc-app", &liveTestAgent{name: "bot"}, WithLiveModel(lm))
		defer r.Close()

		ls, events, err := r.(LiveRunner).RunLive(context.Background(), "u1", "s2", live.RunConfig{
			Session: live.SessionConfig{
				Delegation: &live.DelegationConfig{Target: target},
			},
		})
		require.NoError(t, err)

		// Verify 3 delegation tools were auto-registered.
		lm.mu.Lock()
		require.Len(t, lm.cfgs[0].Tools, 3)
		lm.mu.Unlock()

		modelSess.events <- &live.Event{
			Type:     live.EventToolCall,
			ToolCall: &live.ToolCall{CallID: "c-dlg", Name: "delegate_task", Arguments: `{"instruction":"refactor auth"}`},
		}

		// Wait for delegate_task tool result to obtain task_id.
		var taskID string
		deadline := time.After(2 * time.Second)
		for taskID == "" {
			select {
			case ev := <-events:
				if ev.Type == live.EventToolResult && ev.ToolResult.CallID == "c-dlg" {
					var m map[string]string
					require.NoError(t, json.Unmarshal([]byte(ev.ToolResult.Output), &m))
					taskID = m["task_id"]
				}
			case <-deadline:
				t.Fatal("timed out waiting for delegate_task result")
			}
		}

		// Steer active task mid-flight.
		modelSess.events <- &live.Event{
			Type:     live.EventToolCall,
			ToolCall: &live.ToolCall{CallID: "c-steer", Name: "steer_task", Arguments: `{"task_id":"` + taskID + `","instruction":"keep timeout 10s"}`},
		}

		require.Eventually(t, func() bool {
			for _, in := range modelSess.sentInputs() {
				if in.DelegationUpdate != nil && in.DelegationUpdate.Final {
					return true
				}
			}
			return false
		}, 2*time.Second, 10*time.Millisecond)

		target.mu.Lock()
		assert.Len(t, target.steered, 1)
		target.mu.Unlock()

		require.NoError(t, ls.Close())
	})
}

func TestLiveRunner_IdleTimeout_And_CloseCascades(t *testing.T) {
	lm := &fakeLiveModel{}
	r := NewRunner("idle-app", &liveTestAgent{name: "bot"}, WithLiveModel(lm))

	ls, events, err := r.(LiveRunner).RunLive(context.Background(), "u1", "s1", live.RunConfig{
		IdleTimeout: 60 * time.Millisecond,
	})
	require.NoError(t, err)

	// Wait for idle timeout to close channel cleanly.
	var closed bool
	for ev := range events {
		if ev.Type == live.EventClosed {
			closed = true
		}
	}
	assert.True(t, closed)
	require.NoError(t, ls.Close())
	require.NoError(t, r.Close())
}

func TestLiveRunner_NilModelError(t *testing.T) {
	r := NewRunner("no-model-app", &liveTestAgent{name: "bot"})
	defer r.Close()
	_, _, err := r.(LiveRunner).RunLive(context.Background(), "u1", "s1", live.RunConfig{})
	assert.True(t, errors.Is(err, live.ErrNilModel))
}

func TestLiveRunner_DelegationTarget_UpdateSession_CancelTool_And_RunnerClose(t *testing.T) {
	// 1. RunnerDelegationTarget wraps a backend Runner cleanly.
	backendAgent := &liveTestAgent{name: "coder"}
	backendRunner := NewRunner("backend-app", backendAgent)
	defer backendRunner.Close()
	dt := NewDelegationTarget(backendRunner)
	require.NotNil(t, dt)

	// 2. Active session UpdateSession, SessionID/RequestID, cancel_task tool, and r.Close() cascade.
	var modelSess *fakeLiveSession
	lm := &fakeLiveModel{
		caps: live.Capabilities{SupportsTools: true},
		onConnect: func(_ int, _ *live.SessionConfig, s *fakeLiveSession) {
			modelSess = s
		},
	}
	target := &fakeDelegationTarget{reply: "slow", delay: 300 * time.Millisecond}
	r := NewRunner("close-app", &liveTestAgent{name: "bot"}, WithLiveModel(lm))

	ls, events, err := r.(LiveRunner).RunLive(context.Background(), "u1", "s-live-1", live.RunConfig{
		Session: live.SessionConfig{
			Delegation: &live.DelegationConfig{Target: target},
		},
	}, agent.WithRequestID("req-42"))
	require.NoError(t, err)
	assert.Equal(t, "s-live-1", ls.SessionID())
	assert.Equal(t, "req-42", ls.RequestID())
	shorter := "shorter"
	require.NoError(t, ls.UpdateSession(context.Background(), live.SessionPatch{Instructions: &shorter}))

	// Delegate and then cancel via cancel_task tool.
	modelSess.events <- &live.Event{
		Type:     live.EventToolCall,
		ToolCall: &live.ToolCall{CallID: "c-d1", Name: "delegate_task", Arguments: `{"instruction":"slow job"}`},
	}
	var taskID string
	deadline := time.After(2 * time.Second)
	for taskID == "" {
		select {
		case ev := <-events:
			if ev.Type == live.EventToolResult && ev.ToolResult.CallID == "c-d1" {
				var out map[string]string
				require.NoError(t, json.Unmarshal([]byte(ev.ToolResult.Output), &out))
				taskID = out["task_id"]
			}
		case <-deadline:
			t.Fatal("timed out waiting for delegate_task")
		}
	}
	modelSess.events <- &live.Event{
		Type:     live.EventToolCall,
		ToolCall: &live.ToolCall{CallID: "c-c1", Name: "cancel_task", Arguments: `{"task_id":"` + taskID + `"}`},
	}
	require.Eventually(t, func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		return len(target.canceled) > 0
	}, 2*time.Second, 10*time.Millisecond)

	// Closing runner must cascade close active live sessions cleanly.
	require.NoError(t, r.Close())
	for range events {
		// drain until closed
	}
}
