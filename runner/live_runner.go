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
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	defaultLiveEventBufferSize   = 256
	defaultLiveMaxHistoryMsgs    = 20
	defaultLiveReconnectAttempts = 3
	defaultLiveReconnectInitial  = 250 * time.Millisecond
	defaultLiveReconnectMax      = 5 * time.Second
	livePersistenceTimeout       = 2 * time.Second
)

// LiveRunner extends Runner with full-duplex bidirectional real-time execution.
type LiveRunner interface {
	Runner
	// RunLive opens a persistent bidirectional live session bound to userID and sessionID.
	// High-frequency audio/video deltas flow over the returned *live.Event channel, while
	// discrete finalized transcripts, tool executions, and delegation outcomes are persisted
	// to the runner's session.Service as standard framework events.
	RunLive(
		ctx context.Context,
		userID string,
		sessionID string,
		cfg live.RunConfig,
		runOpts ...agent.RunOption,
	) (LiveSession, <-chan *live.Event, error)
}

// LiveSession controls an active bidirectional session managed by LiveRunner.
type LiveSession interface {
	// SessionID returns the conversation session identifier.
	SessionID() string
	// RequestID returns the unique identifier for this live run.
	RequestID() string
	// SendAudio transmits one chunk of real-time audio to the model.
	SendAudio(ctx context.Context, frame live.AudioFrame) error
	// SendVideoFrame filters, rate-limits, and transmits a video frame to the model.
	SendVideoFrame(ctx context.Context, frame live.VideoFrame) error
	// SendMessage sends a discrete user message (text or image) into the live session.
	SendMessage(ctx context.Context, msg model.Message) error
	// Interrupt signals a user barge-in with the client's actual playback offset.
	Interrupt(ctx context.Context, offset time.Duration) error
	// UpdateSession mutates mutable parameters of the active live session.
	UpdateSession(ctx context.Context, patch live.SessionPatch) error
	// Close terminates the live session and waits for background cleanup.
	Close() error
}

// runnerDelegationAdapter adapts a framework Runner to live.DelegationTarget.
type runnerDelegationAdapter struct {
	runner Runner
}

// NewDelegationTarget wraps any framework Runner as a live.DelegationTarget
// for Mode 3 dual-layer Voice Concierge / client delegation workflows.
func NewDelegationTarget(r Runner) live.DelegationTarget {
	if r == nil {
		return nil
	}
	return &runnerDelegationAdapter{runner: r}
}

func (a *runnerDelegationAdapter) RunDelegated(
	ctx context.Context,
	userID string,
	sessionID string,
	requestID string,
	agentName string,
	message model.Message,
) (<-chan *event.Event, error) {
	opts := []agent.RunOption{agent.WithRequestID(requestID)}
	if agentName != "" {
		opts = append(opts, agent.WithAgentByName(agentName))
	}
	return a.runner.Run(ctx, userID, sessionID, message, opts...)
}

func (a *runnerDelegationAdapter) SteerDelegated(requestID string, message model.Message) error {
	return EnqueueUserMessage(a.runner, requestID, message)
}

func (a *runnerDelegationAdapter) CancelDelegated(requestID string) bool {
	managed, ok := a.runner.(ManagedRunner)
	if !ok {
		return false
	}
	return managed.Cancel(requestID)
}

// RunLive implements LiveRunner.
func (r *runner) RunLive(
	ctx context.Context,
	userID string,
	sessionID string,
	cfg live.RunConfig,
	runOpts ...agent.RunOption,
) (LiveSession, <-chan *live.Event, error) {
	liveModel := cfg.Model
	if liveModel == nil {
		liveModel = r.liveModel
	}
	if liveModel == nil {
		return nil, nil, live.ErrNilModel
	}

	ro := agent.RunOptions{RequestID: uuid.NewString()}
	for _, opt := range runOpts {
		if opt != nil {
			opt(&ro)
		}
	}
	if ro.RequestID == "" {
		ro.RequestID = uuid.NewString()
	}

	effectiveAppName := r.appName
	if ro.AppName != "" {
		effectiveAppName = ro.AppName
	}
	sessKey := session.Key{
		AppName:   effectiveAppName,
		UserID:    userID,
		SessionID: sessionID,
	}
	sess, err := r.getOrCreateSession(ctx, ro, sessKey)
	if err != nil {
		return nil, nil, fmt.Errorf("runner: get or create live session: %w", err)
	}

	sessionCfg := cfg.Session
	if sessionCfg.SessionID == "" {
		sessionCfg.SessionID = sessionID
	}
	if sessionCfg.UserID == "" {
		sessionCfg.UserID = userID
	}
	if len(sessionCfg.History) == 0 && cfg.MaxHistoryMessages >= 0 {
		limit := cfg.MaxHistoryMessages
		if limit == 0 {
			limit = defaultLiveMaxHistoryMsgs
		}
		sessionCfg.History = extractLiveHistory(sess, limit)
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	if cfg.MaxSessionDuration > 0 {
		sessionCtx, cancel = context.WithTimeout(ctx, cfg.MaxSessionDuration)
	}

	handle := newLiveSessionHandle(
		r,
		liveModel,
		sess,
		ro.RequestID,
		userID,
		sessionID,
		cfg,
		sessionCfg,
		sessionCtx,
		cancel,
	)

	if err := handle.connect(sessionCtx); err != nil {
		cancel()
		return nil, nil, err
	}

	r.registerLiveSession(handle)
	handle.start()
	return handle, handle.outCh, nil
}

func (r *runner) registerLiveSession(h *liveSessionHandle) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	if r.liveSessions == nil {
		r.liveSessions = make(map[string]*liveSessionHandle)
	}
	r.liveSessions[h.requestID] = h
}

func (r *runner) unregisterLiveSession(requestID string) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	delete(r.liveSessions, requestID)
}

func (r *runner) closeAllLiveSessions() {
	r.liveMu.Lock()
	if len(r.liveSessions) == 0 {
		r.liveMu.Unlock()
		return
	}
	handles := make([]*liveSessionHandle, 0, len(r.liveSessions))
	for id, h := range r.liveSessions {
		if h != nil {
			handles = append(handles, h)
		}
		delete(r.liveSessions, id)
	}
	r.liveMu.Unlock()

	for _, h := range handles {
		_ = h.Close()
	}
}

type liveSessionHandle struct {
	parent       *runner
	model        live.Model
	caps         live.Capabilities
	sess         *session.Session
	requestID    string
	invocationID string
	userID       string
	sessionID    string
	runCfg       live.RunConfig
	sessionCfg   live.SessionConfig

	ctx    context.Context
	cancel context.CancelFunc
	outCh  chan *live.Event

	sampler      *live.FrameSampler
	userTrans    *live.TranscriptBuffer
	asstTrans    *live.TranscriptBuffer
	toolsByName  map[string]tool.Tool
	delegation   *delegationController
	persistTrans bool

	mu               sync.Mutex
	modelSess        live.Session
	closed           bool
	resumptionHandle string
	activeItemID     string
	emittedAudioDur  time.Duration
	lastPlayedOffset time.Duration
	hasPlayedOffset  bool
	lastActivity     time.Time
	cancelledCalls   map[string]struct{}
	historySnapshot  []model.Message

	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newLiveSessionHandle(
	parent *runner,
	liveModel live.Model,
	sess *session.Session,
	requestID string,
	userID string,
	sessionID string,
	runCfg live.RunConfig,
	sessionCfg live.SessionConfig,
	ctx context.Context,
	cancel context.CancelFunc,
) *liveSessionHandle {
	bufSize := runCfg.EventBufferSize
	if bufSize <= 0 {
		bufSize = defaultLiveEventBufferSize
	}
	caps := liveModel.Capabilities()
	h := &liveSessionHandle{
		parent:          parent,
		model:           liveModel,
		caps:            caps,
		sess:            sess,
		requestID:       requestID,
		invocationID:    "live-" + uuid.NewString(),
		userID:          userID,
		sessionID:       sessionID,
		runCfg:          runCfg,
		sessionCfg:      sessionCfg,
		ctx:             ctx,
		cancel:          cancel,
		outCh:           make(chan *live.Event, bufSize),
		sampler:         live.NewFrameSampler(runCfg.VideoMaxFPS, runCfg.VideoFilter),
		userTrans:       live.NewTranscriptBuffer(),
		asstTrans:       live.NewTranscriptBuffer(),
		toolsByName:     make(map[string]tool.Tool),
		persistTrans:    runCfg.ShouldPersistTranscripts(),
		lastActivity:    time.Now(),
		cancelledCalls:  make(map[string]struct{}),
		historySnapshot: append([]model.Message(nil), sessionCfg.History...),
	}
	h.setupToolsAndDelegation()
	return h
}

func (h *liveSessionHandle) setupToolsAndDelegation() {
	var merged []tool.Tool
	seen := make(map[string]struct{})
	addTool := func(t tool.Tool) {
		if t == nil || t.Declaration() == nil || t.Declaration().Name == "" {
			return
		}
		name := t.Declaration().Name
		if _, exists := seen[name]; exists {
			return
		}
		seen[name] = struct{}{}
		h.toolsByName[name] = t
		merged = append(merged, t)
	}

	for _, t := range h.sessionCfg.Tools {
		addTool(t)
	}
	if len(merged) == 0 && h.parent != nil {
		if defaultAg := h.parent.agents[h.parent.defaultAgentName]; defaultAg != nil {
			for _, t := range defaultAg.Tools() {
				addTool(t)
			}
		}
	}

	if d := h.sessionCfg.Delegation; d != nil && d.Target != nil {
		h.delegation = newDelegationController(h, d)
		// For models without native client delegation (e.g., Gemini Live, hy-realtime,
		// OpenAI Realtime), expose async delegation tools for Voice Concierge mode.
		if !h.caps.SupportsDelegation || d.Mode != live.DelegationModeClient {
			for _, dt := range h.delegation.buildTools() {
				addTool(dt)
			}
		}
	}
	h.sessionCfg.Tools = merged
}

func (h *liveSessionHandle) connect(ctx context.Context) error {
	cfg := h.sessionCfg
	h.mu.Lock()
	if h.resumptionHandle != "" {
		cfg.ResumptionHandle = h.resumptionHandle
	}
	if len(h.historySnapshot) > 0 && cfg.ResumptionHandle == "" {
		cfg.History = append([]model.Message(nil), h.historySnapshot...)
	}
	h.mu.Unlock()

	modelSess, err := h.model.Connect(ctx, &cfg)
	if err != nil {
		return err
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = modelSess.Close()
		return live.ErrSessionClosed
	}
	old := h.modelSess
	h.modelSess = modelSess
	h.lastActivity = time.Now()
	h.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (h *liveSessionHandle) start() {
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.recvLoop()
	}()
	if h.runCfg.IdleTimeout > 0 {
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.idleLoop()
		}()
	}
}

func (h *liveSessionHandle) SessionID() string { return h.sessionID }
func (h *liveSessionHandle) RequestID() string { return h.requestID }

func (h *liveSessionHandle) SendAudio(ctx context.Context, frame live.AudioFrame) error {
	h.touchActivity()
	return h.sendToModel(ctx, live.Input{Audio: &frame})
}

func (h *liveSessionHandle) SendVideoFrame(ctx context.Context, frame live.VideoFrame) error {
	accepted, ok := h.sampler.Accept(frame)
	if !ok {
		return nil
	}
	h.touchActivity()
	return h.sendToModel(ctx, live.Input{Video: &accepted})
}

func (h *liveSessionHandle) SendMessage(ctx context.Context, msg model.Message) error {
	h.touchActivity()
	if msg.Role == "" {
		msg.Role = model.RoleUser
	}
	if err := h.sendToModel(ctx, live.Input{Message: &msg}); err != nil {
		return err
	}
	if msg.Role == model.RoleUser && strings.TrimSpace(msg.Content) != "" {
		h.recordHistory(msg)
		h.persistMessage(model.RoleUser, msg.Content)
	}
	return nil
}

func (h *liveSessionHandle) Interrupt(ctx context.Context, offset time.Duration) error {
	h.touchActivity()
	h.mu.Lock()
	itemID := h.activeItemID
	h.lastPlayedOffset = offset
	h.hasPlayedOffset = true
	h.mu.Unlock()

	return h.sendToModel(ctx, live.Input{
		Interrupt: &live.InterruptSignal{
			ItemID:         itemID,
			PlaybackOffset: offset,
		},
	})
}

func (h *liveSessionHandle) UpdateSession(ctx context.Context, patch live.SessionPatch) error {
	h.touchActivity()
	s := h.currentModelSession()
	if s == nil {
		return live.ErrSessionClosed
	}
	return s.UpdateSession(ctx, patch)
}

func (h *liveSessionHandle) Close() error {
	var closeErr error
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		s := h.modelSess
		h.modelSess = nil
		h.mu.Unlock()

		h.cancel()
		if h.delegation != nil {
			h.delegation.cancelAll()
		}
		if s != nil {
			closeErr = s.Close()
		}
		h.wg.Wait()
		if h.parent != nil {
			h.parent.unregisterLiveSession(h.requestID)
		}
	})
	return closeErr
}

func (h *liveSessionHandle) currentModelSession() live.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	return h.modelSess
}

func (h *liveSessionHandle) sendToModel(ctx context.Context, in live.Input) error {
	s := h.currentModelSession()
	if s == nil {
		return live.ErrSessionClosed
	}
	return s.Send(ctx, in)
}

func (h *liveSessionHandle) touchActivity() {
	h.mu.Lock()
	h.lastActivity = time.Now()
	h.mu.Unlock()
}

func (h *liveSessionHandle) idleLoop() {
	interval := h.runCfg.IdleTimeout / 4
	if interval < 20*time.Millisecond {
		interval = 20 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			h.mu.Lock()
			idle := time.Since(h.lastActivity)
			h.mu.Unlock()
			if idle >= h.runCfg.IdleTimeout {
				h.cancel()
				return
			}
		}
	}
}

func (h *liveSessionHandle) recvLoop() {
	defer func() {
		h.flushPendingTranscripts(false)
		h.emit(&live.Event{
			Type:      live.EventClosed,
			SessionID: h.sessionID,
			Timestamp: time.Now(),
		})
		close(h.outCh)
	}()

	for {
		s := h.currentModelSession()
		if s == nil {
			return
		}
		ev, err := s.Recv(h.ctx)
		if err != nil {
			if h.handleRecvError(err) {
				continue
			}
			return
		}
		if ev == nil {
			continue
		}
		h.touchActivity()
		h.processEvent(ev)
	}
}

func (h *liveSessionHandle) handleRecvError(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, live.ErrSessionClosed) || h.ctx.Err() != nil {
		return false
	}
	if h.tryReconnect() {
		return true
	}
	h.emit(&live.Event{
		Type:      live.EventError,
		SessionID: h.sessionID,
		Timestamp: time.Now(),
		Error: &live.ErrorDetail{
			Type:    "transport_error",
			Message: err.Error(),
			Fatal:   true,
		},
	})
	return false
}

func (h *liveSessionHandle) processEvent(ev *live.Event) {
	if ev.SessionID == "" {
		ev.SessionID = h.sessionID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}

	switch ev.Type {
	case live.EventAudioDelta:
		h.trackEmittedAudio(ev)
	case live.EventTextDelta:
		h.asstTrans.Apply(live.TranscriptDelta{
			ItemID: ev.ItemID,
			Role:   model.RoleAssistant,
			Text:   ev.Text,
		})
	case live.EventTranscriptDelta:
		h.handleTranscriptEvent(ev)
	case live.EventVADSpeechStarted, live.EventInterrupted:
		h.flushAssistantOnInterrupt()
	case live.EventTurnComplete:
		h.flushPendingTranscripts(false)
	case live.EventToolCall:
		if ev.ToolCall != nil {
			h.dispatchToolCall(*ev.ToolCall)
		}
	case live.EventToolCallCancelled:
		if ev.ToolCallCancellation != nil {
			h.markCancelledCalls(ev.ToolCallCancellation.CallIDs)
		}
	case live.EventDelegationRequested:
		if ev.Delegation != nil && h.delegation != nil {
			h.delegation.handleNativeDelegation(*ev.Delegation)
		}
	case live.EventResumptionUpdate:
		if ev.Resumption != nil && ev.Resumption.Handle != "" {
			h.mu.Lock()
			h.resumptionHandle = ev.Resumption.Handle
			h.mu.Unlock()
		}
	case live.EventGoAway:
		h.emit(ev)
		h.tryReconnect()
		return
	}
	h.emit(ev)
}

func (h *liveSessionHandle) trackEmittedAudio(ev *live.Event) {
	if ev.Audio == nil {
		return
	}
	dur := live.AudioDuration(len(ev.Audio.Data), ev.Audio.Format)
	h.mu.Lock()
	if ev.ItemID != "" {
		h.activeItemID = ev.ItemID
	}
	h.emittedAudioDur += dur
	h.mu.Unlock()
}

func (h *liveSessionHandle) handleTranscriptEvent(ev *live.Event) {
	if ev.Transcript == nil {
		return
	}
	td := *ev.Transcript
	if td.Role == model.RoleUser {
		text := h.userTrans.Apply(td)
		if td.Final {
			flushed := h.userTrans.Flush(td.ItemID)
			if flushed == "" {
				flushed = text
			}
			if strings.TrimSpace(flushed) != "" {
				h.recordHistory(model.NewUserMessage(flushed))
				h.persistMessage(model.RoleUser, flushed)
			}
		}
		return
	}

	h.mu.Lock()
	if td.ItemID != "" {
		h.activeItemID = td.ItemID
	}
	h.mu.Unlock()

	h.asstTrans.Apply(td)
	if td.Final {
		flushed := h.asstTrans.Flush(td.ItemID)
		if strings.TrimSpace(flushed) != "" {
			h.recordHistory(model.NewAssistantMessage(flushed))
			h.persistMessage(model.RoleAssistant, flushed)
		}
		h.resetPlaybackCounters()
	}
}

func (h *liveSessionHandle) flushAssistantOnInterrupt() {
	h.mu.Lock()
	emitted := h.emittedAudioDur
	played := h.lastPlayedOffset
	hasPlayed := h.hasPlayedOffset
	h.emittedAudioDur = 0
	h.lastPlayedOffset = 0
	h.hasPlayedOffset = false
	h.activeItemID = ""
	h.mu.Unlock()

	text := h.asstTrans.Flush("")
	if strings.TrimSpace(text) == "" {
		return
	}
	// Honor delivered-only persistence semantics when the client reported a playback offset.
	if hasPlayed && emitted > 0 {
		text = live.TruncateByPlaybackRatio(text, emitted, played)
	}
	if strings.TrimSpace(text) != "" {
		h.recordHistory(model.NewAssistantMessage(text))
		h.persistMessage(model.RoleAssistant, text)
	}
}

func (h *liveSessionHandle) flushPendingTranscripts(interrupted bool) {
	if userText := strings.TrimSpace(h.userTrans.Flush("")); userText != "" {
		h.recordHistory(model.NewUserMessage(userText))
		h.persistMessage(model.RoleUser, userText)
	}
	if interrupted {
		h.flushAssistantOnInterrupt()
		return
	}
	if asstText := strings.TrimSpace(h.asstTrans.Flush("")); asstText != "" {
		h.recordHistory(model.NewAssistantMessage(asstText))
		h.persistMessage(model.RoleAssistant, asstText)
	}
	h.resetPlaybackCounters()
}

func (h *liveSessionHandle) resetPlaybackCounters() {
	h.mu.Lock()
	h.emittedAudioDur = 0
	h.lastPlayedOffset = 0
	h.hasPlayedOffset = false
	h.activeItemID = ""
	h.mu.Unlock()
}

func (h *liveSessionHandle) markCancelledCalls(ids []string) {
	h.mu.Lock()
	for _, id := range ids {
		h.cancelledCalls[id] = struct{}{}
	}
	h.mu.Unlock()
}

func (h *liveSessionHandle) isCallCancelled(callID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.cancelledCalls[callID]
	return ok
}

func (h *liveSessionHandle) dispatchToolCall(tc live.ToolCall) {
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.executeToolCall(tc)
	}()
}

func (h *liveSessionHandle) executeToolCall(tc live.ToolCall) {
	if h.isCallCancelled(tc.CallID) || h.ctx.Err() != nil {
		return
	}

	tl, ok := h.toolsByName[tc.Name]
	var resultText string
	var isErr bool

	if !ok {
		resultText = fmt.Sprintf("tool %q not found", tc.Name)
		isErr = true
	} else {
		resultText, isErr = invokeLiveTool(h.ctx, tl, []byte(tc.Arguments))
	}

	res := &live.ToolResultInput{
		CallID: tc.CallID,
		Name:   tc.Name,
		Output: resultText,
		IsErr:  isErr,
	}
	h.persistToolResult(tc, res)

	// Emit local tool result event for caller observability even if call was canceled late.
	h.emit(&live.Event{
		Type:       live.EventToolResult,
		SessionID:  h.sessionID,
		Timestamp:  time.Now(),
		ToolResult: res,
	})

	if h.isCallCancelled(tc.CallID) || h.ctx.Err() != nil {
		return
	}
	if err := h.sendToModel(h.ctx, live.Input{ToolResult: res}); err != nil && h.ctx.Err() == nil {
		log.WarnfContext(h.ctx, "live runner send tool result failed: %v", err)
	}
}

func invokeLiveTool(ctx context.Context, tl tool.Tool, args []byte) (string, bool) {
	if len(args) == 0 {
		args = []byte("{}")
	}
	if callable, ok := tl.(tool.CallableTool); ok {
		res, err := callable.Call(ctx, args)
		if err != nil {
			return fmt.Sprintf("error: %v", err), true
		}
		return formatLiveToolResult(res), false
	}
	if streamable, ok := tl.(tool.StreamableTool); ok {
		reader, err := streamable.StreamableCall(ctx, args)
		if err != nil {
			return fmt.Sprintf("error: %v", err), true
		}
		defer reader.Close()
		var parts []string
		for {
			chunk, recvErr := reader.Recv()
			if errors.Is(recvErr, io.EOF) {
				break
			}
			if recvErr != nil {
				return fmt.Sprintf("error: %v", recvErr), true
			}
			parts = append(parts, formatLiveToolResult(chunk.Content))
		}
		return strings.Join(parts, ""), false
	}
	return fmt.Sprintf("tool %q is neither callable nor streamable", tl.Declaration().Name), true
}

func formatLiveToolResult(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func (h *liveSessionHandle) tryReconnect() bool {
	policy := h.runCfg.Reconnect
	if !policy.Enabled || h.ctx.Err() != nil {
		return false
	}
	maxAttempts := policy.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultLiveReconnectAttempts
	}
	delay := policy.InitialDelay
	if delay <= 0 {
		delay = defaultLiveReconnectInitial
	}
	maxDelay := policy.MaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultLiveReconnectMax
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := h.connect(h.ctx); err == nil {
			return true
		}
		timer := time.NewTimer(delay)
		select {
		case <-h.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
	return false
}

func (h *liveSessionHandle) emit(ev *live.Event) {
	if ev == nil {
		return
	}
	select {
	case h.outCh <- ev:
	case <-h.ctx.Done():
		// Best-effort non-blocking emit for terminal EventClosed on shutdown.
		if ev.Type == live.EventClosed {
			select {
			case h.outCh <- ev:
			default:
			}
		}
	}
}

func (h *liveSessionHandle) recordHistory(msg model.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.historySnapshot = append(h.historySnapshot, msg)
	limit := h.runCfg.MaxHistoryMessages
	if limit <= 0 {
		limit = defaultLiveMaxHistoryMsgs
	}
	if len(h.historySnapshot) > limit {
		h.historySnapshot = h.historySnapshot[len(h.historySnapshot)-limit:]
	}
}

func (h *liveSessionHandle) persistMessage(role model.Role, text string) {
	if !h.persistTrans || h.parent == nil || h.parent.sessionService == nil || h.sess == nil {
		return
	}
	author := authorUser
	if role == model.RoleAssistant {
		author = h.parent.defaultAgentName
		if author == "" {
			author = "assistant"
		}
	}
	msg := model.Message{Role: role, Content: text}
	evt := event.NewResponseEvent(
		h.invocationID,
		author,
		&model.Response{
			ID:        uuid.NewString(),
			Object:    model.ObjectTypeChatCompletion,
			Created:   time.Now().Unix(),
			Model:     h.model.Info().Name,
			Choices:   []model.Choice{{Index: 0, Message: msg}},
			Timestamp: time.Now(),
			Done:      true,
		},
	)
	evt.RequestID = h.requestID

	pCtx, cancel := context.WithTimeout(context.Background(), livePersistenceTimeout)
	defer cancel()
	if err := h.parent.sessionService.AppendEvent(pCtx, h.sess, evt); err != nil {
		log.WarnfContext(pCtx, "live runner persist transcript failed: %v", err)
	}
}

func (h *liveSessionHandle) persistToolResult(tc live.ToolCall, res *live.ToolResultInput) {
	if !h.persistTrans || h.parent == nil || h.parent.sessionService == nil || h.sess == nil {
		return
	}
	msg := model.NewToolMessage(res.CallID, res.Name, res.Output)
	evt := event.NewResponseEvent(
		h.invocationID,
		tc.Name,
		&model.Response{
			ID:        uuid.NewString(),
			Object:    model.ObjectTypeToolResponse,
			Created:   time.Now().Unix(),
			Choices:   []model.Choice{{Index: 0, Message: msg}},
			Timestamp: time.Now(),
			Done:      false,
		},
	)
	evt.RequestID = h.requestID

	pCtx, cancel := context.WithTimeout(context.Background(), livePersistenceTimeout)
	defer cancel()
	if err := h.parent.sessionService.AppendEvent(pCtx, h.sess, evt); err != nil {
		log.WarnfContext(pCtx, "live runner persist tool result failed: %v", err)
	}
}

func extractLiveHistory(sess *session.Session, maxMessages int) []model.Message {
	if sess == nil || maxMessages <= 0 {
		return nil
	}
	events := sess.GetEvents()
	var msgs []model.Message
	for _, e := range events {
		if e.Response == nil || e.IsPartial || len(e.Choices) == 0 {
			continue
		}
		m := e.Choices[0].Message
		if (m.Role == model.RoleUser || m.Role == model.RoleAssistant) && strings.TrimSpace(m.Content) != "" {
			msgs = append(msgs, model.Message{Role: m.Role, Content: m.Content})
		}
	}
	if len(msgs) > maxMessages {
		msgs = msgs[len(msgs)-maxMessages:]
	}
	return msgs
}
