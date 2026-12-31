//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package recall provides agent-facing tools for on-demand
// session history search and loading.
package recall

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/util/message"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const (
	// SearchToolName searches session history.
	SearchToolName = "session_search"
	// LoadToolName loads a small history window around one anchor result.
	LoadToolName = "session_load"

	// ScopeCurrentHidden searches summarized-away history in the current
	// session.
	ScopeCurrentHidden = "current_hidden"
	// ScopeCurrentSession searches the current session regardless of summary
	// cutoff. Use this when current-session details may have been compacted
	// out of the projected request.
	ScopeCurrentSession = "current_session"
	// ScopeOtherSessions searches other sessions owned by the same user.
	ScopeOtherSessions = "other_sessions"
	// ScopeAllSessions searches both current hidden history and other
	// sessions.
	ScopeAllSessions = "all_sessions"

	defaultSearchTopK    = 5
	maxSearchTopK        = 10
	defaultWindowBefore  = 1
	defaultWindowAfter   = 1
	defaultContentLimit  = 16 * 1024
	maxContentLimit      = 64 * 1024
	maxWindowSpan        = 4
	maxSessionScanEvents = 10000
	searchExpandedHits   = 2
	searchSnippetBefore  = 2
	searchSnippetAfter   = 2
	toolPreviewBudget    = 4 * 1024
)

var (
	errInvocationContextRequired = errors.New("no invocation context found")
	errSessionRequired           = errors.New("invocation exists but no session available")
	errSearchUnavailable         = errors.New("session search is not available for this session service")
	errWindowUnavailable         = errors.New("session window loading is not available for this session service")
)

const (
	summaryLastIncludedTsKey      = session.SummaryLastIncludedTimestampStateKey
	summaryLastIncludedEventIDKey = session.SummaryLastIncludedEventIDStateKey
)

// SearchSessionRequest is the input for session_search.
type SearchSessionRequest struct {
	Query      string             `json:"query" jsonschema:"description=Search query for prior conversation details. Prefer short keyword-style queries."`
	Scope      string             `json:"scope,omitempty" jsonschema:"description=Search scope: current_hidden, current_session, other_sessions, or all_sessions."`
	TopK       int                `json:"top_k,omitempty" jsonschema:"description=Maximum number of results to return. Defaults to 5 and is capped."`
	MinScore   float64            `json:"min_score,omitempty" jsonschema:"description=Optional minimum relevance score threshold between 0 and 1."`
	SearchMode session.SearchMode `json:"search_mode,omitempty" jsonschema:"description=Retrieval mode: dense or hybrid. Defaults to hybrid."`
}

// SearchSessionHit is one session_search result.
type SearchSessionHit struct {
	Scope     string                 `json:"scope"`
	SessionID string                 `json:"session_id"`
	EventID   string                 `json:"event_id"`
	Created   time.Time              `json:"created"`
	Role      model.Role             `json:"role,omitempty"`
	Score     float64                `json:"score"`
	Snippet   string                 `json:"snippet"`
	Context   []LoadedSessionMessage `json:"context,omitempty"`

	ToolCallID       string `json:"tool_call_id,omitempty"`
	ToolName         string `json:"tool_name,omitempty"`
	ContentBytes     int    `json:"content_bytes,omitempty"`
	ContentTruncated bool   `json:"content_truncated,omitempty"`
}

// SearchSessionResponse is the response from session_search.
type SearchSessionResponse struct {
	Query   string             `json:"query"`
	Scope   string             `json:"scope"`
	Results []SearchSessionHit `json:"results"`
	Count   int                `json:"count"`
}

// LoadSessionRequest is the input for session_load.
type LoadSessionRequest struct {
	SessionID string `json:"session_id,omitempty" jsonschema:"description=Target session ID. Defaults to the current session when omitted."`
	EventID   string `json:"event_id,omitempty" jsonschema:"description=Anchor event ID to load around. Pair with tool_call_id when targeting a specific tool result."`
	// ToolCallID selects a specific tool result within the anchor event when
	// combined with event_id, or resolves the anchor event as a fallback when
	// event_id is unavailable.
	ToolCallID string `json:"tool_call_id,omitempty" jsonschema:"description=Pass with event_id to select a specific tool result. Also serves as a current-session fallback when event_id is unavailable."`
	Before     int    `json:"before,omitempty" jsonschema:"description=How many events before the anchor to include. Defaults to 1."`
	After      int    `json:"after,omitempty" jsonschema:"description=How many events after the anchor to include. Defaults to 1."`
	// ContentOffset and ContentLimit select a byte window for large tool
	// results. UTF-8 boundaries are preserved in returned content.
	ContentOffset int `json:"content_offset,omitempty" jsonschema:"description=Byte offset for loading a large tool result in slices."`
	ContentLimit  int `json:"content_limit,omitempty" jsonschema:"description=Byte limit for the target tool result. Parallel results share this limit when tool_call_id is omitted."`
}

// LoadedSessionMessage is one historical message returned by session_load.
type LoadedSessionMessage struct {
	EventID string     `json:"event_id"`
	Role    model.Role `json:"role"`
	Created time.Time  `json:"created"`
	Content string     `json:"content"`

	ToolCallID       string `json:"tool_call_id,omitempty"`
	ToolName         string `json:"tool_name,omitempty"`
	ContentOffset    int    `json:"content_offset,omitempty"`
	ContentBytes     int    `json:"content_bytes,omitempty"`
	ReturnedBytes    int    `json:"returned_bytes,omitempty"`
	ContentTruncated bool   `json:"content_truncated,omitempty"`
}

// LoadSessionResponse is the response from session_load.
type LoadSessionResponse struct {
	SessionID string                 `json:"session_id"`
	EventID   string                 `json:"event_id"`
	Before    int                    `json:"before"`
	After     int                    `json:"after"`
	Note      string                 `json:"note"`
	Messages  []LoadedSessionMessage `json:"messages"`
	Count     int                    `json:"count"`
}

// SupportsSearch reports whether session_search can be offered for this invocation.
func SupportsSearch(inv *agent.Invocation) bool {
	if inv == nil || inv.Session == nil || inv.SessionService == nil {
		return false
	}
	_, ok := inv.SessionService.(session.SearchableService)
	return ok
}

// SupportsLoad reports whether session_load can be offered for this invocation.
func SupportsLoad(inv *agent.Invocation) bool {
	if inv == nil || inv.Session == nil || inv.SessionService == nil {
		return false
	}
	_, ok := inv.SessionService.(session.WindowService)
	return ok
}

// SupportsOnDemandSession reports whether any on-demand session tool is available.
func SupportsOnDemandSession(inv *agent.Invocation) bool {
	return SupportsSearch(inv) || SupportsLoad(inv)
}

func invocationFromContext(
	ctx context.Context,
) (*agent.Invocation, error) {
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil {
		return nil, errInvocationContextRequired
	}
	if inv.Session == nil {
		return nil, errSessionRequired
	}
	return inv, nil
}

func searchableServiceFromContext(
	ctx context.Context,
) (session.SearchableService, *agent.Invocation, error) {
	inv, err := invocationFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	searchable, ok := inv.SessionService.(session.SearchableService)
	if !ok {
		return nil, inv, errSearchUnavailable
	}
	return searchable, inv, nil
}

func windowServiceFromContext(
	ctx context.Context,
) (session.WindowService, *agent.Invocation, error) {
	inv, err := invocationFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	windowSvc, ok := inv.SessionService.(session.WindowService)
	if !ok {
		return nil, inv, errWindowUnavailable
	}
	return windowSvc, inv, nil
}

func optionalWindowServiceFromInvocation(
	inv *agent.Invocation,
) session.WindowService {
	if inv == nil || inv.SessionService == nil {
		return nil
	}
	windowSvc, ok := inv.SessionService.(session.WindowService)
	if !ok {
		return nil
	}
	return windowSvc
}

func currentUserKey(
	inv *agent.Invocation,
) (session.UserKey, error) {
	if inv == nil || inv.Session == nil {
		return session.UserKey{}, errSessionRequired
	}
	userKey := session.UserKey{
		AppName: inv.Session.AppName,
		UserID:  inv.Session.UserID,
	}
	if err := userKey.CheckUserKey(); err != nil {
		return session.UserKey{}, err
	}
	return userKey, nil
}

func currentSessionKey(
	inv *agent.Invocation,
	sessionID string,
) (session.Key, error) {
	if inv == nil || inv.Session == nil {
		return session.Key{}, errSessionRequired
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		sessionID = inv.Session.ID
	}
	key := session.Key{
		AppName:   inv.Session.AppName,
		UserID:    inv.Session.UserID,
		SessionID: sessionID,
	}
	if err := key.CheckSessionKey(); err != nil {
		return session.Key{}, err
	}
	return key, nil
}

func normalizeScope(scope string) string {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case ScopeCurrentSession:
		return ScopeCurrentSession
	case ScopeOtherSessions:
		return ScopeOtherSessions
	case ScopeAllSessions:
		return ScopeAllSessions
	case ScopeCurrentHidden:
		fallthrough
	default:
		return ScopeCurrentHidden
	}
}

func normalizeSearchMode(mode session.SearchMode) session.SearchMode {
	switch mode {
	case session.SearchModeDense:
		return session.SearchModeDense
	case session.SearchModeHybrid:
		fallthrough
	default:
		return session.SearchModeHybrid
	}
}

func normalizeTopK(topK int) int {
	if topK <= 0 {
		return defaultSearchTopK
	}
	if topK > maxSearchTopK {
		return maxSearchTopK
	}
	return topK
}

func normalizeWindowSize(
	before, after int,
) (int, int) {
	if before < 0 {
		before = 0
	}
	if after < 0 {
		after = 0
	}
	if before == 0 && after == 0 {
		before = defaultWindowBefore
		after = defaultWindowAfter
	}
	for before+after > maxWindowSpan {
		if after >= before && after > 0 {
			after--
			continue
		}
		if before > 0 {
			before--
			continue
		}
		break
	}
	return before, after
}

func normalizeContentWindow(
	offset, limit int,
) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = defaultContentLimit
	}
	if limit > maxContentLimit {
		limit = maxContentLimit
	}
	return offset, limit
}

func currentSummaryCutoff(
	inv *agent.Invocation,
) time.Time {
	boundary := currentSummaryBoundary(inv)
	if boundary != nil {
		return boundary.CutoffTime()
	}
	return time.Time{}
}

func currentSummaryBoundary(
	inv *agent.Invocation,
) *session.SummaryBoundary {
	if inv == nil || inv.Session == nil {
		return nil
	}

	filterKey := strings.TrimSpace(inv.GetEventFilterKey())
	if boundary, ok := summaryBoundaryForFilter(inv.Session, filterKey); ok {
		return boundary
	}
	boundary := summaryBoundaryFromState(inv.Session)
	if boundary == nil {
		return nil
	}
	return boundary
}

func summaryBoundaryFromState(sess *session.Session) *session.SummaryBoundary {
	cutoff := summaryCutoffFromState(sess)
	if cutoff.IsZero() {
		return nil
	}
	return session.NewSummaryBoundaryWithEventID(
		"",
		cutoff,
		summaryLastIncludedEventIDFromState(sess),
	)
}

func summaryCutoffFromState(sess *session.Session) time.Time {
	if sess == nil {
		return time.Time{}
	}
	raw, ok := sess.GetState(summaryLastIncludedTsKey)
	if !ok || len(raw) == 0 {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, string(raw))
	if err != nil {
		return time.Time{}
	}
	return parsed
}

func summaryLastIncludedEventIDFromState(sess *session.Session) string {
	if sess == nil {
		return ""
	}
	raw, ok := sess.GetState(summaryLastIncludedEventIDKey)
	if !ok || len(raw) == 0 {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func summaryCutoffForFilter(
	sess *session.Session,
	filterKey string,
) (time.Time, bool) {
	boundary, ok := summaryBoundaryForFilter(sess, filterKey)
	if !ok {
		return time.Time{}, false
	}
	return boundary.CutoffTime(), true
}

func summaryBoundaryForFilter(
	sess *session.Session,
	filterKey string,
) (*session.SummaryBoundary, bool) {
	if sess == nil {
		return nil, false
	}
	sess.SummariesMu.RLock()
	defer sess.SummariesMu.RUnlock()

	if len(sess.Summaries) == 0 {
		return nil, false
	}

	if sum := sess.Summaries[filterKey]; sum != nil &&
		strings.TrimSpace(sum.Summary) != "" {
		return sum.CutoffBoundary(), true
	}
	if filterKey != "" {
		if boundary, ok := session.SummaryPrefixBoundary(
			sess.Summaries,
			filterKey,
		); ok {
			return boundary, true
		}
	}
	if sum := sess.Summaries[session.SummaryFilterKeyAllContents]; sum != nil &&
		strings.TrimSpace(sum.Summary) != "" {
		return sum.CutoffBoundary(), true
	}
	return nil, false
}

func extractSessionMessageText(evt event.Event) (string, model.Role, bool) {
	return message.HistoryTranscript(evt.Response)
}

type loadContentWindow struct {
	AnchorEventID string
	ToolCallID    string
	InferredID    bool
	Offset        int
	Limit         int
}

func toolResultMetadata(
	evt event.Event,
) (toolCallID, toolName string, contentBytes int, ok bool) {
	count := 0
	message.VisitHistoryMessages(evt.Response, func(msg *model.Message, role model.Role) bool {
		if role == model.RoleTool {
			count++
			contentBytes += message.HistoryTextLen(msg)
			toolCallID = strings.TrimSpace(msg.ToolID)
			toolName = strings.TrimSpace(msg.ToolName)
		}
		return true
	})
	if count != 1 {
		return "", "", contentBytes, count > 0
	}
	return toolCallID, toolName, contentBytes, true
}

// A call-only lookup uses the latest result. For a stale event ID, only
// redirect if the available history identifies a single replacement.
func toolResultEventIDByToolCallID(sess *session.Session, req *LoadSessionRequest) (string, error) {
	if sess == nil || req == nil {
		return "", nil
	}
	anchor := strings.TrimSpace(req.EventID)
	callID := strings.TrimSpace(req.ToolCallID)
	if callID == "" {
		return "", nil
	}

	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()

	var found string
	events := sess.Events
	for i := len(events) - 1; i >= 0; i-- {
		evt := &events[i]
		if evt.ID == "" || evt.Response == nil || evt.IsPartial {
			continue
		}
		if evt.ID == anchor {
			// An empty or filtered event is not a stale ID.
			return "", session.ErrEventWindowAnchorNotFound
		}
		for j := range evt.Choices {
			if strings.TrimSpace(evt.Choices[j].Message.ToolID) != callID {
				continue
			}
			if anchor == "" {
				return evt.ID, nil
			}
			if found != "" && found != evt.ID {
				return "", session.ErrEventWindowAnchorNotFound
			}
			found = evt.ID
			break
		}
	}
	return found, nil
}

type windowMessages struct {
	messages []LoadedSessionMessage
	// Only previews that can cross a part boundary need a second pass.
	remaining map[int][]model.ContentPart
}

func loadedMessagesFromWindow(
	window *session.EventWindow,
	contentWindow loadContentWindow,
) []LoadedSessionMessage {
	if window == nil {
		return nil
	}
	var batch windowMessages
	offset, limit := normalizeContentWindow(contentWindow.Offset, contentWindow.Limit)
	previewLimit := min(limit, toolPreviewBudget)
	firstTarget := -1
	for _, entry := range window.Entries {
		evt := entry.Event
		var callID string
		if evt.ID == contentWindow.AnchorEventID {
			callID = contentWindow.ToolCallID
		} else if batch.appendToolPreviews(entry, previewLimit) {
			continue
		}
		start := len(batch.messages)
		message.VisitHistoryByToolCallID(evt.Response, callID, func(msg *model.Message, role model.Role, text string) bool {
			loaded := LoadedSessionMessage{
				EventID: evt.ID, Role: role, Created: entry.CreatedAt, Content: text,
			}
			if role == model.RoleTool {
				loaded.ToolCallID = strings.TrimSpace(msg.ToolID)
				loaded.ToolName = strings.TrimSpace(msg.ToolName)
				loaded.ContentBytes = len(text)
			}
			batch.messages = append(batch.messages, loaded)
			return true
		})
		// A lookup by call ID may refer to a newer result outside this window.
		// Only collapse single matches across rows for an explicit anchor.
		if contentWindow.InferredID || callID == "" || len(batch.messages) != start+1 {
			continue
		}
		if firstTarget < 0 {
			firstTarget = start
			continue
		}
		first, current := &batch.messages[firstTarget], &batch.messages[start]
		if first.ToolName == current.ToolName && first.Content == current.Content {
			batch.messages = batch.messages[:start]
		}
	}

	messages := batch.messages
	var targets, previews []int
	for i := range messages {
		msg := &messages[i]
		if msg.Role != model.RoleTool {
			continue
		}
		if contentWindow.AnchorEventID != "" && msg.EventID == contentWindow.AnchorEventID {
			targets = append(targets, i)
		} else {
			previews = append(previews, i)
		}
	}

	if len(targets) == 1 {
		msg := &messages[targets[0]]
		msg.Content, msg.ContentOffset, msg.ReturnedBytes, msg.ContentTruncated =
			sliceContentByBytes(msg.Content, offset, limit)
	} else {
		batch.shareToolBudget(targets, offset, limit, limit)
	}
	// Neighbors and search context are previews and never use the target's budget.
	batch.shareToolBudget(previews, 0, toolPreviewBudget, limit)
	for i := range messages {
		msg := &messages[i]
		if msg.ToolName != "" && !msg.ContentTruncated {
			msg.Content = msg.ToolName + ": " + msg.Content
		}
	}
	return messages
}

// Defer joining tool results until their share of the preview budget is known.
// An event with no readable tools still goes through ordinary history.
func (w *windowMessages) appendToolPreviews(entry session.EventWindowEntry, limit int) bool {
	evt := entry.Event
	if evt.Response == nil || evt.IsPartial {
		return false
	}
	before := len(w.messages)
	for i := range evt.Choices {
		msg := &evt.Choices[i].Message
		if (msg.Role != model.RoleTool && msg.ToolID == "") || len(msg.ToolCalls) > 0 ||
			message.ToolResultForAttachment(msg, evt.Choices) != nil {
			continue
		}
		first, size, rest := previewToolBody(msg)
		if size == 0 {
			continue
		}
		if len(first) < limit && len(first) < size {
			if w.remaining == nil {
				w.remaining = make(map[int][]model.ContentPart)
			}
			w.remaining[len(w.messages)] = rest
		}
		w.messages = append(w.messages, LoadedSessionMessage{
			EventID: evt.ID, Role: model.RoleTool, Created: entry.CreatedAt,
			ToolCallID: strings.TrimSpace(msg.ToolID), ToolName: strings.TrimSpace(msg.ToolName),
			Content: first, ContentBytes: size,
		})
	}
	return len(w.messages) > before
}

// Count the same trimmed text and separators as message.HistoryText without
// materializing the full body.
func previewToolBody(msg *model.Message) (first string, size int, rest []model.ContentPart) {
	if text := strings.TrimSpace(msg.Content); text != "" {
		return text, len(text), nil
	}
	for i, part := range msg.ContentParts {
		if part.Text == nil {
			continue
		}
		text := strings.TrimSpace(*part.Text)
		if text == "" {
			continue
		}
		if size == 0 {
			first, rest = text, msg.ContentParts[i+1:]
		} else {
			size++ // Newline between visible parts.
		}
		size += len(text)
	}
	return first, size, rest
}

func toolPreviewPrefix(first string, rest []model.ContentPart, limit int) string {
	var out strings.Builder
	out.Grow(limit)
	out.WriteString(first)
	for _, part := range rest {
		if part.Text == nil {
			continue
		}
		text := strings.TrimSpace(*part.Text)
		if text == "" {
			continue
		}
		out.WriteByte('\n')
		out.WriteString(text[:min(len(text), limit-out.Len())])
		if out.Len() == limit {
			break
		}
	}
	return out.String()
}

// Spend the shortest results first so unused bytes go to longer results.
// Sorting indices keeps the messages in their original conversation order.
func (w *windowMessages) shareToolBudget(results []int, offset, budget, limit int) {
	if len(results) == 0 {
		return
	}
	sort.SliceStable(results, func(i, j int) bool {
		return w.messages[results[i]].ContentBytes < w.messages[results[j]].ContentBytes
	})
	for i, index := range results {
		msg := &w.messages[index]
		share := min(limit, budget/(len(results)-i))
		if rest := w.remaining[index]; len(rest) > 0 && share > len(msg.Content) {
			// Keep one byte of lookahead for a split UTF-8 rune.
			msg.Content = toolPreviewPrefix(msg.Content, rest, min(share+1, msg.ContentBytes))
		}
		start := clampUTF8Boundary(msg.Content, offset)
		end := clampUTF8Boundary(msg.Content, start+share)
		msg.Content = msg.Content[start:end]
		msg.ContentOffset = start
		msg.ReturnedBytes = end - start
		msg.ContentTruncated = msg.ReturnedBytes < msg.ContentBytes
		budget -= msg.ReturnedBytes
	}
}

func sliceContentByBytes(
	content string,
	offset, limit int,
) (string, int, int, bool) {
	offset, limit = normalizeContentWindow(offset, limit)
	total := len(content)
	if offset > total {
		offset = total
	}
	start := clampUTF8Boundary(content, offset)
	end := start + limit
	if end > total {
		end = total
	}
	end = clampUTF8Boundary(content, end)
	if end == start && end < total {
		end = clampUTF8NextBoundary(content, start+limit)
	}
	if end < start {
		end = start
	}
	sliced := content[start:end]
	return sliced, start, len(sliced), start > 0 || end < total
}

func clampUTF8Boundary(s string, index int) int {
	if index <= 0 {
		return 0
	}
	if index >= len(s) {
		return len(s)
	}
	for index > 0 && !isUTF8Boundary(s, index) {
		index--
	}
	return index
}

func clampUTF8NextBoundary(s string, index int) int {
	if index <= 0 {
		return 0
	}
	if index >= len(s) {
		return len(s)
	}
	for index < len(s) && !isUTF8Boundary(s, index) {
		index++
	}
	return index
}

func isUTF8Boundary(s string, index int) bool {
	if index <= 0 || index >= len(s) {
		return true
	}
	return utf8.RuneStart(s[index])
}
