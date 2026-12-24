//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package contextusage records local input estimates for a single LLM step.
package contextusage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelcontext"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarytoken"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type contextKey struct{}

type key struct{ category, source, name string }

// Recorder belongs to the synchronous request builder. Only the flow that
// created it can finalize it. It never stores message text in a snapshot.
type Recorder struct {
	req          *model.Request
	counter      model.TokenCounter
	counts       map[key]int
	checkpoint   map[key]int
	result       agent.ContextWindowUsage
	usage        *model.Usage
	retry        atomic.Pointer[agent.ContextWindowUsage]
	usageAttempt *agent.ContextWindowUsage
	observe      func(context.Context, agent.ContextWindowUsage)
}

// Start attaches a recorder scoped to req, isolating nested invocations.
func Start(ctx context.Context, inv *agent.Invocation, req *model.Request) (context.Context, *Recorder) {
	if inv == nil {
		return ctx, nil
	}
	opts := &inv.RunOptions
	if opts.ContextWindowUsageCallback == nil {
		return ctx, nil
	}
	r := &Recorder{
		req: req, counts: make(map[key]int),
		counter: opts.ContextWindowTokenCounter, observe: opts.ContextWindowUsageCallback,
	}
	// The flow has already selected this step's model. Resolve once so all
	// sources and the final request use the same counter, even on rebuild.
	if r.counter == nil {
		r.counter = r.modelCounter(inv.Model)
	}
	if r.counter == nil {
		r.counter = summarytoken.Get()
	}
	r.result.InvocationID = inv.InvocationID
	r.result.CallID = uuid.NewString()
	r.result.AgentName = inv.AgentName
	return context.WithValue(ctx, contextKey{}, r), r
}

func (r *Recorder) modelCounter(m model.Model) model.TokenCounter {
	defer r.recoverEstimate()
	if provider, ok := m.(model.TokenCounterProvider); ok {
		return provider.TokenCounter()
	}
	return nil
}

// For returns the recorder only during construction of its own request.
func For(ctx context.Context, req *model.Request) *Recorder {
	if ctx != nil && req != nil {
		if r, _ := ctx.Value(contextKey{}).(*Recorder); r != nil && r.req == req {
			return r
		}
	}
	return nil
}

// Rebind carries the current request's recorder across a callback that
// replaced its context. The callback owns cancellation and all other values.
func Rebind(previous, next context.Context, req *model.Request) context.Context {
	r := For(previous, req)
	if r == nil || For(next, req) == r {
		return next
	}
	return context.WithValue(next, contextKey{}, r)
}

// Checkpoint saves the prefix before the history processor runs.
func (r *Recorder) Checkpoint() {
	if r == nil {
		return
	}
	r.checkpoint = maps.Clone(r.counts)
}

// Rebuild discards the old history when the flow commits to a rebuilt request.
func (r *Recorder) Rebuild(rebuilt *model.Request) {
	if r != nil && r.checkpoint != nil {
		// Hooks and the call-limit notice run once, outside history rebuild.
		for k, n := range r.counts {
			if k.category == "plugin" || k.source == "call_limit" {
				r.checkpoint[k] = n
			}
		}
		r.req = rebuilt
		r.counts, r.checkpoint = r.checkpoint, nil
	}
}

// Add records an actual write, after any deduplication.
func Add(ctx context.Context, req *model.Request, category, source, text string) {
	if r := For(ctx, req); r != nil && text != "" {
		r.counts[key{category, source, ""}] += r.count(ctx, model.NewSystemMessage(text))
	}
}

// Conversation records disjoint message ranges before synthetic user blocks
// are merged. Tool results replace their share of history rather than adding
// another estimate on top of the same messages.
func Conversation(ctx context.Context, req *model.Request, source string, msgs []model.Message) {
	For(ctx, req).RecordConversation(ctx, source, msgs, nil)
}

// RecordConversation separates current inputs from history without splitting
// the tool-call lookup across turns. A nil predicate uses source for all
// non-tool messages.
func (r *Recorder) RecordConversation(
	ctx context.Context, source string, msgs []model.Message, isCurrentInput func(int) bool,
) {
	if r == nil || len(msgs) == 0 {
		return
	}
	k := key{"conversation", source, ""}
	start := 0
	var calls map[string]string
	for i := range msgs {
		isTool := msgs[i].Role == model.RoleTool
		if !isTool && (isCurrentInput == nil || !isCurrentInput(i)) {
			continue
		}
		if start < i {
			r.counts[k] += r.countRange(ctx, msgs[start:i])
		}
		start = i + 1
		if !isTool {
			r.counts[key{"conversation", "current_input", ""}] += r.countRange(ctx, msgs[i:i+1])
			continue
		}
		name := toolResultName(msgs, msgs[i], &calls)
		r.counts[key{"conversation", "tool_result", name}] += r.count(ctx, msgs[i])
	}
	if start < len(msgs) {
		r.counts[k] += r.countRange(ctx, msgs[start:])
	}
}

// toolResultName resolves the bucket a tool result is charged to. Recording
// and replacement must share it, or a replaced result stays in its bucket.
// calls caches the ToolCall lookup across messages of the same list.
func toolResultName(msgs []model.Message, msg model.Message, calls *map[string]string) string {
	if msg.ToolName != "" || msg.ToolID == "" {
		return msg.ToolName
	}
	if *calls == nil {
		*calls = toolNames(msgs)
	}
	return (*calls)[msg.ToolID]
}

func toolNames(msgs []model.Message) map[string]string {
	names := make(map[string]string)
	for i := range msgs {
		for _, call := range msgs[i].ToolCalls {
			names[call.ID] = call.Function.Name
		}
	}
	return names
}

// Skill records one rendered skill section. An empty name denotes shared
// guidance or a custom renderer's opaque output.
func (r *Recorder) Skill(ctx context.Context, source, name, text string) {
	if text != "" {
		r.counts[key{"skills", source, name}] += r.count(ctx, model.NewSystemMessage(text))
	}
}

// SkillResult replaces a previously counted tool result with the loaded skill.
func SkillResult(ctx context.Context, req *model.Request, name string, old model.Message, text string) {
	if r := For(ctx, req); r != nil {
		var calls map[string]string
		k := key{"conversation", "tool_result", toolResultName(req.Messages, old, &calls)}
		if r.counts[k] > 0 {
			r.counts[k] = max(0, r.counts[k]-r.count(ctx, old))
		}
		old.Content = text
		r.counts[key{"skills", "skills_loaded", name}] += r.count(ctx, old)
	}
}

func (r *Recorder) count(ctx context.Context, m model.Message) int {
	defer r.recoverEstimate()
	n, err := r.counter.CountTokens(ctx, m)
	if err != nil || n < 0 {
		r.result.Incomplete = true
		return 0
	}
	return n
}

func (r *Recorder) countRange(ctx context.Context, msgs []model.Message) int {
	n, ok := r.measureMessages(ctx, msgs)
	if !ok {
		r.result.Incomplete = true
		return 0
	}
	return n
}

func (r *Recorder) measureMessages(ctx context.Context, msgs []model.Message) (tokens int, ok bool) {
	if len(msgs) == 0 {
		return 0, true
	}
	defer func() {
		if recover() != nil {
			tokens, ok = 0, false
		}
	}()
	n, err := r.counter.CountTokensRange(ctx, msgs, 0, len(msgs))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// CheckSanitized flags content changes after the original writes were counted.
func (r *Recorder) CheckSanitized(before, after []model.Message) {
	if r == nil {
		return
	}
	if len(before) != len(after) {
		r.result.Incomplete = true
		return
	}
	for i, msg := range before {
		if !model.MessagesEqual(msg, after[i]) {
			r.result.Incomplete = true
			return
		}
	}
}

// editMessage holds the original string only for the duration of a hook.
// A shallow copy of a Message would miss in-place edits to its nested fields.
type editMessage struct {
	role    model.Role
	content string
	details [sha256.Size]byte
}

func snapshotEdit(msg model.Message) (m editMessage, ok bool) {
	m = editMessage{role: msg.Role, content: msg.Content}
	if len(msg.ContentParts) == 0 && len(msg.ToolCalls) == 0 && msg.ProviderData == nil &&
		msg.ReasoningContent == "" && msg.ReasoningSignature == "" && msg.ToolName == "" && msg.ToolID == "" {
		return m, true
	}
	// Provider-specific tool fields may implement a custom JSON marshaler.
	// A failure to inspect them must not interrupt the model call.
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	msg.Content = ""
	raw, err := json.Marshal(msg)
	if err != nil {
		return m, false
	}
	m.details = sha256.Sum256(raw)
	return m, true
}

// preservesMessages accepts inserted messages and a prefix or suffix on
// existing text. The original messages must still occur in the same order.
func preservesMessages(before []editMessage, after []model.Message) bool {
	for _, msg := range after {
		if len(before) == 0 {
			return true
		}
		prev := before[0]
		if msg.Role != prev.role ||
			(!strings.HasPrefix(msg.Content, prev.content) && !strings.HasSuffix(msg.Content, prev.content)) {
			continue
		}
		if next, ok := snapshotEdit(msg); ok && next.details == prev.details {
			before = before[1:]
		}
	}
	return len(before) == 0
}

// BeforeEdit attributes net growth only when the original messages survive.
// A replacement can have a zero or positive delta and still lose attribution.
func (r *Recorder) BeforeEdit(ctx context.Context, name string) func() {
	if r == nil || r.req == nil {
		return func() {}
	}
	req := r.req
	before, ok := r.measureMessages(ctx, req.Messages)
	if !ok {
		r.result.Incomplete = true
		return func() {}
	}
	original := make([]editMessage, len(req.Messages))
	for i, msg := range req.Messages {
		original[i], ok = snapshotEdit(msg)
		if !ok {
			r.result.Incomplete = true
			return func() {}
		}
	}
	return func() {
		if r.req != req || !preservesMessages(original, req.Messages) {
			r.result.Incomplete = true
			return
		}
		after, ok := r.measureMessages(ctx, req.Messages)
		if !ok {
			r.result.Incomplete = true
			return
		}
		delta := after - before
		if delta < 0 {
			r.result.Incomplete = true
			return
		}
		if delta == 0 {
			return
		}
		source := "plugin"
		if name == "" {
			source = "callback"
		}
		r.counts[key{"plugin", source, name}] += delta
	}
}

func (r *Recorder) countTool(ctx context.Context, t tool.Tool, name string) int {
	defer r.recoverEstimate()
	var decl *tool.Declaration
	if t != nil {
		decl = t.Declaration()
	}
	if decl == nil {
		r.result.Incomplete = true
		return 0
	}
	n, err := modelrequest.CountToolDeclarationTokens(ctx, r.counter, name, decl)
	if err != nil || n < 0 {
		r.result.Incomplete = true
		return 0
	}
	source := string(tool.OriginOf(t))
	r.counts[key{"tools", source, name}] = n
	return n
}

// Prepare measures the final framework request after mutable callbacks.
// Count the whole message list independently of non-additive part estimates.
func (r *Recorder) Prepare(ctx context.Context, inv *agent.Invocation, m model.Model) {
	if r == nil {
		return
	}
	defer func() {
		r.req = nil
		r.counts = nil
		r.checkpoint = nil
	}()
	defer r.recoverEstimate()
	r.result.ModelName = m.Info().Name
	window, ok := agent.ModelContextWindowFromRunOptions(&inv.RunOptions)
	if !ok {
		window, ok = modelcontext.ResolveContextWindow(m)
	}
	if ok && window > 0 {
		r.result.ContextWindow = &window
	}
	r.estimate(ctx)
}

// PrepareRetry measures the wrapper's next request after its before-model
// hooks. A wrapper can run on another goroutine while the flow drains a stream.
// Publish an independent estimate without retaining the retry request.
func (r *Recorder) PrepareRetry(ctx context.Context, req *model.Request) {
	if r == nil || req == nil {
		return
	}
	attempt := &Recorder{counter: r.counter, req: req, counts: make(map[key]int)}
	attempt.result.ContextWindow = r.result.ContextWindow
	// The wrapper can replace any message. Only tool declarations can still
	// be attributed without replaying the original request processors.
	attempt.estimate(ctx)
	result := attempt.result
	result.Incomplete = true
	r.retry.Store(&result)
}

func (r *Recorder) estimate(ctx context.Context) {
	defer r.recoverEstimate()
	incomplete := r.result.Incomplete
	r.result.Incomplete = false
	total := r.countRange(ctx, r.req.Messages)
	names := make([]string, 0, len(r.req.Tools))
	for name := range r.req.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		total += r.countTool(ctx, r.req.Tools[name], name)
	}
	if !r.result.Incomplete {
		r.result.EstimatedTotal = &total
	}
	r.result.Incomplete = r.result.Incomplete || incomplete
	for k, n := range r.counts {
		if n <= 0 {
			continue
		}
		r.result.Segments = append(r.result.Segments, agent.ContextSegment{
			Category: k.category, Source: k.source, Name: k.name, EstimatedTokens: n, WindowRatio: r.ratio(n),
		})
	}
	segments := r.result.Segments
	sort.Slice(segments, func(i, j int) bool {
		a, b := segments[i], segments[j]
		if a.Category != b.Category {
			return a.Category < b.Category
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.Name < b.Name
	})
}

func (r *Recorder) recoverEstimate() {
	if recover() != nil {
		r.result.Incomplete = true
	}
}

func (r *Recorder) ratio(n int) *float64 {
	if r.result.ContextWindow == nil {
		return nil
	}
	v := float64(n) / float64(*r.result.ContextWindow)
	return &v
}

// Tailored marks provider-side changes without guessing which source was cut.
func (r *Recorder) Tailored() {
	if r != nil {
		r.result.Tailored = true
	}
}

// ObserveUsage keeps the last complete input count. Some streams finish with
// an extra timing-only or output-only usage frame. Negative input counts
// mark the snapshot incomplete and leave the previous valid count intact.
func (r *Recorder) ObserveUsage(u *model.Usage) {
	d := u.PromptTokensDetails
	if u.PromptTokens < 0 || d.CacheReadTokens < 0 || d.CachedTokens < 0 || d.CacheCreationTokens < 0 {
		r.result.Incomplete = true
		return
	}
	if u.PromptTokens > 0 || d.CacheReadTokens > 0 || d.CachedTokens > 0 || d.CacheCreationTokens > 0 {
		r.usage = u
		r.usageAttempt = r.retry.Load()
	}
}

// Finish publishes one snapshot, even if the provider omitted usage.
func (r *Recorder) Finish(ctx context.Context) {
	attempt := r.retry.Load()
	if attempt != nil {
		r.result.EstimatedTotal = attempt.EstimatedTotal
		r.result.Segments = attempt.Segments
		r.result.Incomplete = attempt.Incomplete
	}
	if r.usage != nil && r.usageAttempt == attempt {
		r.applyUsage(*r.usage)
	}
	used := r.result.InputTokens
	if used == nil {
		used = r.result.EstimatedTotal
	} else if r.result.EstimatedTotal != nil {
		delta := *used - *r.result.EstimatedTotal
		r.result.InputTokenDelta = &delta
	}
	if used != nil {
		r.result.WindowRatio = r.ratio(*used)
	}
	defer func() {
		if recover() != nil {
			log.WarnContext(ctx, "context window observer panicked")
		}
	}()
	r.observe(ctx, r.result)
}

func (r *Recorder) applyUsage(u model.Usage) {
	d := u.PromptTokensDetails
	read := d.CacheReadTokens
	if read == 0 {
		read = d.CachedTokens
	}
	if read > 0 || d.CacheCreationTokens > 0 {
		r.result.CacheReadTokens = &read
	}
	r.result.PromptTokens = &u.PromptTokens
	n := u.PromptTokens
	if read > 0 || d.CacheCreationTokens > 0 {
		switch u.PromptCacheAccounting {
		case model.PromptCacheAccountingExclusive:
			n += read + d.CacheCreationTokens
		case model.PromptCacheAccountingInclusive:
			if n < read+d.CacheCreationTokens {
				r.result.Incomplete = true
				return
			}
		default:
			r.result.Incomplete = true
			return
		}
	}
	r.result.InputTokens = &n
}
