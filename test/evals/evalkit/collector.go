//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonmap"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	maxCapturedRequestBytes = 256 << 10
	maxMessageContentRunes  = 24 << 10
)

type turnState struct {
	index         int
	label         string
	finalAuthor   string
	finalAnswer   string
	beforeModelAt time.Time
	firstTokenAt  time.Time
	ttftObserved  bool
	requestCount  int
	eventTokens   model.Usage
	traceTokens   model.Usage
	traceStatus   string
	durationS     float64
	closed        bool
}

// Collector is a read-only plugin that observes one or more runner.Run calls
// inside a single case trial. It deliberately does not implement AfterModel:
// model callbacks run per streaming chunk, break the graph fast path, and are
// retried by the model retry layer. OnEvent + BeforeModel + AfterRun(trace)
// give full evidence without changing model behavior.
type Collector struct {
	name  string
	label string

	mu                         sync.Mutex
	rootInvocationID           string
	runRequestID               string
	stepKeys                   map[string]struct{}
	rootSteps                  int
	treeSteps                  int
	rootToolCalls              int
	treeToolCalls              int
	toolCalls                  map[string]*ToolCallRecord
	toolCallOrder              []string
	toolSeq                    int
	toolStartedAt              map[string]time.Time
	pendingToolCalls           map[string]string // call key to parent invocation ID
	toolResultSeen             map[string]struct{}
	orphanToolResults          int
	authors                    []string
	structuredOutputSeen       bool
	structuredOutput           any
	responseFormatSeen         bool
	requestTools               [][]string
	usageKeys                  map[string]struct{}
	projectedRequests          []string
	projectedRequestsTruncated bool
	requests                   []RequestRecord
	captureRequests            bool
	toolSearchCalls            []string
	turns                      []*turnState
	traceRuns                  int
	trajectoryOK               bool
	skills                     []string
	graphNodes                 []string
	completionCount            int
	completionsWithError       int
	runOutcome                 string
	errorMessages              []string
	sawTerminalError           bool
	lastErrorInvocationID      string
	lastErrorType              string
	recoveredAfterError        bool
	terminalErrorCount         int
	segmentOpen                bool
	segment                    segmentStart
	runs                       []RunSnapshot
	attached                   []*Stream
	streamObserved             bool
	streamValue                bool
	streamMixed                bool
	startedAt                  time.Time
}

type segmentStart struct {
	steps          int
	rootSteps      int
	toolCalls      int
	rootToolCalls  int
	requests       int
	authors        int
	errors         int
	completions    int
	completionErrs int
	terminalErrors int
	toolSeq        int
	orphans        int
	startedAt      time.Time
}

// NewCollector creates a collector with a unique plugin name.
func NewCollector(caseID string) (*Collector, error) {
	return NewCollectorWithLabel(caseID, "")
}

// NewCollectorWithLabel creates a collector tagged with a run label so
// multi-run cases can keep each runner.Run's evidence separate.
func NewCollectorWithLabel(caseID, label string) (*Collector, error) {
	c := &Collector{
		name:             fmt.Sprintf("quickeval-%s-%d", sanitizeName(caseID), time.Now().UnixNano()),
		label:            label,
		stepKeys:         make(map[string]struct{}),
		toolCalls:        make(map[string]*ToolCallRecord),
		toolStartedAt:    make(map[string]time.Time),
		pendingToolCalls: make(map[string]string),
		toolResultSeen:   make(map[string]struct{}),
		usageKeys:        make(map[string]struct{}),
		startedAt:        time.Now(),
		segment:          segmentStart{startedAt: time.Now()},
	}
	if _, err := plugin.NewManager(c); err != nil {
		return nil, fmt.Errorf("create eval plugin: %w", err)
	}
	return c, nil
}

// Name implements plugin.Plugin.
func (c *Collector) Name() string { return c.name }

// Register implements plugin.Plugin.
func (c *Collector) Register(r *plugin.Registry) {
	r.OnEvent(c.onEvent)
	r.BeforeModel(c.beforeModel)
	r.AfterRun(c.afterRun)
}

// RunOptions returns the run options a suite must pass to runner.Run. It
// enables the collector plugin and the execution trace, because trajectory
// assertions need the trace. Use RunOptionsWithoutTrace for cases that must
// exercise the framework default fast path.
func (c *Collector) RunOptions() []agent.RunOption {
	opts := c.RunOptionsWithoutTrace()
	return append(opts, agent.WithExecutionTraceEnabled(true))
}

// RunOptionsWithoutTrace attaches the collector as a plugin but leaves the
// execution trace at its framework default (disabled). Evidence that requires
// a trace, such as TrajectoryComplete, is unavailable in this mode.
func (c *Collector) RunOptionsWithoutTrace() []agent.RunOption {
	return []agent.RunOption{plugin.WithPlugins(c)}
}

// BeginTurn explicitly starts a new labeled turn so multi-turn scenarios keep
// per-turn answers, TTFT, and token counts isolated. Even when callers do not
// invoke BeginTurn, Collector automatically starts a fresh turn after each
// completed runner.Run (afterRun).
func (c *Collector) BeginTurn(label string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.turns); n > 0 {
		c.turns[n-1].closed = true
	}
	c.turns = append(c.turns, &turnState{
		index: len(c.turns) + 1,
		label: label,
	})
}

func (c *Collector) activeTurnLocked() *turnState {
	if len(c.turns) == 0 || c.turns[len(c.turns)-1].closed {
		c.turns = append(c.turns, &turnState{
			index: len(c.turns) + 1,
		})
	}
	return c.turns[len(c.turns)-1]
}

// CaptureRequests enables BeforeModel request snapshots. It is opt-in because
// snapshots can be large and contain sensitive prompt text.
// cloneMessages freezes the decision-grade request evidence so later adapter
// or callback mutations cannot rewrite what the model actually received.
func cloneMessages(messages []model.Message) []model.Message {
	out := make([]model.Message, len(messages))
	for i, msg := range messages {
		out[i] = providerdata.CloneMessage(msg)
		if out[i].ProviderData != nil {
			providerData := *out[i].ProviderData
			providerData.Payload = bytes.Clone(out[i].ProviderData.Payload)
			out[i].ProviderData = &providerData
		}
		// Legacy messages have no native record; their projections still need
		// to be detached so a later callback cannot rewrite captured evidence.
		out[i].ContentParts = cloneContentParts(msg.ContentParts)
		out[i].ToolCalls = cloneToolCalls(msg.ToolCalls)
	}
	return out
}

func cloneToolCalls(calls []model.ToolCall) []model.ToolCall {
	if calls == nil {
		return nil
	}
	out := make([]model.ToolCall, len(calls))
	for i, call := range calls {
		out[i] = call
		out[i].Function.Arguments = bytes.Clone(call.Function.Arguments)
		out[i].ExtraFields = jsonmap.Clone(call.ExtraFields)
		if call.Index != nil {
			index := *call.Index
			out[i].Index = &index
		}
	}
	return out
}

func cloneContentParts(parts []model.ContentPart) []model.ContentPart {
	out := make([]model.ContentPart, len(parts))
	for i, part := range parts {
		out[i] = part
		if part.Text != nil {
			text := *part.Text
			out[i].Text = &text
		}
		if part.Image != nil {
			image := *part.Image
			image.Data = append([]byte(nil), part.Image.Data...)
			out[i].Image = &image
		}
		if part.Audio != nil {
			audio := *part.Audio
			audio.Data = append([]byte(nil), part.Audio.Data...)
			out[i].Audio = &audio
		}
		if part.Video != nil {
			video := *part.Video
			video.Data = append([]byte(nil), part.Video.Data...)
			out[i].Video = &video
		}
		if part.File != nil {
			file := *part.File
			file.Data = append([]byte(nil), part.File.Data...)
			out[i].File = &file
		}
		if part.ContentRef != nil {
			ref := *part.ContentRef
			out[i].ContentRef = &ref
		}
	}
	return out
}

func cloneToolDeclarations(tools map[string]tool.Tool) map[string]*tool.Declaration {
	if len(tools) == 0 {
		return nil
	}
	out := make(map[string]*tool.Declaration, len(tools))
	for name, t := range tools {
		if t == nil || t.Declaration() == nil {
			continue
		}
		data, err := json.Marshal(t.Declaration())
		if err != nil {
			continue
		}
		var decl tool.Declaration
		if err := json.Unmarshal(data, &decl); err != nil {
			continue
		}
		out[name] = &decl
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneStructuredOutput(so *model.StructuredOutput) *model.StructuredOutput {
	if so == nil {
		return nil
	}
	cp := *so
	if so.JSONSchema != nil {
		js := *so.JSONSchema
		js.Schema = jsonmap.Clone(so.JSONSchema.Schema)
		cp.JSONSchema = &js
	}
	return &cp
}

func (c *Collector) CaptureRequests(enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !enabled {
		c.projectedRequests = nil
		c.projectedRequestsTruncated = false
		c.requests = nil
	}
	c.captureRequests = enabled
}

func (c *Collector) beforeModel(
	ctx context.Context,
	args *model.BeforeModelArgs,
) (*model.BeforeModelResult, error) {
	if c == nil || args == nil || args.Request == nil {
		return nil, nil
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	// A run that reached the model has started even if no event was emitted
	// yet. Opening the segment here makes an interrupted second run visible
	// instead of silently inheriting the previous run's identity.
	if !c.segmentOpen {
		c.segmentOpen = true
		if c.segment.startedAt.IsZero() {
			c.segment.startedAt = now
		}
	}
	inv, _ := agent.InvocationFromContext(ctx)
	if c.runRequestID == "" && inv != nil {
		c.runRequestID = inv.RunOptions.RequestID
	}
	if c.streamObserved {
		if c.streamValue != args.Request.Stream {
			c.streamMixed = true
		}
	} else {
		c.streamObserved = true
		c.streamValue = args.Request.Stream
	}

	turn := c.activeTurnLocked()
	turn.requestCount++
	if turn.beforeModelAt.IsZero() {
		turn.beforeModelAt = now
	}
	if args.Request.StructuredOutput != nil {
		c.responseFormatSeen = true
	}
	if len(args.Request.Tools) > 0 {
		names := make([]string, 0, len(args.Request.Tools))
		for name := range args.Request.Tools {
			names = append(names, name)
		}
		sort.Strings(names)
		c.requestTools = append(c.requestTools, names)
	} else {
		c.requestTools = append(c.requestTools, nil)
	}
	if c.captureRequests {
		encoded, truncated := marshalMessagesSafely(args.Request.Messages)
		if encoded != "" {
			c.projectedRequests = append(c.projectedRequests, encoded)
		}
		if truncated {
			c.projectedRequestsTruncated = true
		}
		record := RequestRecord{
			Run:              c.label,
			RunIndex:         len(c.runs),
			Turn:             turn.index,
			Index:            len(c.requests),
			Stream:           args.Request.Stream,
			Messages:         cloneMessages(args.Request.Messages),
			ToolDeclarations: cloneToolDeclarations(args.Request.Tools),
			StructuredOutput: cloneStructuredOutput(args.Request.StructuredOutput),
		}
		if inv != nil {
			record.InvocationID = inv.InvocationID
		}
		c.requests = append(c.requests, record)
	}
	return nil, nil
}

// marshalMessagesSafely always produces valid JSON. When the serialized
// messages exceed maxCapturedRequestBytes, oversized individual message bodies
// are head/tail trimmed by rune rather than slicing raw JSON bytes mid-document.
func marshalMessagesSafely(msgs []model.Message) (string, bool) {
	data, err := json.Marshal(msgs)
	if err == nil && len(data) <= maxCapturedRequestBytes {
		return string(data), false
	}
	trimmed := make([]model.Message, len(msgs))
	truncated := false
	for i, m := range msgs {
		trimmed[i] = m
		runes := []rune(m.Content)
		if len(runes) > maxMessageContentRunes {
			half := maxMessageContentRunes / 2
			trimmed[i].Content = string(runes[:half]) + "\n...[evalkit trimmed]...\n" + string(runes[len(runes)-half:])
			truncated = true
		}
	}
	data, err = json.Marshal(trimmed)
	if err != nil {
		return "", true
	}
	if len(data) <= maxCapturedRequestBytes {
		return string(data), truncated
	}
	budget := maxCapturedRequestBytes / max(len(trimmed), 1)
	if budget < 256 {
		budget = 256
	}
	for i := range trimmed {
		runes := []rune(trimmed[i].Content)
		if len(runes) > budget {
			half := budget / 2
			trimmed[i].Content = string(runes[:half]) + "...[trimmed]..." + string(runes[len(runes)-half:])
			truncated = true
		}
	}
	data, err = json.Marshal(trimmed)
	if err != nil {
		return "", true
	}
	return string(data), true
}

func (c *Collector) onEvent(
	_ context.Context,
	_ *agent.Invocation,
	e *event.Event,
) (*event.Event, error) {
	if c == nil || e == nil || e.Response == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	turn := c.activeTurnLocked()
	if !c.segmentOpen {
		c.segmentOpen = true
		if c.segment.startedAt.IsZero() {
			c.segment.startedAt = time.Now()
		}
	}

	if c.runRequestID == "" && e.RequestID != "" {
		c.runRequestID = e.RequestID
	}

	if e.IsRunnerCompletion() {
		c.completionCount++
		if e.RunOutcome != nil {
			c.runOutcome = string(e.RunOutcome.Status)
		}
		if e.Response != nil && e.Response.Error != nil {
			c.completionsWithError++
			c.errorMessages = append(c.errorMessages, e.Response.Error.Message)
		}
	}
	if !e.IsPartial && e.IsTerminalError() {
		c.sawTerminalError = true
		c.terminalErrorCount++
		c.recoveredAfterError = false
		c.lastErrorInvocationID = e.InvocationID
		c.lastErrorType = e.Response.Error.Type
		c.errorMessages = append(c.errorMessages, e.Response.Error.Message)
	} else if !e.IsPartial && e.Response != nil && e.Response.Error != nil {
		c.lastErrorInvocationID = e.InvocationID
		c.lastErrorType = e.Response.Error.Type
	}
	if !e.IsPartial && e.Done && e.IsValidContent() &&
		!e.IsToolCallResponse() && !e.IsRunnerCompletion() && isAssistantResponse(e) {
		// A complete assistant answer only proves recovery when it belongs to
		// the same invocation that reported the error and the error was not a
		// flow error. A flow error is terminal, and a sibling branch answering
		// after another branch failed must not turn the run into a success.
		if c.lastErrorType != model.ErrorTypeFlowError &&
			(c.lastErrorInvocationID == "" || c.lastErrorInvocationID == e.InvocationID) {
			c.recoveredAfterError = true
		}
	}

	if c.rootInvocationID == "" && e.ParentInvocationID == "" {
		c.rootInvocationID = e.InvocationID
	}
	if c.rootInvocationID == "" {
		c.rootInvocationID = e.InvocationID
	}
	root := e.ParentInvocationID == "" || e.InvocationID == c.rootInvocationID

	if e.Author != "" && !contains(c.authors, e.Author) {
		c.authors = append(c.authors, e.Author)
	}

	if !turn.ttftObserved && !turn.beforeModelAt.IsZero() && hasPayload(e.Response) && isAssistantResponse(e) {
		now := time.Now()
		if !now.Before(turn.beforeModelAt) {
			turn.firstTokenAt = now
			turn.ttftObserved = true
		}
	}

	if e.StructuredOutput != nil {
		c.structuredOutputSeen = true
		c.structuredOutput = e.StructuredOutput
	}

	if e.IsFinalResponse() && !e.IsToolResultResponse() && !e.IsToolCallResponse() && isAssistantResponse(e) {
		if answer := eventText(e); answer != "" {
			turn.finalAnswer = answer
			turn.finalAuthor = e.Author
		}
	}

	if isDecisionEvent(e) {
		key := e.InvocationID + "\x00" + e.ID
		if e.ID == "" {
			key = fmt.Sprintf("%s\x00%d\x00%d", e.InvocationID, e.Timestamp.UnixNano(), c.treeSteps)
		}
		if _, ok := c.stepKeys[key]; !ok {
			c.stepKeys[key] = struct{}{}
			c.treeSteps++
			if root {
				c.rootSteps++
			}
		}
	}

	if !e.IsPartial && e.IsToolCallResponse() {
		c.recordToolCalls(e, root, turn.index)
	}
	if !e.IsPartial && e.IsToolResultResponse() {
		c.recordToolResult(e, turn.index)
	}
	if e.Usage != nil && (!e.IsPartial || e.Usage.TotalTokens > 0) {
		c.recordUsage(e, turn)
	}
	if !e.IsPartial {
		c.recordToolSearch(e)
	}
	return nil, nil
}

func scopedToolKey(runIndex int, e *event.Event, callID string) string {
	return fmt.Sprintf("%d\x00%s\x00%s\x00%s", runIndex, e.RequestID, e.InvocationID, callID)
}

func (c *Collector) recordToolCalls(e *event.Event, root bool, turnIdx int) {
	for _, choice := range e.Choices {
		tcs := choice.Message.ToolCalls
		if len(tcs) == 0 {
			tcs = choice.Delta.ToolCalls
		}
		runIndex := len(c.runs)
		requestID := e.RequestID
		for i, tc := range tcs {
			key := scopedToolKey(runIndex, e, tc.ID)
			if tc.ID == "" {
				key = fmt.Sprintf("%d\x00%s\x00anon:%s#%d#%s#%d",
					runIndex, requestID, e.InvocationID, c.treeSteps, tc.Function.Name, i)
			}
			rec, ok := c.toolCalls[key]
			if ok && rec.ResultObserved {
				// The same tool ID can be reused after its first call closed
				// (for example two turns of one agent loop). The new call is a
				// distinct invocation and needs its own result evidence.
				key = fmt.Sprintf("%s\x00seq:%d", key, c.toolSeq+1)
				rec, ok = c.toolCalls[key]
			}
			if !ok {
				occurrence := 0
				if tc.ID != "" {
					occurrence = c.nextCallOccurrenceLocked(runIndex, e.InvocationID, tc.ID)
				}
				c.toolSeq++
				rec = &ToolCallRecord{
					CallID:         tc.ID,
					Name:           tc.Function.Name,
					Arguments:      string(tc.Function.Arguments),
					StepIndex:      c.treeSteps,
					TurnIndex:      turnIdx,
					Seq:            c.toolSeq,
					RunIndex:       runIndex,
					RequestID:      requestID,
					CallRequest:    len(c.requests),
					CallOccurrence: occurrence,
					InvocationID:   e.InvocationID,
					Author:         e.Author,
				}
				c.toolCalls[key] = rec
				c.toolCallOrder = append(c.toolCallOrder, key)
				c.treeToolCalls++
				if root {
					c.rootToolCalls++
				}
			}
			rec.BatchSize = len(tcs)
			if tc.Function.Name != "" {
				rec.Name = tc.Function.Name
			}
			if len(tc.Function.Arguments) > 0 {
				rec.Arguments = string(tc.Function.Arguments)
			}
			if _, ok := c.toolStartedAt[key]; !ok {
				c.toolStartedAt[key] = time.Now()
			}
			c.pendingToolCalls[key] = e.ParentInvocationID
		}
	}
}

// nextCallOccurrenceLocked counts repeated IDs within one invocation's history.
// A replayed call is a new occurrence even when the provider reuses its ID.
func (c *Collector) nextCallOccurrenceLocked(runIndex int, invocationID, callID string) int {
	occurrence := 1
	for _, key := range c.toolCallOrder {
		rec := c.toolCalls[key]
		if rec != nil && rec.RunIndex == runIndex && rec.InvocationID == invocationID &&
			rec.CallID == callID && rec.CallOccurrence > 0 {
			occurrence++
		}
	}
	return occurrence
}

func (c *Collector) recordToolResult(e *event.Event, turnIdx int) {
	for _, choice := range e.Choices {
		msg := choice.Message
		if msg.ToolID == "" {
			msg = choice.Delta
		}
		if msg.ToolID == "" {
			continue
		}
		runIndex := len(c.runs)
		key := c.matchToolResultLocked(runIndex, e, msg.ToolID)
		orphan := key == ""
		if orphan {
			// Keep the unmatched result for diagnostics, but do not attribute
			// a tool name to a call we never saw.
			c.orphanToolResults++
			c.toolSeq++
			key = scopedToolKey(runIndex, e, msg.ToolID)
			rec := &ToolCallRecord{
				CallID:       msg.ToolID,
				StepIndex:    c.treeSteps,
				TurnIndex:    turnIdx,
				Seq:          c.toolSeq,
				RunIndex:     runIndex,
				RequestID:    e.RequestID,
				InvocationID: e.InvocationID,
				Author:       e.Author,
			}
			c.toolCalls[key] = rec
			c.toolCallOrder = append(c.toolCallOrder, key)
		}
		if _, seen := c.toolResultSeen[key]; seen {
			continue
		}
		c.toolResultSeen[key] = struct{}{}
		rec := c.toolCalls[key]
		delete(c.pendingToolCalls, key)
		if !orphan && rec.Name == "" {
			rec.Name = msg.ToolName
		}
		rec.ResultObserved = true
		// A delayed event supersedes trace evidence even when its body is empty.
		rec.ResultObservedFromTrace = false
		rec.Result = msg.Content
		rec.Error = ""
		if e.Response.Error != nil {
			rec.Error = e.Response.Error.Message
		}
		if started, ok := c.toolStartedAt[key]; ok {
			rec.DurationMs = time.Since(started).Milliseconds()
		}
	}
}

// matchToolResultLocked resolves a tool result to the call it belongs to.
// A delayed result needs a matching request or invocation ID to close a prior run.
func (c *Collector) matchToolResultLocked(runIndex int, e *event.Event, callID string) string {
	if callID == "" {
		return ""
	}
	exact := scopedToolKey(runIndex, e, callID)
	if rec, ok := c.toolCalls[exact]; ok && !rec.ResultObserved {
		return exact
	}
	var sameRun, previousRun string
	for _, key := range c.toolCallOrder {
		rec := c.toolCalls[key]
		if rec == nil || rec.ResultObserved || rec.CallID != callID {
			continue
		}
		if e.RequestID != "" && rec.RequestID != "" && rec.RequestID != e.RequestID {
			continue
		}
		if e.InvocationID != "" && rec.InvocationID != "" && rec.InvocationID != e.InvocationID {
			// Graph model and tool nodes run in separate invocations under
			// the same graph. Ordinary sibling invocations cannot share results.
			if len(e.StateDelta[graph.MetadataKeyTool]) == 0 || e.ParentInvocationID == "" ||
				c.pendingToolCalls[key] != e.ParentInvocationID {
				continue
			}
		}
		switch {
		case rec.RunIndex == runIndex && sameRun == "":
			sameRun = key
		case rec.RunIndex == runIndex-1 && previousRun == "":
			if (e.RequestID != "" && rec.RequestID == e.RequestID) ||
				(e.InvocationID != "" && rec.InvocationID == e.InvocationID) {
				previousRun = key
			}
		}
	}
	if sameRun != "" {
		return sameRun
	}
	if previousRun != "" {
		return previousRun
	}
	if _, ok := c.toolCalls[exact]; ok {
		// Already closed: return the exact record so a duplicate result is
		// ignored rather than turned into a second orphan.
		return exact
	}
	return ""
}

func (c *Collector) recordUsage(e *event.Event, turn *turnState) {
	u := e.Usage
	if u == nil || (u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0) {
		return
	}
	key := e.ID
	if key == "" {
		key = fmt.Sprintf("%s|%d|%d|%d", e.InvocationID, e.Timestamp.UnixNano(), u.PromptTokens, u.CompletionTokens)
	}
	if _, ok := c.usageKeys[key]; ok {
		return
	}
	c.usageKeys[key] = struct{}{}
	turn.eventTokens.PromptTokens += u.PromptTokens
	turn.eventTokens.CompletionTokens += u.CompletionTokens
	turn.eventTokens.TotalTokens += u.TotalTokens
	turn.eventTokens.PromptTokensDetails.CachedTokens += u.PromptTokensDetails.CachedTokens
	turn.eventTokens.CompletionTokensDetails.ReasoningTokens += u.CompletionTokensDetails.ReasoningTokens
}

func (c *Collector) recordToolSearch(e *event.Event) {
	for _, choice := range e.Choices {
		if choice.Message.ProviderData == nil || len(choice.Message.ProviderData.Payload) == 0 {
			continue
		}
		var items []map[string]any
		if err := json.Unmarshal(choice.Message.ProviderData.Payload, &items); err != nil {
			continue
		}
		for _, item := range items {
			typ, _ := item["type"].(string)
			if typ != "tool_search_call" && typ != "tool_search_output" {
				continue
			}
			raw, _ := json.Marshal(item)
			c.toolSearchCalls = append(c.toolSearchCalls, string(raw))
		}
	}
}

func (c *Collector) afterRun(_ context.Context, args *plugin.AfterRunArgs) error {
	if c == nil || args == nil || args.CompletionEvent == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	turn := c.activeTurnLocked()
	defer func() { turn.closed = true }()

	tr := args.CompletionEvent.ExecutionTrace
	if tr == nil {
		c.finishSegmentLocked(turn, args.CompletionEvent, nil)
		return nil
	}
	c.traceRuns++
	if c.traceRuns == 1 {
		c.trajectoryOK = true
	}
	turn.traceStatus = string(tr.Status)
	if tr.Status != trace.TraceStatusCompleted {
		c.trajectoryOK = false
	}
	if tr.Usage != nil {
		turn.traceTokens.PromptTokens += tr.Usage.PromptTokens
		turn.traceTokens.CompletionTokens += tr.Usage.CompletionTokens
		turn.traceTokens.TotalTokens += tr.Usage.TotalTokens
		turn.traceTokens.PromptTokensDetails.CachedTokens += tr.Usage.PromptTokensDetails.CachedTokens
		turn.traceTokens.CompletionTokensDetails.ReasoningTokens += tr.Usage.CompletionTokensDetails.ReasoningTokens
	}
	if !tr.StartedAt.IsZero() && !tr.EndedAt.IsZero() {
		turn.durationS += tr.EndedAt.Sub(tr.StartedAt).Seconds()
	}
	if turn.finalAnswer == "" && tr.Output != nil && strings.TrimSpace(tr.Output.Text) != "" {
		// trace.Output is a marshaled model.Message. Only an assistant message
		// is an answer; tool results and graph state snapshots are not.
		var message model.Message
		if err := json.Unmarshal([]byte(tr.Output.Text), &message); err == nil &&
			message.Role == model.RoleAssistant {
			if answer := strings.TrimSpace(message.Content); answer != "" {
				turn.finalAnswer = answer
			}
		}
	}
	runIndex := len(c.runs)
	traceUsed := make(map[string]struct{})
	for _, step := range tr.Steps {
		for _, skill := range step.Skills {
			if skill.Name != "" && !contains(c.skills, skill.Name) {
				c.skills = append(c.skills, skill.Name)
			}
		}
		if step.NodeID != "" && !contains(c.graphNodes, step.NodeID) {
			c.graphNodes = append(c.graphNodes, step.NodeID)
		}
		runIndex = len(c.runs)
		nested := isNestedTraceStep(tr, step)
		for _, toolCall := range step.Tools {
			key := c.matchToolForTraceLocked(runIndex, toolCall, traceUsed)
			if key == "" {
				key = fmt.Sprintf("%d\x00trace:%s#%s#%d",
					runIndex, step.StepID, toolCall.Name, len(c.toolCallOrder))
			}
			traceUsed[key] = struct{}{}
			if rec, ok := c.toolCalls[key]; !ok {
				occurrence := 0
				if toolCall.ID != "" {
					occurrence = c.nextCallOccurrenceLocked(runIndex, step.InvocationID, toolCall.ID)
				}
				c.toolSeq++
				c.toolCalls[key] = &ToolCallRecord{
					CallID:         toolCall.ID,
					Name:           toolCall.Name,
					Arguments:      stringify(toolCall.Arguments),
					Result:         stringify(toolCall.Result),
					Error:          toolCall.Error,
					ResultObserved: false,
					// The trace is diagnostic evidence for outer calls, not
					// proof that the caller-visible event stream carried the
					// tool result. Nested StreamInner=false sub-agent tools are
					// marked TraceOnly because the outer stream intentionally
					// omits them.
					ResultObservedFromTrace: toolCall.Result != nil || toolCall.Error != "",
					TraceOnly:               nested,
					StepIndex:               c.treeSteps,
					TurnIndex:               turn.index,
					Seq:                     c.toolSeq,
					RunIndex:                runIndex,
					CallRequest:             len(c.requests),
					CallOccurrence:          occurrence,
					InvocationID:            step.InvocationID,
				}
				c.toolCallOrder = append(c.toolCallOrder, key)
				c.treeToolCalls++
				if !nested {
					c.rootToolCalls++
				}
			} else if !rec.ResultObserved {
				if rec.Result == "" && toolCall.Result != nil {
					rec.Result = stringify(toolCall.Result)
					rec.ResultObservedFromTrace = true
				}
				if rec.Error == "" && toolCall.Error != "" {
					rec.Error = toolCall.Error
					rec.ResultObservedFromTrace = true
				}
			}
			// A trace-only result never closes a pending call; only a matching
			// tool result event proves the result was delivered.
			if rec := c.toolCalls[key]; rec != nil && rec.ResultObserved {
				if _, pending := c.pendingToolCalls[key]; pending {
					delete(c.pendingToolCalls, key)
					c.toolResultSeen[key] = struct{}{}
				}
			}
		}
	}
	c.finishSegmentLocked(turn, args.CompletionEvent, tr)
	return nil
}

// finishSegmentLocked closes the current runner.Run segment and appends one
// RunSnapshot. Counters are deltas from the previous segment so sequential
// runs through one collector keep separate evidence.
func (c *Collector) finishSegmentLocked(
	turn *turnState,
	completion *event.Event,
	tr *trace.Trace,
) {
	if turn == nil || completion == nil {
		return
	}
	outcome := ""
	if completion.RunOutcome != nil {
		outcome = string(completion.RunOutcome.Status)
	}
	duration := time.Since(c.segment.startedAt).Seconds()
	if tr != nil && !tr.StartedAt.IsZero() && !tr.EndedAt.IsZero() {
		duration = tr.EndedAt.Sub(tr.StartedAt).Seconds()
	}
	runIndex := len(c.runs)
	pendingInSegment := 0
	for key := range c.pendingToolCalls {
		if rec := c.toolCalls[key]; rec != nil && rec.RunIndex == runIndex {
			pendingInSegment++
		}
	}
	allObserved := true
	for _, key := range c.toolCallOrder {
		rec := c.toolCalls[key]
		if rec != nil && rec.RunIndex == runIndex && !toolCallClosedForTrajectory(rec) {
			allObserved = false
		}
	}
	runTrajectory := tr != nil && tr.Status == trace.TraceStatusCompleted &&
		c.orphanToolResults-c.segment.orphans == 0 && pendingInSegment == 0 && allObserved
	run := RunSnapshot{
		Label:                c.label,
		RequestID:            completion.RequestID,
		Terminal:             c.segmentTerminalLocked(completion),
		RunOutcome:           outcome,
		CompletionCount:      c.completionCount - c.segment.completions,
		CompletionsWithError: c.completionsWithError - c.segment.completionErrs,
		ErrorMessages:        append([]string(nil), c.errorMessages[c.segment.errors:]...),
		Steps:                c.treeSteps - c.segment.steps,
		ToolCalls:            c.treeToolCalls - c.segment.toolCalls,
		Requests:             len(c.requests) - c.segment.requests,
		FinalAnswer:          turn.finalAnswer,
		FinalAuthor:          turn.finalAuthor,
		DurationS:            duration,
		TrajectoryComplete:   runTrajectory,
	}
	c.runs = append(c.runs, run)
	c.segment = segmentStart{
		steps:          c.treeSteps,
		rootSteps:      c.rootSteps,
		toolCalls:      c.treeToolCalls,
		rootToolCalls:  c.rootToolCalls,
		requests:       len(c.requests),
		authors:        len(c.authors),
		errors:         len(c.errorMessages),
		completions:    c.completionCount,
		completionErrs: c.completionsWithError,
		terminalErrors: c.terminalErrorCount,
		toolSeq:        c.toolSeq,
		orphans:        c.orphanToolResults,
		startedAt:      time.Now(),
	}
	c.segmentOpen = false
	c.recoveredAfterError = false
	c.sawTerminalError = false
	c.lastErrorInvocationID = ""
	c.lastErrorType = ""
	c.runOutcome = ""
	c.runRequestID = ""
}

func (c *Collector) segmentTerminalLocked(completion *event.Event) Terminal {
	if completion != nil && completion.RunOutcome != nil {
		switch completion.RunOutcome.Status {
		case event.RunOutcomeStatusCancelled:
			return TerminalCanceled
		case event.RunOutcomeStatusTimedOut:
			return TerminalTimedOut
		}
	}
	if completion != nil && completion.Response != nil && completion.Response.Error != nil {
		return TerminalError
	}
	if c.terminalErrorCount > c.segment.terminalErrors && !c.recoveredAfterError {
		return TerminalError
	}
	return TerminalCompleted
}

func (c *Collector) matchAnonToolLocked(runIndex int, toolName string, used map[string]struct{}) string {
	prefix := fmt.Sprintf("%d\x00", runIndex)
	for _, key := range c.toolCallOrder {
		if !strings.HasPrefix(key, prefix) || !strings.Contains(key, "\x00anon:") {
			continue
		}
		if _, skip := used[key]; skip {
			continue
		}
		if rec := c.toolCalls[key]; rec != nil && rec.Name == toolName {
			return key
		}
	}
	return ""
}

// matchToolForTraceLocked matches a trace tool entry to one call occurrence.
// Each call and each trace entry is consumed at most once, in execution order;
// arguments disambiguate reused call IDs when the provider keeps them.
func (c *Collector) matchToolForTraceLocked(
	runIndex int,
	toolCall trace.Tool,
	used map[string]struct{},
) string {
	if toolCall.ID == "" {
		return c.matchAnonToolLocked(runIndex, toolCall.Name, used)
	}
	wantArgs := strings.TrimSpace(stringify(toolCall.Arguments))
	var fallback string
	for _, key := range c.toolCallOrder {
		if _, skip := used[key]; skip {
			continue
		}
		rec := c.toolCalls[key]
		if rec == nil || rec.RunIndex != runIndex || rec.CallID != toolCall.ID {
			continue
		}
		if wantArgs != "" && strings.TrimSpace(rec.Arguments) == wantArgs {
			return key
		}
		if fallback == "" {
			fallback = key
		}
	}
	return fallback
}

// isNestedTraceStep reports whether a trace step belongs to a sub-agent rather
// than the root agent. Sub-agents wrapped as Team members or AgentTools run
// with StreamInner=false by default, so their internal tool calls appear only
// in the ExecutionTrace and not in the outer event stream.
func isNestedTraceStep(tr *trace.Trace, step trace.Step) bool {
	if step.ParentInvocationID != "" {
		return true
	}
	if tr != nil && tr.RootInvocationID != "" && step.InvocationID != "" && step.InvocationID != tr.RootInvocationID {
		return true
	}
	return strings.Contains(step.NodeID, "/")
}

// toolCallClosedForTrajectory reports whether one tool call has valid closure
// evidence for TrajectoryComplete. Calls observed on the outer event stream
// (or on root steps) always require an outer tool result event; nested
// TraceOnly calls from StreamInner=false sub-agents are closed when the trace
// recorded their result or error.
func toolCallClosedForTrajectory(rec *ToolCallRecord) bool {
	if rec == nil {
		return true
	}
	if rec.ResultObserved {
		return true
	}
	return rec.TraceOnly && rec.ResultObservedFromTrace
}

// Snapshot returns a stable copy of the collected evidence. Tool calls preserve
// their real arrival/execution order rather than sorting by CallID.
func (c *Collector) Snapshot() TraceSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	toolCalls := make([]ToolCallRecord, 0, len(c.toolCallOrder))
	for _, key := range c.toolCallOrder {
		if rec := c.toolCalls[key]; rec != nil {
			toolCalls = append(toolCalls, *rec)
		}
	}

	var (
		totalTokens model.Usage
		totalDurS   float64
		firstTTFT   int64
		ttftSeen    bool
		finalAnswer string
		finalAuthor string
		turns       = make([]TurnSnapshot, 0, len(c.turns))
	)
	for _, turn := range c.turns {
		u := pickTurnUsage(turn.eventTokens, turn.traceTokens)
		totalTokens.PromptTokens += u.PromptTokens
		totalTokens.CompletionTokens += u.CompletionTokens
		totalTokens.TotalTokens += u.TotalTokens
		totalTokens.PromptTokensDetails.CachedTokens += u.PromptTokensDetails.CachedTokens
		totalTokens.CompletionTokensDetails.ReasoningTokens += u.CompletionTokensDetails.ReasoningTokens
		totalDurS += turn.durationS

		var ttftMs int64
		turnTTFT := turn.ttftObserved && !turn.beforeModelAt.IsZero() && !turn.firstTokenAt.IsZero() &&
			!turn.firstTokenAt.Before(turn.beforeModelAt)
		if turnTTFT {
			ttftMs = turn.firstTokenAt.Sub(turn.beforeModelAt).Milliseconds()
			if !ttftSeen {
				firstTTFT = ttftMs
				ttftSeen = true
			}
		}
		turns = append(turns, TurnSnapshot{
			Index:        turn.index,
			Label:        turn.label,
			FinalAuthor:  turn.finalAuthor,
			FinalAnswer:  turn.finalAnswer,
			InputTokens:  u.PromptTokens,
			OutputTokens: u.CompletionTokens,
			TotalTokens:  u.TotalTokens,
			TTFTMs:       ttftMs,
			TTFTObserved: turnTTFT,
			RequestCount: turn.requestCount,
			TraceStatus:  turn.traceStatus,
			DurationS:    turn.durationS,
		})
	}
	// FinalAnswer strictly reflects the last turn; an empty final turn must
	// never inherit an earlier turn's answer.
	if len(turns) > 0 {
		last := turns[len(turns)-1]
		finalAnswer = last.FinalAnswer
		finalAuthor = last.FinalAuthor
	}

	reqTools := make([][]string, len(c.requestTools))
	for i, names := range c.requestTools {
		if names != nil {
			reqTools[i] = append([]string(nil), names...)
		}
	}

	for i := range toolCalls {
		toolCalls[i].ResultInRequest = RequestsContainToolResult(c.requests, toolCalls[i], "")
	}
	allObserved := true
	for i := range toolCalls {
		if !toolCallClosedForTrajectory(&toolCalls[i]) {
			allObserved = false
			break
		}
	}
	complete := c.traceRuns > 0 && c.trajectoryOK && c.orphanToolResults == 0 &&
		len(c.pendingToolCalls) == 0 && allObserved
	terminal := c.terminalLocked()
	runs := append([]RunSnapshot(nil), c.runs...)
	if c.segmentOpen {
		// A started run without a completion is still evidence: record it as
		// incomplete so a missing terminal event cannot pass multi-run checks.
		unfinishedTerminal := terminal
		if c.completionCount == c.segment.completions {
			unfinishedTerminal = TerminalIncomplete
		}
		runs = append(runs, RunSnapshot{
			Label:                c.label,
			RequestID:            c.runRequestID,
			Terminal:             unfinishedTerminal,
			RunOutcome:           c.runOutcome,
			CompletionCount:      c.completionCount - c.segment.completions,
			CompletionsWithError: c.completionsWithError - c.segment.completionErrs,
			ErrorMessages:        append([]string(nil), c.errorMessages[c.segment.errors:]...),
			Steps:                c.treeSteps - c.segment.steps,
			ToolCalls:            c.treeToolCalls - c.segment.toolCalls,
			Requests:             len(c.requests) - c.segment.requests,
			FinalAnswer:          finalAnswer,
			FinalAuthor:          finalAuthor,
			DurationS:            time.Since(c.segment.startedAt).Seconds(),
			TrajectoryComplete:   false,
		})
	}
	runs = c.attachCallerLocked(runs)
	callerEvents := c.collectCallerEventsLocked()
	callerDrainErr := c.callerDrainErrLocked()
	runOutcome := c.runOutcome
	if len(runs) > 0 {
		last := runs[len(runs)-1]
		terminal = last.Terminal
		runOutcome = last.RunOutcome
	}
	return TraceSnapshot{
		RootSteps:                  c.rootSteps,
		TreeSteps:                  c.treeSteps,
		RootToolCalls:              c.rootToolCalls,
		TreeToolCalls:              c.treeToolCalls,
		ToolCalls:                  toolCalls,
		Turns:                      turns,
		AuthorsSeen:                append([]string(nil), c.authors...),
		FinalAuthor:                finalAuthor,
		FinalAnswer:                finalAnswer,
		StructuredOutputSeen:       c.structuredOutputSeen,
		StructuredOutput:           c.structuredOutput,
		ResponseFormatSeen:         c.responseFormatSeen,
		RequestTools:               reqTools,
		GraphNodesExecuted:         append([]string(nil), c.graphNodes...),
		SkillsLoaded:               append([]string(nil), c.skills...),
		ToolSearchCalls:            append([]string(nil), c.toolSearchCalls...),
		ProjectedRequests:          append([]string(nil), c.projectedRequests...),
		ProjectedRequestsTruncated: c.projectedRequestsTruncated,
		Requests:                   append([]RequestRecord(nil), c.requests...),
		CallerEvents:               callerEvents,
		Terminal:                   terminal,
		RunOutcome:                 runOutcome,
		Stream:                     c.streamValue,
		StreamObserved:             c.streamObserved && !c.streamMixed,
		CallerDrainErr:             callerDrainErr,
		CompletionCount:            c.completionCount,
		CompletionsWithError:       c.completionsWithError,
		ErrorMessages:              append([]string(nil), c.errorMessages...),
		Runs:                       runs,
		TrajectoryComplete:         complete,
		InputTokens:                totalTokens.PromptTokens,
		OutputTokens:               totalTokens.CompletionTokens,
		CachedTokens:               totalTokens.PromptTokensDetails.CachedTokens,
		ReasoningTokens:            totalTokens.CompletionTokensDetails.ReasoningTokens,
		TotalTokens:                totalTokens.TotalTokens,
		TTFTMs:                     firstTTFT,
		TTFTObserved:               ttftSeen,
		InferenceDurationS:         totalDurS,
	}
}

// Consume reads the event channel and attaches the caller-side evidence to
// this collector's run. Prefer it over the package-level Consume in cases so
// future runs cannot forget to record what the caller observed.
func (c *Collector) Consume(events <-chan *event.Event) *Stream {
	return c.ConsumeContext(context.Background(), events)
}

// ConsumeContext is Consume bounded by ctx, so a channel that never closes
// cannot outlive the case timeout.
func (c *Collector) ConsumeContext(ctx context.Context, events <-chan *event.Event) *Stream {
	stream := ConsumeContext(ctx, events)
	c.AttachStream(stream)
	return stream
}

// AttachStream stores the caller-side evidence of one runner.Run. Snapshot
// binds streams to runs in attachment order and exposes the full event list on
// the case snapshot. Callers must attach each consumed stream exactly once.
func (c *Collector) AttachStream(stream *Stream) {
	if c == nil || stream == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attached = append(c.attached, stream)
}

func (c *Collector) attachCallerLocked(runs []RunSnapshot) []RunSnapshot {
	// Every Consume belongs to the run consumed at that point. Binding by
	// attachment order keeps an empty first stream attached to the first run
	// instead of letting it drift to the last run and be overwritten.
	for i, stream := range c.attached {
		summary := summarizeStream(stream)
		if i >= len(runs) {
			// A consumed stream without a run snapshot means the framework
			// started a run that never reached BeforeModel/OnEvent/AfterRun.
			// Surface it as an incomplete run instead of dropping the evidence.
			completions := 0
			if summary != nil {
				completions = summary.CompletionCount
			}
			runs = append(runs, RunSnapshot{
				Label:              "unbound-caller-stream",
				Terminal:           TerminalIncomplete,
				CompletionCount:    completions,
				TrajectoryComplete: false,
				Caller:             summary,
			})
			continue
		}
		runs[i].Caller = summary
	}
	return runs
}

func (c *Collector) collectCallerEventsLocked() []EventRecord {
	var out []EventRecord
	for _, stream := range c.attached {
		out = append(out, stream.Events...)
	}
	return out
}

func (c *Collector) callerDrainErrLocked() string {
	for _, stream := range c.attached {
		if stream != nil && stream.DrainErr != nil {
			return stream.DrainErr.Error()
		}
	}
	return ""
}

func summarizeStream(stream *Stream) *CallerSummary {
	if stream == nil {
		return nil
	}
	terminal := stream.Terminal()
	drainErr := ""
	if stream.DrainErr != nil {
		drainErr = stream.DrainErr.Error()
		if errors.Is(stream.DrainErr, context.DeadlineExceeded) {
			terminal = TerminalTimedOut
		} else if terminal == TerminalCompleted {
			terminal = TerminalIncomplete
		}
	}
	summary := &CallerSummary{
		EventCount:      len(stream.Events),
		CompletionCount: len(stream.Completions()),
		Terminal:        terminal,
		ErrorCount:      len(stream.Errors()),
		DrainErr:        drainErr,
	}
	if len(stream.Events) > 0 {
		summary.LastObject = stream.Events[len(stream.Events)-1].Object
	}
	return summary
}

// RequestsContainToolResult reports whether the invocation received a result
// for this call occurrence in a later request. A non-empty substr must appear
// in that result itself, even if an earlier call reused the same ID.
func RequestsContainToolResult(requests []RequestRecord, record ToolCallRecord, substr string) bool {
	if record.CallID == "" || record.CallOccurrence <= 0 {
		return false
	}
	want := record.CallOccurrence
	for _, req := range requests {
		if req.RunIndex != record.RunIndex || req.InvocationID != record.InvocationID || req.Truncated {
			continue
		}
		if record.TurnIndex != 0 && req.Turn != record.TurnIndex {
			continue
		}
		ordinal := 0
		var open []int
		for _, msg := range req.Messages {
			for _, call := range msg.ToolCalls {
				if call.ID != record.CallID {
					continue
				}
				ordinal++
				// The request that produced this call may already contain
				// its ID from earlier turns. Skip every such occurrence.
				if req.Index < record.CallRequest {
					want = max(want, ordinal+1)
					continue
				}
				open = append(open, ordinal)
			}
			if msg.Role != model.RoleTool || msg.ToolID != record.CallID {
				continue
			}
			if len(open) == 0 {
				continue
			}
			closed := open[len(open)-1]
			open = open[:len(open)-1]
			if closed == want && (record.Name == "" || msg.ToolName == "" || msg.ToolName == record.Name) &&
				strings.Contains(msg.Content, substr) {
				return true
			}
		}
	}
	return false
}

// terminalLocked derives the observed terminal state. Callers hold c.mu.
func (c *Collector) terminalLocked() Terminal {
	if c.completionCount == 0 {
		return TerminalIncomplete
	}
	switch c.runOutcome {
	case string(event.RunOutcomeStatusCancelled):
		return TerminalCanceled
	case string(event.RunOutcomeStatusTimedOut):
		return TerminalTimedOut
	}
	if c.completionsWithError > 0 {
		// A completion that itself carries an error is authoritative; a prior
		// assistant answer cannot turn it into a clean run.
		return TerminalError
	}
	if c.sawTerminalError && !c.recoveredAfterError {
		return TerminalError
	}
	return TerminalCompleted
}

func pickTurnUsage(eventUsage, traceUsage model.Usage) model.Usage {
	if traceUsage.TotalTokens >= eventUsage.TotalTokens && traceUsage.TotalTokens > 0 {
		return traceUsage
	}
	if eventUsage.TotalTokens > 0 {
		return eventUsage
	}
	return traceUsage
}

func isDecisionEvent(e *event.Event) bool {
	if e == nil || e.Response == nil || e.IsPartial || e.IsRunnerCompletion() ||
		e.IsToolResultResponse() || len(e.Choices) == 0 {
		return false
	}
	msg := e.Choices[0].Message
	role := msg.Role
	if role == "" {
		role = e.Choices[0].Delta.Role
	}
	if role != model.RoleAssistant {
		return false
	}
	// Tool-call responses are intentionally emitted with Done=false by the
	// OpenAI adapter (`Done: !hasToolCall`).
	if e.IsToolCallResponse() {
		return true
	}
	return e.Done && (e.IsValidContent() || e.StructuredOutput != nil || msg.ProviderData != nil)
}

func hasPayload(rsp *model.Response) bool {
	if rsp == nil {
		return false
	}
	if rsp.IsToolCallResponse() || rsp.IsToolResultResponse() {
		return true
	}
	for _, choice := range rsp.Choices {
		if model.HasPayload(choice.Message) || model.HasPayload(choice.Delta) {
			return true
		}
	}
	return false
}

func eventText(e *event.Event) string {
	if e == nil {
		return ""
	}
	for _, choice := range e.Choices {
		if strings.TrimSpace(choice.Message.Content) != "" {
			return strings.TrimSpace(choice.Message.Content)
		}
		if strings.TrimSpace(choice.Delta.Content) != "" {
			return strings.TrimSpace(choice.Delta.Content)
		}
	}
	if e.StructuredOutput != nil {
		if data, err := json.Marshal(e.StructuredOutput); err == nil {
			return string(data)
		}
	}
	return ""
}

func stringify(v any) string {
	if v == nil {
		return ""
	}
	switch value := v.(type) {
	case string:
		return value
	case []byte:
		return string(value)
	default:
		data, err := json.Marshal(value)
		if err == nil {
			return string(data)
		}
		return fmt.Sprint(value)
	}
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func sanitizeName(s string) string {
	if s == "" {
		return "case"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func isAssistantResponse(e *event.Event) bool {
	if e == nil || e.Response == nil || len(e.Choices) == 0 {
		return false
	}
	role := e.Choices[0].Message.Role
	if role == "" {
		role = e.Choices[0].Delta.Role
	}
	return role == model.RoleAssistant
}
