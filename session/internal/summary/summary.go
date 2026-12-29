//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package summary provides internal session summary functionality.
package summary

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarytrigger"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	isummarycontext "trpc.group/trpc-go/trpc-agent-go/session/internal/summarycontext"
	isummaryscope "trpc.group/trpc-go/trpc-agent-go/session/internal/summaryscope"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

// authorSystem is the system author.
const authorSystem = "system"

// computeDeltaSince returns events that occurred strictly after the given time
// and match the filterKey, along with the latest event timestamp among the
// returned events. When since is zero, all events are considered. When filterKey
// is empty, all events are considered.
func computeDeltaSince(sess *session.Session, since time.Time, filterKey string) ([]event.Event, time.Time) {
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	out := make([]event.Event, 0, len(sess.Events))
	var latest time.Time
	for _, e := range sess.Events {
		// Apply time filter
		if !since.IsZero() && !e.Timestamp.After(since) {
			continue
		}
		// Apply filterKey filter
		if filterKey != "" && !e.Filter(filterKey) {
			continue
		}
		out = append(out, e)
		if e.Timestamp.After(latest) {
			latest = e.Timestamp
		}
	}
	return out, latest
}

// computeDeltaAfterBoundary returns events after the structural summary
// boundary. Exact boundaries use event order, while legacy timestamp-only
// boundaries keep same-timestamp events to avoid dropping uncovered history.
// The last result reports whether the previous summary covered the request
// snapshot, so the entire delta is newer than the model's input.
func computeDeltaAfterBoundary(
	sess *session.Session,
	boundary *session.SummaryBoundary,
	filterKey string,
	snapshot summaryview.Boundary,
) ([]event.Event, *session.SummaryBoundary, bool) {
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()

	startIndex, requestCovered := deltaStartIndex(sess.Events, boundary, snapshot)
	out := make([]event.Event, 0, len(sess.Events))
	var latest *session.SummaryBoundary
	for i, e := range sess.Events {
		if !eventAfterBoundaryIndex(i, e, startIndex, boundary) {
			continue
		}
		if filterKey != "" && !e.Filter(filterKey) {
			continue
		}
		out = append(out, e)
		latest = laterBoundary(filterKey, latest, e)
	}
	return out, latest, boundary != nil && boundary.FilterKey == filterKey && requestCovered
}

// Check the request marker before discarding the covered prefix. Event IDs
// alone still locate the delta, but both timestamps must match to prove order.
func deltaStartIndex(
	events []event.Event,
	boundary *session.SummaryBoundary,
	snapshot summaryview.Boundary,
) (int, bool) {
	if boundary == nil || boundary.LastEventID == "" {
		return -1, false
	}
	foundSnapshot := false
	for i := range events {
		e := &events[i]
		if matchesSnapshot(e, snapshot) {
			foundSnapshot = true
		}
		if e.ID == boundary.LastEventID {
			return i + 1, foundSnapshot && e.Timestamp.Equal(boundary.CutoffAt)
		}
	}
	return -1, false
}

func matchesSnapshot(e *event.Event, snapshot summaryview.Boundary) bool {
	return snapshot.EventID != "" && e.ID == snapshot.EventID && e.Timestamp.Equal(snapshot.Timestamp)
}

func eventAfterBoundaryIndex(
	index int,
	evt event.Event,
	startIndex int,
	boundary *session.SummaryBoundary,
) bool {
	if startIndex >= 0 {
		return index >= startIndex
	}
	if boundary == nil {
		return true
	}
	cutoff := boundary.CutoffTime()
	if cutoff.IsZero() {
		return true
	}
	return !evt.Timestamp.Before(cutoff)
}

func laterBoundary(
	filterKey string,
	current *session.SummaryBoundary,
	evt event.Event,
) *session.SummaryBoundary {
	if current != nil && evt.Timestamp.Before(current.CutoffAt) {
		return current
	}
	return session.NewSummaryBoundaryWithEventID(
		filterKey,
		evt.Timestamp,
		evt.ID,
	)
}

// prependPrevSummary returns a new slice that prepends the previous summary as
// a synthetic system event when prevSummary is non-empty, followed by delta.
func prependPrevSummary(prevSummary string, delta []event.Event, now time.Time) []event.Event {
	if prevSummary == "" {
		return delta
	}
	out := make([]event.Event, 0, len(delta)+1)
	out = append(out, event.Event{
		Author:    authorSystem,
		Response:  &model.Response{Choices: []model.Choice{{Message: model.Message{Content: prevSummary}}}},
		Timestamp: now,
	})
	out = append(out, delta...)
	return out
}

// buildFilterSession builds a temporary session containing filterKey events.
// When filterKey=="", it represents the full-session input.
func buildFilterSession(base *session.Session, filterKey string, evs []event.Event) *session.Session {
	tmp := &session.Session{
		ID:        base.ID + ":" + filterKey,
		AppName:   base.AppName,
		UserID:    base.UserID,
		State:     nil,
		Events:    evs,
		UpdatedAt: time.Now(),
		CreatedAt: base.CreatedAt,
	}
	isummaryscope.SetScopeFilterKey(tmp, filterKey)
	return tmp
}

// SummarizeSession performs per-filterKey delta summarization using the given
// summarizer and writes results to base.Summaries.
//   - When filterKey is non-empty, summarizes only that filter's events.
//   - When filterKey is empty, summarizes all events as a single full-session summary.
//   - When summary exists with zero UpdatedAt (copied via copySummaryToKey), returns
//     updated=true to trigger persistence without LLM call, and sets proper UpdatedAt.
func SummarizeSession(
	ctx context.Context,
	m summary.SessionSummarizer,
	base *session.Session,
	filterKey string,
	force bool,
) (updated bool, err error) {
	if base == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defer func() {
		if updated {
			recordSummaryMaterialized(ctx, filterKey)
		}
	}()
	unlock, err := lockSessionSummary(ctx, base, filterKey)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}

	prev := readPreviousSummary(base, filterKey)
	if prev.needsPersistOnly {
		if summaryview.IsPreTailoring(ctx) {
			return false, nil
		}
		persistCopiedSummary(base, filterKey)
		recordSummaryCopied(ctx)
		return true, nil
	}
	if m == nil {
		return false, nil
	}

	input, ok := buildSummaryInput(ctx, m, base, filterKey, force, prev)
	if !ok {
		return false, nil
	}
	// Default the observation to unknown for the summary call itself. The
	// built-in summarizer republishes precise counts while it selects its
	// input, so anything left here means this call did not publish a built-in
	// event selection.
	isummarycontext.RecordEventSelection(ctx, isummarycontext.UnknownSelection(
		isummarycontext.SourceCustom,
		isummarycontext.ReasonCustom,
	))
	text, err := m.Summarize(input.ctx, input.session)
	if err != nil {
		return false, fmt.Errorf("summarize session %s failed: %w", base.ID, err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if text == "" {
		return false, nil
	}

	if summaryview.IsPreTailoring(ctx) {
		// This path must know which exact prefix reached the summary model.
		// Legacy/custom boundary fallback is unsafe for starting another segment.
		confirmed := readLastIncludedBoundary(input.session, filterKey)
		view, ok := summaryview.FromContext(ctx)
		if ok && preTailoringBoundaryIndex(view, confirmed) >= 0 &&
			writePreTailoringSummary(ctx, base, filterKey, prev, input.result(base.ID, text, confirmed, prev)) {
			return true, nil
		}
		recordSummarySkip(ctx, outcomeNoDelta)
		return false, nil
	}
	boundary := selectSummaryBoundary(
		input.session,
		filterKey,
		prev.boundary,
		input.latestBoundary,
		input.hasDelta,
	)
	writeSummary(base, filterKey, input.result(base.ID, text, boundary, prev))
	return true, nil
}

type previousSummary struct {
	videoRefs        []session.VideoReference
	text             string
	boundary         *session.SummaryBoundary
	needsPersistOnly bool
}

type summaryInput struct {
	session        *session.Session
	ctx            context.Context
	latestBoundary *session.SummaryBoundary
	hasDelta       bool
	requestCovered bool
}

// readPreviousSummary returns the current summary state for filterKey.
func readPreviousSummary(base *session.Session, filterKey string) previousSummary {
	var prev previousSummary
	base.SummariesMu.RLock()
	defer base.SummariesMu.RUnlock()
	if base.Summaries == nil {
		return prev
	}
	s := base.Summaries[filterKey]
	if s == nil {
		return prev
	}
	prev.text = s.Summary
	prev.videoRefs = slices.Clone(s.VideoRefs)
	prev.boundary = s.CutoffBoundary()
	// Zero UpdatedAt indicates summary was copied and needs persistence.
	prev.needsPersistOnly = prev.text != "" && s.UpdatedAt.IsZero()
	return prev
}

// persistCopiedSummary marks a copied in-memory summary as persisted-ready.
func persistCopiedSummary(base *session.Session, filterKey string) {
	summary := readSummaryClone(base, filterKey)
	if summary == nil {
		return
	}
	boundary := summary.CutoffBoundary()
	updatedAt := time.Time{}
	if boundary != nil {
		updatedAt = boundary.CutoffTime()
	}
	if updatedAt.IsZero() {
		_, latestTs := computeDeltaSince(base, time.Time{}, filterKey)
		updatedAt = latestTs
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	if boundary == nil {
		boundary = session.NewSummaryBoundary(filterKey, updatedAt)
	} else {
		boundary.FilterKey = filterKey
		if boundary.CutoffAt.IsZero() {
			boundary.CutoffAt = updatedAt.UTC()
		}
	}
	base.SummariesMu.Lock()
	defer base.SummariesMu.Unlock()
	if base.Summaries != nil && base.Summaries[filterKey] != nil {
		base.Summaries[filterKey].UpdatedAt = updatedAt.UTC()
		base.Summaries[filterKey].Boundary = boundary
	}
}

func readSummaryClone(base *session.Session, filterKey string) *session.Summary {
	if base == nil {
		return nil
	}
	base.SummariesMu.RLock()
	defer base.SummariesMu.RUnlock()
	if base.Summaries == nil {
		return nil
	}
	return base.Summaries[filterKey].Clone()
}

// buildSummaryInput prepares the temporary session used for summary generation.
func buildSummaryInput(
	ctx context.Context,
	m summary.SessionSummarizer,
	base *session.Session,
	filterKey string,
	force bool,
	prev previousSummary,
) (summaryInput, bool) {
	history := base
	if summaryview.IsPreTailoring(ctx) {
		view, ok := summaryview.FromContext(ctx)
		if !ok || !view.Bound || view.SessionID != base.ID || view.FilterKey != filterKey || view.PreviousSummary != prev.text {
			recordSummarySkip(ctx, outcomeNoDelta)
			return summaryInput{}, false
		}
		// Never expose the raw live-session history to custom summarizers or
		// hooks in this path. Use only the already authorized effective events.
		history = &session.Session{Events: view.Events()}
	}
	snapshot := summaryview.VideoScope(ctx, base.ID, filterKey).Through
	delta, latestBoundary, requestCovered := computeDeltaAfterBoundary(history, prev.boundary, filterKey, snapshot)
	if (!force || summaryview.IsPreTailoring(ctx)) && len(delta) == 0 {
		recordSummarySkip(ctx, outcomeNoDelta)
		return summaryInput{}, false
	}
	input := prependPrevSummary(prev.text, delta, time.Now())
	tmp := buildFilterSession(base, filterKey, input)
	report, ok := summary.ReportFromContext(ctx)
	reportCtx := ctx
	if !ok {
		report = &summary.Report{}
		reportCtx = summary.ContextWithReport(ctx, report)
	}
	reportCtx = isummarycontext.WithPreviousSummary(reportCtx, prev.text)
	if !shouldGenerateSummary(
		reportCtx,
		m,
		base,
		tmp,
		input,
		filterKey,
		force,
		prev.boundary,
		report,
	) {
		return summaryInput{}, false
	}
	return summaryInput{
		session:        tmp,
		ctx:            reportCtx,
		latestBoundary: latestBoundary,
		hasDelta:       len(delta) > 0,
		requestCovered: requestCovered,
	}, true
}

// shouldGenerateSummary runs configured summary checks for the prepared input.
func shouldGenerateSummary(
	ctx context.Context,
	m summary.SessionSummarizer,
	base *session.Session,
	tmp *session.Session,
	input []event.Event,
	filterKey string,
	force bool,
	previousBoundary *session.SummaryBoundary,
	report *summary.Report,
) bool {
	if force {
		if shouldSkipBranchForkFullSessionCascade(ctx, m, tmp, filterKey) {
			recordSummarySkip(ctx, outcomeCascadeSuppressed)
			return false
		}
		trigger := summary.Trigger{
			Fired:     true,
			Name:      "force",
			Metric:    "custom",
			FilterKey: reportFilterKey(ctx, filterKey),
		}
		if report != nil {
			report.Trigger = trigger
		}
		recordPublishedTrigger(ctx, true, trigger)
		return true
	}
	checkTmp := tmp
	if filterKey == session.SummaryFilterKeyAllContents {
		if triggerFilterKey := summaryTriggerFilterKeyFromContext(ctx); triggerFilterKey != "" {
			if shouldSkipBranchForkFullSessionCascade(ctx, m, tmp, filterKey) {
				recordSummarySkip(ctx, outcomeCascadeSuppressed)
				return false
			}
			checkTmp = buildFilterSession(base, triggerFilterKey, input)
		}
	}
	attachRequestGapObservation(ctx, base, checkTmp, previousBoundary)
	fired := ShouldSummarize(ctx, m, checkTmp)
	recordAttemptGate(ctx, fired)
	return fired
}

func attachRequestGapObservation(
	ctx context.Context,
	base *session.Session,
	checkSess *session.Session,
	previousBoundary *session.SummaryBoundary,
) {
	start, ok := summarytrigger.RequestStartFromContext(ctx)
	if !ok {
		return
	}
	filterKey := isummaryscope.GetScopeFilterKey(checkSess)
	observation := summarytrigger.ObserveRequestGap(
		base,
		start,
		filterKey,
	)
	if previousBoundary != nil {
		cutoff := previousBoundary.CutoffTime()
		if !cutoff.IsZero() && !cutoff.Before(start.StartedAt) {
			observation.Available = false
			observation.Elapsed = 0
		}
	}
	summarytrigger.SetObservation(checkSess, observation)
}

// shouldSkipBranchForkFullSessionCascade suppresses only the full-session target
// that is explicitly marked as a branch cascade. This also applies to force=true:
// force should not turn a branch fork request into a full-session summary.
func shouldSkipBranchForkFullSessionCascade(
	ctx context.Context,
	m summary.SessionSummarizer,
	tmp *session.Session,
	filterKey string,
) bool {
	if !skipBranchForkFullSessionCascadeFromContext(ctx) {
		return false
	}
	if filterKey != session.SummaryFilterKeyAllContents {
		return false
	}
	if summaryTriggerFilterKeyFromContext(ctx) == "" {
		return false
	}
	if _, ok := summary.CacheSafeForkRequestFromContext(ctx); !ok {
		return false
	}
	return cacheSafeForkingEnabled(ctx, m, tmp)
}

type cacheSafeForkingResolver interface {
	CacheSafeForkingEnabled(context.Context, *session.Session) bool
}

func cacheSafeForkingEnabled(
	ctx context.Context,
	m summary.SessionSummarizer,
	sess *session.Session,
) bool {
	if m == nil {
		return false
	}
	if resolver, ok := m.(cacheSafeForkingResolver); ok {
		return resolver.CacheSafeForkingEnabled(ctx, sess)
	}
	metadata := m.Metadata()
	enabled, _ := metadata["cache_safe_forking"].(bool)
	return enabled
}

func reportFilterKey(ctx context.Context, filterKey string) string {
	if filterKey != session.SummaryFilterKeyAllContents {
		return filterKey
	}
	if triggerFilterKey := summaryTriggerFilterKeyFromContext(ctx); triggerFilterKey != "" {
		return triggerFilterKey
	}
	return filterKey
}

// Avoid replacing a different summary if it changed while the async model
// call was in flight. Backend persistence additionally guards its cutoff.
func writePreTailoringSummary(
	ctx context.Context, base *session.Session, filter string,
	prev previousSummary, next *session.Summary,
) bool {
	boundary := next.Boundary
	if boundary == nil || boundary.LastEventID == "" || boundary.CutoffAt.IsZero() {
		return false
	}
	if old := prev.boundary; old != nil && !boundary.CutoffAt.After(old.CutoffAt) {
		attempt := preTailoringAttemptFromContext(ctx)
		if attempt == nil || attempt.follows == nil || !attempt.follows(old, boundary) {
			return false
		}
	}
	base.SummariesMu.Lock()
	defer base.SummariesMu.Unlock()
	current := base.Summaries[filter]
	if (current == nil && (prev.text != "" || prev.boundary != nil)) ||
		(current != nil && (current.Summary != prev.text || !slices.Equal(current.VideoRefs, prev.videoRefs) ||
			!reflect.DeepEqual(current.CutoffBoundary(), prev.boundary))) {
		return false
	}
	if base.Summaries == nil {
		base.Summaries = make(map[string]*session.Summary)
	}
	base.Summaries[filter] = next
	return true
}

// writeSummary stores the generated summary under filterKey.
func writeSummary(base *session.Session, filterKey string, next *session.Summary) {
	base.SummariesMu.Lock()
	defer base.SummariesMu.Unlock()
	if base.Summaries == nil {
		base.Summaries = make(map[string]*session.Summary)
	}
	base.Summaries[filterKey] = next
}

func selectSummaryBoundary(
	tmp *session.Session,
	filterKey string,
	prevBoundary *session.SummaryBoundary,
	latestBoundary *session.SummaryBoundary,
	hasDelta bool,
) *session.SummaryBoundary {
	boundary := prevBoundary.Clone()
	if boundary == nil {
		boundary = session.NewSummaryBoundary(filterKey, time.Time{})
	}
	boundary.FilterKey = filterKey
	if !hasDelta || latestBoundary == nil || latestBoundary.CutoffTime().IsZero() {
		return boundary
	}

	if recorded := readLastIncludedBoundary(tmp, filterKey); recorded != nil {
		return recorded
	}
	latest := latestBoundary.Clone()
	latest.FilterKey = filterKey
	return latest
}

type summaryTriggerFilterKeyContextKey struct{}
type skipBranchForkFullSessionCascadeContextKey struct{}
type summaryMaterializationObserverContextKey struct{}

type summaryMaterializationObserver struct {
	filterKey string
	observed  atomic.Bool
}

// contextWithSummaryMaterializationObserver returns a request-scoped observer
// that only SummarizeSession calls using the derived context can satisfy.
func contextWithSummaryMaterializationObserver(
	ctx context.Context,
	filterKey string,
) (context.Context, *summaryMaterializationObserver) {
	if ctx == nil {
		ctx = context.Background()
	}
	observer := &summaryMaterializationObserver{filterKey: filterKey}
	return context.WithValue(
		ctx,
		summaryMaterializationObserverContextKey{},
		observer,
	), observer
}

// recordSummaryMaterialized attributes a successful summary update to the
// observer attached to this exact call context.
func recordSummaryMaterialized(ctx context.Context, filterKey string) {
	if ctx == nil {
		return
	}
	observer, _ := ctx.Value(
		summaryMaterializationObserverContextKey{},
	).(*summaryMaterializationObserver)
	if observer == nil || observer.filterKey != filterKey {
		return
	}
	observer.observed.Store(true)
}

func (o *summaryMaterializationObserver) didMaterialize() bool {
	return o != nil && o.observed.Load()
}

// summaryLockKey identifies the summary scope that must be serialized.
type summaryLockKey struct {
	appName   string
	userID    string
	sessionID string
	filterKey string
}

// summaryLock is a cancelable binary semaphore with reference counting.
type summaryLock struct {
	ch   chan struct{}
	refs int
}

// summaryLockGroup stores in-flight summary locks keyed by session scope.
type summaryLockGroup struct {
	mu    sync.Mutex
	locks map[summaryLockKey]*summaryLock
}

// sessionSummaryLocks prevents duplicate concurrent summaries in this process.
var sessionSummaryLocks summaryLockGroup

// lock acquires the keyed summary semaphore or returns when ctx is canceled.
func (g *summaryLockGroup) lock(ctx context.Context, key summaryLockKey) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.locks == nil {
		g.locks = make(map[summaryLockKey]*summaryLock)
	}
	l := g.locks[key]
	if l == nil {
		l = &summaryLock{ch: make(chan struct{}, 1)}
		l.ch <- struct{}{}
		g.locks[key] = l
	}
	l.refs++
	g.mu.Unlock()

	select {
	case <-l.ch:
	case <-ctx.Done():
		g.release(key, l)
		return nil, ctx.Err()
	}
	return func() {
		select {
		case l.ch <- struct{}{}:
		default:
		}
		g.release(key, l)
	}, nil
}

// release drops one reference and removes the lock after the last waiter exits.
func (g *summaryLockGroup) release(key summaryLockKey, l *summaryLock) {
	g.mu.Lock()
	defer g.mu.Unlock()
	l.refs--
	if l.refs == 0 && g.locks[key] == l {
		delete(g.locks, key)
	}
}

// lockSessionSummary serializes summary generation for a session/filter pair.
func lockSessionSummary(ctx context.Context, sess *session.Session, filterKey string) (func(), error) {
	if sess == nil {
		return func() {}, nil
	}
	return sessionSummaryLocks.lock(ctx, summaryLockKey{
		appName:   sess.AppName,
		userID:    sess.UserID,
		sessionID: sess.ID,
		filterKey: filterKey,
	})
}

func contextWithSummaryTriggerFilterKey(ctx context.Context, filterKey string) context.Context {
	if filterKey == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, summaryTriggerFilterKeyContextKey{}, filterKey)
}

func contextWithSkipBranchForkFullSessionCascade(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, skipBranchForkFullSessionCascadeContextKey{}, true)
}

func summaryTriggerFilterKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	filterKey, _ := ctx.Value(summaryTriggerFilterKeyContextKey{}).(string)
	return filterKey
}

func skipBranchForkFullSessionCascadeFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	skip, _ := ctx.Value(skipBranchForkFullSessionCascadeContextKey{}).(bool)
	return skip
}

func readLastIncludedBoundary(
	tmp *session.Session,
	filterKey string,
) *session.SummaryBoundary {
	if tmp == nil {
		return nil
	}
	raw, ok := tmp.GetState(session.SummaryLastIncludedTimestampStateKey)
	if !ok || len(raw) == 0 {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, string(raw))
	if err != nil {
		return nil
	}
	eventID := ""
	if rawID, ok := tmp.GetState(session.SummaryLastIncludedEventIDStateKey); ok {
		eventID = string(rawID)
	}
	return session.NewSummaryBoundaryWithEventID(filterKey, parsed, eventID)
}

// meetsTimeCriteria checks if a summary meets the minimum time requirement.
// Returns true if sum is non-nil and either minTime is zero or sum.UpdatedAt >= minTime.
func meetsTimeCriteria(sum *session.Summary, minTime time.Time) bool {
	if sum == nil {
		return false
	}
	if minTime.IsZero() {
		return true
	}
	return !sum.UpdatedAt.Before(minTime)
}

// PickSummaryText picks a non-empty summary string with preference for the
// specified filterKey. Falls back to all-contents key and then any available summary.
// When filterKey is empty (SummaryFilterKeyAllContents), prefers the full-session summary.
// When minTime is non-zero, only returns summaries with UpdatedAt >= minTime.
func PickSummaryText(
	summaries map[string]*session.Summary,
	filterKey string,
	minTime time.Time,
) (string, bool) {
	if summaries == nil {
		return "", false
	}
	// First, try to get the requested filter key summary.
	if sum, ok := summaries[filterKey]; ok && meetsTimeCriteria(sum, minTime) && sum.Summary != "" {
		return sum.Summary, true
	}
	// Fallback: if requesting a specific filter key but not found, try full-session summary.
	if filterKey != session.SummaryFilterKeyAllContents {
		if sum, ok := summaries[session.SummaryFilterKeyAllContents]; ok && meetsTimeCriteria(sum, minTime) && sum.Summary != "" {
			return sum.Summary, true
		}
	}
	return "", false
}

func contextWithIsolatedReport(ctx context.Context) context.Context {
	report, ok := summary.ReportFromContext(ctx)
	if !ok {
		return ctx
	}
	// Cascade targets keep per-target report writes isolated. The cloned
	// report is emitted through that target's hook and is not merged back to the
	// caller-attached root report.
	cloned := report.Clone()
	return summary.ContextWithReport(ctx, &cloned)
}

func contextForSummaryTarget(
	ctx context.Context,
	triggerFilterKey string,
	targetFilterKey string,
) context.Context {
	if targetFilterKey != session.SummaryFilterKeyAllContents ||
		triggerFilterKey == session.SummaryFilterKeyAllContents {
		return ctx
	}
	return contextWithSummaryTriggerFilterKey(ctx, triggerFilterKey)
}

// contextForCascadeTarget prepares ctx for one cascade target. Full-session
// targets that were triggered by a branch keep the trigger filter key so the
// token gate can reuse the model-visible view, and they opt into skipping a
// second LLM call when cache-safe forking is active.
func contextForCascadeTarget(
	ctx context.Context,
	triggerFilterKey string,
	targetFilterKey string,
) context.Context {
	ctx = contextForSummaryTarget(ctx, triggerFilterKey, targetFilterKey)
	if targetFilterKey == session.SummaryFilterKeyAllContents &&
		triggerFilterKey != session.SummaryFilterKeyAllContents {
		ctx = contextWithSkipBranchForkFullSessionCascade(ctx)
	}
	return ctx
}

// GetSummaryTextFromSession attempts to retrieve summary text from the session's
// in-memory summaries using the specified filter key. It parses the provided options
// and applies the summary selection logic. Filters out summaries with UpdatedAt before sess.CreatedAt.
func GetSummaryTextFromSession(sess *session.Session, opts ...session.SummaryOption) (string, bool) {
	if sess == nil {
		return "", false
	}

	// Parse options.
	options := &session.SummaryOptions{
		FilterKey: session.SummaryFilterKeyAllContents, // Default to full session.
	}
	for _, opt := range opts {
		opt(options)
	}

	// Prefer local in-memory session summaries when available.
	sess.SummariesMu.RLock()
	defer sess.SummariesMu.RUnlock()
	if len(sess.Summaries) > 0 {
		return PickSummaryText(sess.Summaries, options.FilterKey, sess.CreatedAt)
	}

	return "", false
}

// GetFilterKeyFromOptions extracts the filter key from the provided summary options.
// Returns SummaryFilterKeyAllContents if no options are provided.
func GetFilterKeyFromOptions(opts ...session.SummaryOption) string {
	options := &session.SummaryOptions{
		FilterKey: session.SummaryFilterKeyAllContents, // Default to full session.
	}
	for _, opt := range opts {
		opt(options)
	}
	return options.FilterKey
}

// isSingleFilterKey checks if all events in the session match the target filterKey.
// Returns true if all events match, meaning the filterKey summary would be identical
// to the full-session summary, allowing us to skip duplicate LLM calls.
func isSingleFilterKey(sess *session.Session, targetKey string) bool {
	if sess == nil || targetKey == "" {
		return false
	}
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	for _, e := range sess.Events {
		if !e.Filter(targetKey) {
			return false
		}
	}
	return true
}

// copySummaryToKey copies a summary from srcKey to dstKey within the session.
// This avoids duplicate LLM calls when the summaries would be identical.
// Sets UpdatedAt to zero to mark the summary as needing persistence and reports
// whether a source summary was available to copy.
func copySummaryToKey(sess *session.Session, srcKey, dstKey string) bool {
	if sess == nil {
		return false
	}
	sess.SummariesMu.Lock()
	defer sess.SummariesMu.Unlock()
	if sess.Summaries == nil {
		return false
	}
	src, ok := sess.Summaries[srcKey]
	if !ok || src == nil {
		return false
	}
	copied := src.Clone()
	if boundary := copied.CutoffBoundary(); boundary != nil {
		boundary.FilterKey = dstKey
		copied.Boundary = boundary
	}
	// Use zero UpdatedAt to mark as needing persistence.
	// SummarizeSession will detect this and return updated=true.
	copied.UpdatedAt = time.Time{}
	if len(copied.Topics) == 0 {
		copied.Topics = nil
	}
	sess.Summaries[dstKey] = copied
	return true
}

// CreateSessionSummaryWithCascade creates one or more session summaries for the
// specified filterKey according to the dispatch policy.
//
// The createSummaryFunc should create a summary for the given filterKey, pass
// its received context through to SummarizeSession, and return an error if it
// fails. Preserving the context lets this helper attribute materialization to
// the exact branch attempt. When the policy selects both the branch key and the
// full-session key and all events match the branch, the helper generates only
// one summary and copies it to both keys to avoid duplicate LLM calls. The
// copied summary is then persisted via createSummaryFunc which detects the
// existing in-memory summary and triggers persistence. Dependent-target errors
// are returned without persisting recovery state; a later call only cascades
// after its branch target materializes again. Consequently, an unforced retry
// with no new branch delta can return nil without retrying the failed target.
func CreateSessionSummaryWithCascade(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
	policy SummaryDispatchPolicy,
	createSummaryFunc func(context.Context, *session.Session, string, bool) error,
) error {
	ctx = policy.contextForDispatch(ctx, filterKey)
	if summaryview.IsPreTailoring(ctx) {
		// A fallback without an async worker must not run recovery on the
		// request goroutine.
		ReportPreTailoringQueueUnavailable(ctx, "worker_unavailable")
		return nil
	}
	ctx = contextForOrdinarySummaryFallback(ctx)
	if summaryview.IsNormalizationAsyncOnly(ctx) {
		return nil
	}
	return createSessionSummaryWithCascade(ctx, sess, filterKey, force, policy, createSummaryFunc)
}

// Keep the original binding when a normalization-only view cannot be used
// asynchronously. Do not use that special view or invent a new binding.
func contextForOrdinarySummaryFallback(ctx context.Context) context.Context {
	if summaryview.IsNormalizationAsyncOnly(ctx) {
		return summaryview.RestoreOrdinaryAsyncView(ctx)
	}
	return ctx
}

func createSessionSummaryWithCascade(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
	policy SummaryDispatchPolicy,
	createSummaryFunc func(context.Context, *session.Session, string, bool) error,
) error {
	targets := policy.SummaryTargets(filterKey)
	if len(targets) == 0 {
		return nil
	}
	ctx = contextWithAsyncSummaryDispatch(ctx)
	if len(targets) == 1 {
		target := targets[0]
		ctx = contextForSummaryTarget(ctx, filterKey, target)
		return createSummaryFunc(ctx, sess, target, force)
	}

	// Optimization: when all events match the filterKey, the filterKey summary
	// would be identical to the full-session summary. Generate only once via LLM,
	// then copy to memory and persist both keys.
	if isSingleFilterKey(sess, filterKey) {
		return cascadeSingleFilterSummary(
			ctx,
			sess,
			filterKey,
			force,
			len(targets),
			createSummaryFunc,
		)
	}

	return cascadeDependentSummary(
		ctx,
		sess,
		filterKey,
		force,
		len(targets),
		createSummaryFunc,
	)
}

// cascadeSingleFilterSummary generates one summary for a session whose events
// all match filterKey and reuses it for the full-session target only when this
// pass materialized the branch source.
func cascadeSingleFilterSummary(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
	targets int,
	createSummaryFunc func(context.Context, *session.Session, string, bool) error,
) error {
	cascade := beginCascade(cascadeModeSingleFilter, filterKey, targets)
	defer func() { cascade.report(ctx) }()
	branchCtx, materialization :=
		contextWithSummaryMaterializationObserver(ctx, filterKey)
	err := createSummaryFunc(branchCtx, sess, filterKey, force)
	// Sample before any error return so a persist failure after
	// SummarizeSession updated=true still records this-pass materialization.
	cascade.sourceMaterialized = materialization.didMaterialize()
	if err != nil {
		cascade.err = err
		return fmt.Errorf("create session summary for filterKey %q failed: %w",
			filterKey, err)
	}
	// A nil error may mean the branch summary was intentionally not updated.
	// Stop here so the full-session target cannot advance independently.
	if !cascade.sourceMaterialized {
		return nil
	}
	// Copy to in-memory session for immediate access. A concurrent removal is
	// treated as a missing source and also stops the cascade. Copy success is
	// recorded separately so a failed copy cannot be classified as copied.
	cascade.copied = copySummaryToKey(
		sess,
		filterKey,
		session.SummaryFilterKeyAllContents,
	)
	if !cascade.copied {
		return nil
	}
	fullBefore := markSummaryBoundary(sess, session.SummaryFilterKeyAllContents)
	// Persist the full-session key to storage. SummarizeSession detects
	// existing in-memory summary with empty delta and returns updated=true.
	fullCtx := contextForCascadeTarget(
		ctx,
		filterKey,
		session.SummaryFilterKeyAllContents,
	)
	err = createSummaryFunc(fullCtx, sess, session.SummaryFilterKeyAllContents, false)
	cascade.fullUpdated = markSummaryBoundary(
		sess,
		session.SummaryFilterKeyAllContents,
	).advancedFrom(fullBefore)
	if err != nil {
		cascade.err = err
		return fmt.Errorf("persist full-session summary failed: %w", err)
	}
	return nil
}

// cascadeDependentSummary runs the branch target first, then the full-session
// target only when this pass materialized the branch source.
func cascadeDependentSummary(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
	targets int,
	createSummaryFunc func(context.Context, *session.Session, string, bool) error,
) error {
	cascade := beginCascade(cascadeModeDependent, filterKey, targets)
	defer func() { cascade.report(ctx) }()
	branchCtx := contextForCascadeTarget(
		contextWithIsolatedReport(ctx),
		filterKey,
		filterKey,
	)
	branchCtx, materialization :=
		contextWithSummaryMaterializationObserver(branchCtx, filterKey)
	err := createSummaryFunc(branchCtx, sess, filterKey, force)
	// Sample before any error return so a persist failure after
	// SummarizeSession updated=true still records this-pass materialization.
	cascade.sourceMaterialized = materialization.didMaterialize()
	if err != nil {
		cascade.err = err
		return fmt.Errorf(
			"create session summary for filterKey %q failed: %w",
			filterKey,
			err,
		)
	}
	if !cascade.sourceMaterialized {
		return nil
	}

	fullBefore := markSummaryBoundary(sess, session.SummaryFilterKeyAllContents)
	fullCtx := contextForCascadeTarget(
		contextWithIsolatedReport(ctx),
		filterKey,
		session.SummaryFilterKeyAllContents,
	)
	cascade.dependentStarted = true
	err = createSummaryFunc(
		fullCtx,
		sess,
		session.SummaryFilterKeyAllContents,
		force,
	)
	cascade.fullUpdated = markSummaryBoundary(
		sess,
		session.SummaryFilterKeyAllContents,
	).advancedFrom(fullBefore)
	if err != nil {
		cascade.err = err
		return fmt.Errorf(
			"create session summary for filterKey %q failed: %w",
			session.SummaryFilterKeyAllContents,
			err,
		)
	}
	return nil
}
