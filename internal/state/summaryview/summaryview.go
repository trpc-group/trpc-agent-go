//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package summaryview stores the model-visible session history used by
// request-driven session summarization.
package summaryview

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/statecopy"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarydiag"
	"trpc.group/trpc-go/trpc-agent-go/internal/videoref"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const stateKey = "trpc_agent.summary.model_visible_view"

// Binding reasons explain why a model-visible view is or is not bound to the
// final model request. They are stable, low-cardinality diagnostic values
// recorded where the binding decision is made, because a later reader cannot
// reconstruct which stage invalidated the binding.
const (
	// BindingReasonBound marks a view bound to the model request.
	BindingReasonBound = "bound"
	// BindingReasonPreTailoring is an authorized view retained for async recovery only.
	BindingReasonPreTailoring = "bound_pre_tailoring"
	// BindingReasonAbsent marks a missing model-visible view.
	BindingReasonAbsent = "absent"
	// BindingReasonNotFinalized marks a projection that has not yet been
	// finalized against a model request.
	BindingReasonNotFinalized = "not_finalized"
	// BindingReasonInvalidated marks a view invalidated explicitly, for
	// example after provider-side token tailoring rewrote the request.
	BindingReasonInvalidated = "invalidated"
	// BindingReasonRequestMismatch marks a view whose projected items could
	// not all be located in the final model request.
	BindingReasonRequestMismatch = "request_mismatch"
	// BindingReasonTransformMismatch marks a view whose projected items or
	// whose transform provenance did not match the transform input.
	BindingReasonTransformMismatch = "transform_mismatch"
	// BindingReasonRebaseFailed marks a view whose items could not be mapped
	// onto the transform output.
	BindingReasonRebaseFailed = "rebase_failed"
)

type contextKey struct{}

// invocationState keeps an immutable snapshot opaque to Invocation.View's
// generic state cloner. Mutations must replace the holder instead of changing
// the stored view in place.
type invocationState struct {
	view                 *View
	bindingInvalidated   bool
	normalizedAsync      *frozenCandidate
	preTailoringRejected bool
}

// Boundary identifies the latest stored event completely represented by the
// model request prefix ending at an item.
type Boundary struct {
	EventID   string
	Timestamp time.Time
}

// IsZero reports whether the boundary identifies no stored event.
func (b Boundary) IsZero() bool {
	return b.EventID == "" && b.Timestamp.IsZero()
}

// Item maps one model-visible history message to its stored-event boundary.
type Item struct {
	Message        model.Message
	EffectiveEvent event.Event
	Boundary       Boundary
	RequestIndex   int
	// CoveredUserAnchor marks a standalone user message already covered by
	// the current summary, restored only to anchor a model-visible tail.
	CoveredUserAnchor bool
	// A merged user message has one effective event but may contain
	// attachments from several events. Keep only their original selectors.
	mergedVideos []videoref.Source
}

// AppendUserParts preserves the event that supplied each video when two
// projected user messages share one position in the outgoing request.
func (i *Item) AppendUserParts(next *Item) {
	if len(next.Message.ContentParts) == 0 {
		return
	}
	if sources := next.originalVideos(); len(sources) > 0 {
		i.mergedVideos = append(i.originalVideos(), sources...)
	}
	i.Message.ContentParts = append(i.Message.ContentParts, next.Message.ContentParts...)
}

func (i *Item) originalVideos() []videoref.Source {
	if i.CoveredUserAnchor {
		return nil
	}
	if i.mergedVideos != nil || i.EffectiveEvent.ID == "" {
		return i.mergedVideos
	}
	var sources []videoref.Source
	videoref.Visit(i.Message, func(id session.VideoReference) {
		sources = append(sources, videoref.Source{EventID: i.EffectiveEvent.ID, Reference: id})
	})
	return sources
}

// View is a snapshot of the session-derived history in one model request.
// It intentionally remains unchanged when model responses are appended after
// the request, so asynchronous summary checks use only content the model has
// actually seen.
type View struct {
	InputScope             ProjectionScope
	SessionID              string
	FilterKey              string
	Items                  []Item
	PreviousSummary        string
	PreviousSummaryInItems bool
	// PreviousBoundary is the cutoff used to select Items for this request.
	PreviousBoundary     Boundary
	RequestTokens        int
	ContentRequestLength int
	Bound                bool
	// BindingReason explains the current value of Bound. It is set at every
	// stage that decides or invalidates the binding.
	BindingReason          string
	exactBinding           bool
	preTailoring           bool
	normalizationAsyncOnly bool
	preTailoringRun        *PreTailoringRun
	loadedHistory          *loadedHistoryState
}

// AttachProjection stores the content processor's pre-finalization projection.
func AttachProjection(inv *agent.Invocation, view *View) {
	if inv == nil || view == nil {
		return
	}
	next := cloneStoredView(view)
	setBindingReason(next, BindingReasonNotFinalized)
	inv.SetState(stateKey, &invocationState{view: next})
}

// setBindingReason records why view is or is not bound. unbound is the reason
// that applies when the binding attempt at this stage did not succeed.
func setBindingReason(view *View, unbound string) {
	if view == nil {
		return
	}
	if view.Bound {
		view.BindingReason = BindingReasonBound
		return
	}
	view.BindingReason = unbound
}

// Clear removes the current projection and finalized view.
func Clear(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	inv.DeleteState(stateKey)
}

// Finalize binds projected history items to their positions in the final model
// request and records the request token count. RequestTokens remains useful
// when binding is unavailable, but unbound items must not be treated as content
// proven to be visible to the model.
func Finalize(inv *agent.Invocation, req *model.Request, requestTokens int) {
	if inv == nil || req == nil {
		return
	}
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	if !ok || state == nil || state.view == nil {
		return
	}
	view := state.view
	next := cloneStoredView(view)
	next.RequestTokens = requestTokens
	next.Bound = !state.bindingInvalidated && bindItems(next, req.Messages)
	if !state.bindingInvalidated {
		// An already invalidated view keeps the reason recorded by the stage
		// that invalidated it.
		setBindingReason(next, BindingReasonRequestMismatch)
	}
	inv.SetState(stateKey, &invocationState{
		view:               next,
		bindingInvalidated: state.bindingInvalidated,
	})
}

// RebaseAfterTransform maps a projected view through a message transform.
// When non-nil, sourceIndexes must contain one input-message index for every
// output message. A nil slice means output message i came from input message i.
// The view remains unbound when the provenance does not completely represent
// every projected history item.
func RebaseAfterTransform(
	inv *agent.Invocation,
	before []model.Message,
	after []model.Message,
	sourceIndexes []int,
) bool {
	if inv == nil {
		return false
	}
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	if !ok || state == nil || state.view == nil {
		return false
	}
	if state.bindingInvalidated {
		return false
	}
	boundItems, boundBefore := bindItemsForTransform(state.view, before)
	boundBefore = boundBefore && sourceIndexesMatch(
		sourceIndexes,
		len(after),
		len(before),
	)
	if !boundBefore {
		next := cloneStoredView(state.view)
		next.ContentRequestLength = len(after)
		storeInvalidated(inv, next, BindingReasonTransformMismatch)
		return false
	}
	transformed, ok := rebaseItems(
		boundItems,
		after,
		sourceIndexes,
		len(before),
	)
	if !ok {
		next := cloneStoredView(state.view)
		next.ContentRequestLength = len(after)
		storeInvalidated(inv, next, BindingReasonRebaseFailed)
		return false
	}
	next := *state.view
	next.Items = transformed
	next.ContentRequestLength = len(after)
	next.Bound = true
	next.BindingReason = BindingReasonBound
	inv.SetState(stateKey, &invocationState{view: &next})
	return true
}

func bindItemsForTransform(view *View, messages []model.Message) ([]Item, bool) {
	if view == nil || len(view.Items) == 0 || len(messages) == 0 {
		return nil, false
	}
	items := make([]Item, len(view.Items))
	shift := len(messages) - view.ContentRequestLength
	previous := -1
	view.exactBinding = true
	for i := range view.Items {
		index := findItem(
			messages,
			view.Items[i].Message,
			view.Items[i].RequestIndex,
			shift,
			previous+1,
		)
		if index < 0 {
			return nil, false
		}
		items[i] = view.Items[i]
		items[i].RequestIndex = index
		previous = index
	}
	return items, true
}

func rebaseItems(
	items []Item,
	after []model.Message,
	sourceIndexes []int,
	beforeLength int,
) ([]Item, bool) {
	itemBySource, ok := indexItemsBySource(items)
	if !ok {
		return nil, false
	}
	remaining, ok := countOutputsByItem(
		sourceIndexes,
		len(after),
		beforeLength,
		itemBySource,
		len(items),
	)
	if !ok {
		return nil, false
	}

	transformed := make([]Item, 0, len(after))
	completed := make([]bool, len(items))
	extensions := make(extensionCopies)
	frontier := 0
	for outputIndex := range after {
		sourceIndex := sourceIndexForOutput(sourceIndexes, outputIndex)
		itemIndex, exists := itemBySource[sourceIndex]
		if !exists {
			continue
		}
		item := items[itemIndex]
		item.Message = statecopy.Message(after[outputIndex])
		item.EffectiveEvent = cloneEventWithExtensions(item.EffectiveEvent, extensions)
		setEffectiveMessage(&item.EffectiveEvent, item.Message)
		item.RequestIndex = outputIndex
		item.Boundary = Boundary{}
		transformed = append(transformed, item)

		remaining[itemIndex]--
		completed[itemIndex] = remaining[itemIndex] == 0
		safeBoundary := advanceCompletedFrontier(items, completed, &frontier)
		if !safeBoundary.IsZero() {
			transformed[len(transformed)-1].Boundary = safeBoundary
		}
	}
	return transformed, frontier == len(items) && len(transformed) > 0
}

func indexItemsBySource(items []Item) (map[int]int, bool) {
	itemBySource := make(map[int]int, len(items))
	for i := range items {
		requestIndex := items[i].RequestIndex
		if _, exists := itemBySource[requestIndex]; exists {
			return nil, false
		}
		itemBySource[requestIndex] = i
	}
	return itemBySource, true
}

func countOutputsByItem(
	sourceIndexes []int,
	outputCount int,
	beforeLength int,
	itemBySource map[int]int,
	itemCount int,
) ([]int, bool) {
	if !sourceIndexesMatch(sourceIndexes, outputCount, beforeLength) {
		return nil, false
	}
	remaining := make([]int, itemCount)
	for outputIndex := 0; outputIndex < outputCount; outputIndex++ {
		sourceIndex := sourceIndexForOutput(sourceIndexes, outputIndex)
		if sourceIndex < 0 || sourceIndex >= beforeLength {
			return nil, false
		}
		if itemIndex, exists := itemBySource[sourceIndex]; exists {
			remaining[itemIndex]++
		}
	}
	for _, count := range remaining {
		if count == 0 {
			return nil, false
		}
	}
	return remaining, true
}

func sourceIndexesMatch(
	sourceIndexes []int,
	outputCount int,
	inputCount int,
) bool {
	if sourceIndexes == nil {
		return outputCount == inputCount
	}
	return len(sourceIndexes) == outputCount
}

func sourceIndexForOutput(sourceIndexes []int, outputIndex int) int {
	if sourceIndexes == nil {
		return outputIndex
	}
	return sourceIndexes[outputIndex]
}

func advanceCompletedFrontier(
	items []Item,
	completed []bool,
	frontier *int,
) Boundary {
	var safeBoundary Boundary
	for *frontier < len(items) && completed[*frontier] {
		if !items[*frontier].Boundary.IsZero() {
			safeBoundary = items[*frontier].Boundary
		}
		*frontier++
	}
	return safeBoundary
}

// InvalidateBinding prevents the current projected view from being used as
// proof of model-visible history.
func InvalidateBinding(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	if !ok || state == nil || state.view == nil {
		return
	}
	// The holder owns an immutable view, so invalidation only needs a new view
	// header for the binding metadata. Keep sharing the read-only items instead
	// of copying the complete model-visible history.
	next := *state.view
	storeInvalidated(inv, &next, BindingReasonInvalidated)
}

func storeInvalidated(inv *agent.Invocation, view *View, reason string) {
	view.Bound = false
	view.BindingReason = reason
	inv.SetState(stateKey, &invocationState{
		view:               view,
		bindingInvalidated: true,
	})
}

// CanRetainPreTailoring protects eligibility before the adapter runs. The
// ordinary finalized view still tracks what the primary model saw.
func CanRetainPreTailoring(inv *agent.Invocation) bool {
	v := preTailoringRootView(inv)
	return v != nil && v.Bound && v.exactBinding
}

// HasPreTailoringBindingMismatch distinguishes a known view whose authorized
// items no longer match from an absent, unsupported, or child view.
func HasPreTailoringBindingMismatch(inv *agent.Invocation) bool {
	v := preTailoringRootView(inv)
	return v != nil && (!v.Bound || !v.exactBinding)
}

func preTailoringRootView(inv *agent.Invocation) *View {
	if !isPreTailoringRoot(inv) {
		return nil
	}
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	if !ok || state == nil || state.view == nil {
		return nil
	}
	v := state.view
	if v.PreviousSummaryInItems || v.SessionID != inv.Session.ID || v.FilterKey != inv.Session.AppName {
		return nil
	}
	return v
}

func isPreTailoringRoot(inv *agent.Invocation) bool {
	return inv != nil && inv.Session != nil && inv.ParentMetadata == nil && inv.GetParentInvocation() == nil &&
		inv.AgentName != "" && inv.Branch == inv.AgentName
}

// RetainAfterNormalization lets only asynchronous summary read the original
// bound view across a verified, content-preserving protocol normalization.
func RetainAfterNormalization(inv *agent.Invocation) {
	if !CanRetainPreTailoring(inv) {
		InvalidateBinding(inv)
		return
	}
	state, _ := agent.GetStateValue[*invocationState](inv, stateKey)
	next := *state.view
	next.Bound = false
	next.BindingReason = BindingReasonInvalidated
	normalized := *state.view
	normalized.normalizationAsyncOnly = true
	inv.SetState(stateKey, &invocationState{view: &next, bindingInvalidated: true, normalizedAsync: freezeTailoringCandidate(inv, &normalized)})
}

// MatchesPreTailoringRequest compares the adapter's input to the already
// bound history. A model wrapper may have changed it since finalization.
func MatchesPreTailoringRequest(inv *agent.Invocation, req *model.Request) bool {
	if req == nil || !CanRetainPreTailoring(inv) {
		return false
	}
	state, _ := agent.GetStateValue[*invocationState](inv, stateKey)
	for _, item := range state.view.Items {
		i := item.RequestIndex
		if i < 0 || i >= len(req.Messages) || !reflect.DeepEqual(item.Message, req.Messages[i]) {
			return false
		}
	}
	return true
}

// RetainForAsyncRecovery freezes the authorized historical view. Budget
// pressure tells the caller when to use it, not which history is authorized.
// It does not change the binding of the ordinary model-visible view.
func RetainForAsyncRecovery(inv *agent.Invocation) (string, *summarydiag.InputProofItem) {
	if !CanRetainPreTailoring(inv) {
		return "", nil
	}
	state, _ := agent.GetStateValue[*invocationState](inv, stateKey)
	retained := *state.view
	lastUser := len(retained.Items) - 1
	for lastUser >= 0 && retained.Items[lastUser].Message.Role != model.RoleUser {
		lastUser--
	}
	if lastUser <= 0 {
		return "", nil
	}
	var items []Item
	var reason string
	if loaded, ok := agent.GetStateValue[*loadedHistoryState](inv, loadedHistoryStateKey); ok {
		retained.loadedHistory = loaded
		items, reason = recoverableLoadedHistory(inv, &retained, retained.Items[:lastUser], loaded.history)
		if reason != "" {
			return reason, nil
		}
	} else {
		var rejected *summarydiag.InputProofItem
		items, reason, rejected = recoverableHistory(retained.Items[:lastUser], retained.FilterKey, inv.Branch, retained.PreviousSummary != "")
		if reason != "" {
			return "historical_scope_mismatch:" + reason, rejected
		}
		items = retainLastChoiceBoundaries(items)
	}
	retained.Items = items
	if len(retained.Items) == 0 {
		return "", nil
	}
	if detail, rejected := toolPairRejection(retained.Items); detail != "" {
		return "incomplete_historical_tool_group:" + detail, rejected
	}
	retained.preTailoring = true
	retained.preTailoringRun = preTailoringRun(inv)
	retained.BindingReason = BindingReasonPreTailoring
	storePreTailoringCandidate(inv, &retained)
	return "", nil
}

// One stored event may be projected into multiple adjacent choices. As with
// loaded-history recovery, only its last item can complete the checkpoint.
func retainLastChoiceBoundaries(items []Item) []Item {
	var copyItems []Item
	for i := 0; i+1 < len(items); i++ {
		boundary, next := items[i].Boundary, items[i+1].Boundary
		if boundary.IsZero() || boundary.EventID != next.EventID || !boundary.Timestamp.Equal(next.Timestamp) {
			continue
		}
		if copyItems == nil {
			copyItems = append([]Item(nil), items...)
		}
		copyItems[i].Boundary = Boundary{}
	}
	if copyItems != nil {
		return copyItems
	}
	return items
}

// recoverableHistory validates historical event ownership and removes only
// previously summarized user anchors from the recovery copy.
func recoverableHistory(items []Item, filter, branch string, hasPreviousSummary bool) ([]Item, string, *summarydiag.InputProofItem) {
	var withoutAnchors []Item
	for i, item := range items {
		e := item.EffectiveEvent
		inScope := e.FilterKey == filter && e.Branch == branch &&
			e.ParentMetadata == nil && e.ParentInvocationID == ""
		if item.CoveredUserAnchor && item.Boundary.IsZero() && hasPreviousSummary &&
			inScope && e.ID != "" && item.Message.Role == model.RoleUser {
			if withoutAnchors == nil {
				withoutAnchors = make([]Item, 0, len(items)-1)
				withoutAnchors = append(withoutAnchors, items[:i]...)
			}
			continue
		}
		if reason := historicalScopeRejection(item, filter, branch); reason != "" {
			return nil, reason, inputProofItem(i, item)
		}
		if withoutAnchors != nil {
			withoutAnchors = append(withoutAnchors, item)
		}
	}
	if withoutAnchors != nil {
		return withoutAnchors, "", nil
	}
	return items, "", nil
}

func inputProofItem(index int, item Item) *summarydiag.InputProofItem {
	role := item.Message.Role
	switch role {
	case model.RoleUser, model.RoleAssistant, model.RoleTool, model.RoleSystem:
	default:
		role = "other"
	}
	return &summarydiag.InputProofItem{Index: index, Role: string(role), FilterKeyEmpty: item.EffectiveEvent.FilterKey == ""}
}

// Check ownership first: an apparent covered-user marker is not proof of scope.
func historicalScopeRejection(item Item, filter, branch string) string {
	e := item.EffectiveEvent
	switch {
	case e.FilterKey != filter:
		return "filter_key_mismatch"
	case e.Branch != branch:
		return "branch_mismatch"
	case e.ParentMetadata != nil:
		return "parent_metadata_present"
	case e.ParentInvocationID != "":
		return "parent_invocation_present"
	case item.Boundary.EventID == "":
		if item.CoveredUserAnchor {
			return "unproven_covered_user_anchor"
		}
		return "zero_boundary"
	case item.Boundary.EventID != e.ID:
		return "event_id_mismatch"
	case !item.Boundary.Timestamp.Equal(e.Timestamp):
		return "timestamp_mismatch"
	}
	return ""
}

// toolPairRejection reports the first existing pairing failure in the
// retained projection. A missing result at the end has no detecting item.
func toolPairRejection(items []Item) (string, *summarydiag.InputProofItem) {
	seen, pending := make(map[string]bool), make(map[string]bool)
	reject := func(detail string, index int) (string, *summarydiag.InputProofItem) {
		var proof *summarydiag.InputProofItem
		if index < len(items) {
			proof = inputProofItem(index, items[index])
		} else {
			proof = &summarydiag.InputProofItem{Index: -1}
		}
		count := len(pending)
		proof.PendingToolCalls = &count
		return detail, proof
	}
	for index, item := range items {
		m := item.Message
		if m.Role == model.RoleUser && len(pending) > 0 {
			return reject("missing_tool_result", index)
		}
		for _, call := range m.ToolCalls {
			if m.Role != model.RoleAssistant || call.ID == "" {
				return reject("invalid_tool_call", index)
			}
			if seen[call.ID] {
				return reject("duplicate_tool_call", index)
			}
			seen[call.ID], pending[call.ID] = true, true
		}
		if m.Role == model.RoleTool {
			if m.ToolID == "" || !pending[m.ToolID] {
				return reject("unmatched_tool_result", index)
			}
			delete(pending, m.ToolID)
		}
	}
	if len(pending) > 0 {
		return reject("missing_tool_result", len(items))
	}
	return "", nil
}

// MarkPreTailoringRejected remembers an input-proof rejection for this
// invocation only. Runner need not enqueue the already explained unsafe view.
func MarkPreTailoringRejected(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	if !ok || state == nil || state.preTailoringRejected {
		return
	}
	next := *state
	next.preTailoringRejected = true
	inv.SetState(stateKey, &next)
}

// PreTailoringRejected reports rejection already diagnosed in the same request.
func PreTailoringRejected(inv *agent.Invocation) bool {
	if inv == nil {
		return false
	}
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	return ok && state != nil && state.preTailoringRejected
}

// SnapshotForAsyncSummary is the sole entry point that may recover the
// authorized pre-tailoring projection. Synchronous summaries use Snapshot.
func SnapshotForAsyncSummary(inv *agent.Invocation) (*View, bool) {
	if v := preTailoringCandidate(inv); v != nil {
		return cloneView(v), true
	}
	if PreTailoringRejected(inv) {
		return nil, false
	}
	if state, _ := agent.GetStateValue[*invocationState](inv, stateKey); state != nil {
		if v := state.normalizedAsync.checkedView(inv); v != nil {
			return cloneView(v), true
		}
	}
	return Snapshot(inv)
}

type ordinaryAsyncViewKey struct{}

// ContextForAsyncSummary keeps the ordinary request view available when
// dispatch policy declines branch recovery or a normalized view cannot be
// sent to the async worker. It never upgrades the ordinary view's binding.
func ContextForAsyncSummary(ctx context.Context, inv *agent.Invocation) context.Context {
	view, _ := SnapshotForAsyncSummary(inv)
	state, _ := agent.GetStateValue[*invocationState](inv, stateKey)
	if view == nil && state != nil {
		view = state.view
	}
	if view == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if (view.preTailoring || view.normalizationAsyncOnly) && state != nil && state.view != nil {
		// Invocation state and the attached view are immutable; retain the
		// ordinary view without another history copy.
		ctx = context.WithValue(ctx, ordinaryAsyncViewKey{}, state.view)
	}
	return context.WithValue(ctx, contextKey{}, view)
}

// RestoreOrdinaryAsyncView recovers the original binding, if attached. Missing
// ordinary input does not authorize a raw fallback.
func RestoreOrdinaryAsyncView(ctx context.Context) context.Context {
	view, _ := ctx.Value(ordinaryAsyncViewKey{}).(*View)
	if view == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, view)
}

// IsNormalizationAsyncOnly reports a summary view retained only for an
// asynchronous worker after harmless model-input normalization.
func IsNormalizationAsyncOnly(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(contextKey{}).(*View)
	return v != nil && v.normalizationAsyncOnly
}

// IsPreTailoring reports whether ctx carries an approved pre-tailoring view.
func IsPreTailoring(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(contextKey{}).(*View)
	return v != nil && v.preTailoring
}

// Snapshot returns an isolated copy of the latest model-visible view.
func Snapshot(inv *agent.Invocation) (*View, bool) {
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	if !ok || state == nil || state.view == nil {
		return nil, false
	}
	return cloneView(state.view), true
}

// ContextWithView attaches an isolated model-visible view to ctx.
func ContextWithView(ctx context.Context, view *View) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if view == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, cloneView(view))
}

// InheritPreTailoringView preserves the worker's approved recovery source
// when a callback replaces its context. The stored view is immutable and
// consumers still get isolated copies through FromContext.
func InheritPreTailoringView(next, current context.Context) context.Context {
	if next == nil || current == nil {
		return next
	}
	view, _ := current.Value(contextKey{}).(*View)
	if view == nil || !view.preTailoring || next.Value(contextKey{}) == view {
		return next
	}
	return context.WithValue(next, contextKey{}, view)
}

// FromContext returns an isolated model-visible view attached to ctx.
func FromContext(ctx context.Context) (*View, bool) {
	if ctx == nil {
		return nil, false
	}
	view, ok := ctx.Value(contextKey{}).(*View)
	if !ok || view == nil {
		return nil, false
	}
	return cloneView(view), true
}

// ProjectionScope describes the stored input before filtering and compaction.
// Through may be later than the last visible item. BranchFilterMode records
// which branches the request considered within this range.
type ProjectionScope struct {
	FilterKey        string
	BranchFilterMode string
	Through          Boundary
}

// VideoScope returns the input range for a bound request when summarizing
// its branch or the full session. A zero range proves no additional sources.
func VideoScope(ctx context.Context, sessionID, target string) ProjectionScope {
	if ctx == nil {
		return ProjectionScope{}
	}
	v, _ := ctx.Value(contextKey{}).(*View)
	if v == nil || !v.Bound || v.SessionID != sessionID || v.preTailoring {
		return ProjectionScope{}
	}
	if target != "" && target != v.FilterKey {
		return ProjectionScope{}
	}
	return v.InputScope
}

// VideoSources returns only the structured references visible in the bound
// request. Read the immutable view in place so matching IDs never clones
// frames, audio or native results. A missing view denotes a manual summary.
func VideoSources(ctx context.Context, sessionID string) (map[videoref.Source]bool, bool) {
	if ctx == nil {
		return nil, false
	}
	view, _ := ctx.Value(contextKey{}).(*View)
	if view == nil {
		return nil, false
	}
	if !view.Bound || view.SessionID != sessionID {
		return nil, true
	}
	visible := make(map[videoref.Source]bool)
	for i := range view.Items {
		item := &view.Items[i]
		if item.mergedVideos == nil {
			for _, src := range item.originalVideos() {
				visible[src] = true
			}
			continue
		}
		// A later request transform may have removed an attachment.
		remaining := make(map[session.VideoReference]bool)
		videoref.Visit(item.Message, func(id session.VideoReference) { remaining[id] = true })
		for _, src := range item.originalVideos() {
			if remaining[src.Reference] {
				visible[src] = true
			}
		}
	}
	return visible, true
}

// Binding describes the model-visible view state used by summary diagnostics.
// It carries only counts and stable reason values, never message content.
type Binding struct {
	// Present reports whether a model-visible view was available.
	Present bool
	// Bound reports whether the view items are proven to map to the model
	// request that the model actually saw.
	Bound bool
	// Reason is the stable binding reason recorded by the stage that decided
	// the binding. It is BindingReasonAbsent when no view is present.
	Reason string
	// Items is the number of model-visible history items in the view.
	Items int
	// RequestTokens is the token count recorded for the request the view was
	// finalized against. It remains meaningful when Bound is false.
	RequestTokens int
}

// BindingFromContext reports the binding state of the model-visible view
// attached to ctx. It reads the stored snapshot without copying view items so
// diagnostics never add a history copy. A missing view reports Present=false
// with BindingReasonAbsent.
func BindingFromContext(ctx context.Context) Binding {
	if ctx == nil {
		return Binding{Reason: BindingReasonAbsent}
	}
	view, ok := ctx.Value(contextKey{}).(*View)
	if !ok || view == nil {
		return Binding{Reason: BindingReasonAbsent}
	}
	return bindingFromView(view)
}

// BindingFromInvocation reports the binding state stored on inv. GetStateValue
// holds the invocation lock only while retrieving the immutable
// invocationState pointer; field reads then use that snapshot, which is never
// mutated in place. The result does not copy view items. A missing invocation
// or view reports Present=false with BindingReasonAbsent. Reason is always one
// of the closed binding-reason constants.
func BindingFromInvocation(inv *agent.Invocation) Binding {
	if inv == nil {
		return Binding{Reason: BindingReasonAbsent}
	}
	state, ok := agent.GetStateValue[*invocationState](inv, stateKey)
	if !ok || state == nil || state.view == nil {
		return Binding{Reason: BindingReasonAbsent}
	}
	return bindingFromView(state.view)
}

func bindingFromView(view *View) Binding {
	if view == nil {
		return Binding{Reason: BindingReasonAbsent}
	}
	return Binding{
		Present:       true,
		Bound:         view.Bound,
		Reason:        view.bindingReason(),
		Items:         len(view.Items),
		RequestTokens: view.RequestTokens,
	}
}

// bindingReason normalizes views built before a binding decision was recorded.
func (v *View) bindingReason() string {
	if v.Bound {
		return BindingReasonBound
	}
	if v.BindingReason == "" {
		return BindingReasonNotFinalized
	}
	return v.BindingReason
}

// Events returns the model-visible history as event-shaped callback input.
func (v *View) Events() []event.Event {
	if v == nil || len(v.Items) == 0 {
		return nil
	}
	events := make([]event.Event, len(v.Items))
	for i := range v.Items {
		events[i] = cloneEvent(v.Items[i].EffectiveEvent)
	}
	return events
}

// PrefixBoundary returns the latest stored-event boundary in the first count
// items. Context-only anchors covered by an older summary have zero boundaries
// and are ignored.
func (v *View) PrefixBoundary(count int) (Boundary, bool) {
	if v == nil || count <= 0 {
		return Boundary{}, false
	}
	if count > len(v.Items) {
		count = len(v.Items)
	}
	indexes := make([]int, count)
	for i := range indexes {
		indexes[i] = i
	}
	return v.BoundaryForItems(indexes)
}

// BoundaryForItems returns the latest stored-event boundary represented by
// the selected view item indexes.
func (v *View) BoundaryForItems(indexes []int) (Boundary, bool) {
	if v == nil {
		return Boundary{}, false
	}
	for i := len(indexes) - 1; i >= 0; i-- {
		index := indexes[i]
		if index < 0 || index >= len(v.Items) {
			return Boundary{}, false
		}
		if !v.Items[index].Boundary.IsZero() {
			return v.Items[index].Boundary, true
		}
	}
	return Boundary{}, false
}

// PrefixMessages returns the parent request prefix containing fixed messages
// followed by exactly the first count model-visible history items. It returns
// false when the projection could not be bound safely to the parent request.
func (v *View) PrefixMessages(parent []model.Message, count int) ([]model.Message, bool) {
	if v == nil || !v.Bound || count <= 0 || count > len(v.Items) {
		return nil, false
	}
	indexes := make([]int, count)
	for i := range indexes {
		indexes[i] = i
	}
	return v.MessagesForItems(parent, indexes)
}

// MessagesForItems returns the fixed request prefix followed by the selected
// model-visible history items in their original order.
func (v *View) MessagesForItems(
	parent []model.Message,
	indexes []int,
) ([]model.Message, bool) {
	if v == nil || !v.Bound || len(v.Items) == 0 || len(indexes) == 0 {
		return nil, false
	}
	first := v.Items[0].RequestIndex
	if first < 0 || first > len(parent) {
		return nil, false
	}
	messages := make([]model.Message, 0, first+len(indexes))
	messages = append(messages, parent[:first]...)
	previous := first - 1
	previousItem := -1
	for _, itemIndex := range indexes {
		if itemIndex <= previousItem || itemIndex < 0 || itemIndex >= len(v.Items) {
			return nil, false
		}
		index := v.Items[itemIndex].RequestIndex
		if index <= previous || index < first || index >= len(parent) {
			return nil, false
		}
		messages = append(messages, parent[index])
		previous = index
		previousItem = itemIndex
	}
	return messages, true
}

func bindItems(view *View, messages []model.Message) bool {
	if view == nil || len(view.Items) == 0 || len(messages) == 0 {
		return false
	}
	shift := len(messages) - view.ContentRequestLength
	previous := -1
	view.exactBinding = true
	for i := range view.Items {
		item := &view.Items[i]
		index := findItem(messages, item.Message, item.RequestIndex, shift, previous+1)
		if index < 0 {
			return false
		}
		view.exactBinding = view.exactBinding && reflect.DeepEqual(item.Message, messages[index])
		item.RequestIndex = index
		item.Message = statecopy.Message(messages[index])
		setEffectiveMessage(&item.EffectiveEvent, item.Message)
		previous = index
	}
	return true
}

func findItem(
	messages []model.Message,
	want model.Message,
	original int,
	shift int,
	start int,
) int {
	for _, candidate := range []int{original + shift, original} {
		if candidate >= start && candidate < len(messages) &&
			messageIdentityMatches(messages[candidate], want) {
			return candidate
		}
	}
	for i := start; i < len(messages); i++ {
		if messageIdentityMatches(messages[i], want) {
			return i
		}
	}
	return -1
}

func messageIdentityMatches(got, want model.Message) bool {
	if reflect.DeepEqual(got, want) {
		return true
	}
	if got.Role != want.Role {
		return false
	}
	if want.ToolID != "" || got.ToolID != "" {
		return want.ToolID != "" && got.ToolID == want.ToolID
	}
	wantIDs := toolCallIDs(want.ToolCalls)
	gotIDs := toolCallIDs(got.ToolCalls)
	if len(wantIDs) > 0 || len(gotIDs) > 0 {
		return reflect.DeepEqual(gotIDs, wantIDs)
	}
	return got.Content == want.Content &&
		got.ReasoningContent == want.ReasoningContent &&
		reflect.DeepEqual(got.ContentParts, want.ContentParts)
}

func toolCallIDs(calls []model.ToolCall) []string {
	if len(calls) == 0 {
		return nil
	}
	ids := make([]string, len(calls))
	for i := range calls {
		ids[i] = calls[i].ID
	}
	return ids
}

func cloneView(view *View) *View {
	return cloneViewWithExtensions(view, nil)
}

// cloneStoredView owns its payloads but preserves extension sharing within
// the immutable stored view. Mutable snapshots must use cloneView instead.
func cloneStoredView(view *View) *View {
	return cloneViewWithExtensions(view, make(extensionCopies))
}

func cloneViewWithExtensions(view *View, extensions extensionCopies) *View {
	if view == nil {
		return nil
	}
	cloned := *view
	cloned.Items = make([]Item, len(view.Items))
	for i := range view.Items {
		cloned.Items[i] = view.Items[i]
		cloned.Items[i].mergedVideos = slices.Clone(view.Items[i].mergedVideos)
		cloned.Items[i].Message = statecopy.Message(view.Items[i].Message)
		cloned.Items[i].EffectiveEvent = cloneEventWithExtensions(
			view.Items[i].EffectiveEvent, extensions,
		)
	}
	return &cloned
}

func cloneEvent(evt event.Event) event.Event {
	return cloneEventWithExtensions(evt, nil)
}

func cloneEventWithExtensions(evt event.Event, extensions extensionCopies) event.Event {
	cloned := evt
	if evt.Response != nil {
		cloned.Response = evt.Response.Clone()
		for i := range cloned.Response.Choices {
			choice := &cloned.Response.Choices[i]
			choice.Message = statecopy.Message(evt.Response.Choices[i].Message)
			choice.Delta = statecopy.Message(evt.Response.Choices[i].Delta)
			if evt.Response.Choices[i].FinishReason != nil {
				finishReason := *evt.Response.Choices[i].FinishReason
				choice.FinishReason = &finishReason
			}
		}
		if evt.Response.Error != nil {
			if evt.Response.Error.Param != nil {
				param := *evt.Response.Error.Param
				cloned.Response.Error.Param = &param
			}
			if evt.Response.Error.Code != nil {
				code := *evt.Response.Error.Code
				cloned.Response.Error.Code = &code
			}
		}
	}
	if evt.ParentMetadata != nil {
		parentMetadata := *evt.ParentMetadata
		cloned.ParentMetadata = &parentMetadata
	}
	if evt.LongRunningToolIDs != nil {
		cloned.LongRunningToolIDs = make(map[string]struct{}, len(evt.LongRunningToolIDs))
		for id := range evt.LongRunningToolIDs {
			cloned.LongRunningToolIDs[id] = struct{}{}
		}
	}
	if evt.StateDelta != nil {
		cloned.StateDelta = make(map[string][]byte, len(evt.StateDelta))
		for key, value := range evt.StateDelta {
			cloned.StateDelta[key] = append([]byte(nil), value...)
		}
	}
	if evt.Actions != nil {
		actions := *evt.Actions
		cloned.Actions = &actions
	}
	if evt.Extensions != nil {
		cloned.Extensions = make(map[string]json.RawMessage, len(evt.Extensions))
		for key, value := range evt.Extensions {
			cloned.Extensions[key] = extensions.clone(value)
		}
	}
	return cloned
}

// extensionCopies is scoped to one stored-view copy. Parallel result items
// inherit the same extension buffer; copy it once without decoding its JSON.
// Buffer identity, rather than event ID, also preserves distinct projections
// of the same event. The cache is discarded after copying, so it cannot retain
// the source view. A nil cache gives each mutable snapshot item its own bytes.
type extensionCopies map[extensionBuffer]json.RawMessage

type extensionBuffer struct {
	start  *byte
	length int
}

func (copies extensionCopies) clone(value json.RawMessage) json.RawMessage {
	if copies == nil || len(value) == 0 {
		return append(json.RawMessage(nil), value...)
	}
	key := extensionBuffer{start: &value[0], length: len(value)}
	if cloned, ok := copies[key]; ok {
		return cloned
	}
	cloned := append(json.RawMessage(nil), value...)
	copies[key] = cloned
	return cloned
}

func setEffectiveMessage(evt *event.Event, message model.Message) {
	if evt == nil {
		return
	}
	if evt.Response == nil {
		evt.Response = &model.Response{}
	} else {
		evt.Response = evt.Response.Clone()
	}
	evt.Response.Choices = []model.Choice{{Message: statecopy.Message(message)}}
}
