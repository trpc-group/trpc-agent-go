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

	defaultSearchTopK       = 5
	maxSearchTopK           = 10
	defaultWindowBefore     = 1
	defaultWindowAfter      = 1
	defaultContentLimit     = 16 * 1024
	maxContentLimit         = 64 * 1024
	maxWindowSpan           = 4
	maxSessionScanEvents    = 10000
	searchExpandedHits      = 2
	searchSnippetBefore     = 2
	searchSnippetAfter      = 2
	searchContextToolBudget = 4 * 1024
	loadNeighborToolBudget  = searchContextToolBudget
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
	ToolCallID string `json:"tool_call_id,omitempty" jsonschema:"description=Tool call ID to select a specific tool result within the anchor event (pass with event_id when loading a tool result). Also serves as a current-session fallback when event_id is unavailable."`
	Before     int    `json:"before,omitempty" jsonschema:"description=How many messages before the anchor to include. Defaults to 1."`
	After      int    `json:"after,omitempty" jsonschema:"description=How many messages after the anchor to include. Defaults to 1."`
	// ContentOffset and ContentLimit select a byte window for large tool
	// results. UTF-8 boundaries are preserved in returned content.
	ContentOffset int `json:"content_offset,omitempty" jsonschema:"description=Byte offset for loading a large tool result in slices."`
	ContentLimit  int `json:"content_limit,omitempty" jsonschema:"description=Maximum bytes to return for the target tool result. Defaults to a conservative limit."`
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

type extractedSessionMessage struct {
	Prefix string
	Text   string
	Role   model.Role
}

func extractSessionMessageText(
	evt event.Event,
) (string, model.Role, bool) {
	return joinSessionMessages(extractSessionMessages(evt, false))
}

func joinSessionMessages(messages []extractedSessionMessage) (string, model.Role, bool) {
	if len(messages) == 0 {
		return "", "", false
	}
	if len(messages) == 1 {
		msg := messages[0]
		return msg.Prefix + msg.Text, msg.Role, true
	}
	parts := make([]string, 0, len(messages))
	for _, msg := range messages {
		parts = append(parts, msg.Prefix+msg.Text)
	}
	return strings.Join(parts, "\n"), messages[0].Role, true
}

func isToolResultMessage(msg model.Message) bool {
	return msg.ToolID != "" || msg.Role == model.RoleTool
}

func hasToolResultChoices(choices []model.Choice, minCount int) bool {
	for _, choice := range choices {
		if isToolResultMessage(choice.Message) {
			minCount--
			if minCount == 0 {
				return true
			}
		}
	}
	return false
}

// A callback may attach a caption to a tool result or replace the result
// entirely. Only the former shares its recovery key with a tool message.
func toolResultForAttachment(msg model.Message, choices []model.Choice) *model.Message {
	if msg.Role == model.RoleTool {
		return nil
	}
	id := strings.TrimSpace(msg.ToolID)
	if id == "" {
		return nil
	}
	for i := range choices {
		other := &choices[i].Message
		if other.Role == model.RoleTool && strings.TrimSpace(other.ToolID) == id {
			return other
		}
	}
	return nil
}

func hasToolResultAttachment(choices []model.Choice) bool {
	for _, choice := range choices {
		if toolResultForAttachment(choice.Message, choices) != nil {
			return true
		}
	}
	return false
}

func toolNamePrefix(msg model.Message) string {
	if name := strings.TrimSpace(msg.ToolName); name != "" {
		return name + ": "
	}
	return ""
}

func hasVisibleMessageText(msg model.Message) bool {
	if strings.TrimSpace(msg.Content) != "" {
		return true
	}
	for _, part := range msg.ContentParts {
		if part.Text != nil && strings.TrimSpace(*part.Text) != "" {
			return true
		}
	}
	return false
}

func hasReadableRecallMessage(evt event.Event) bool {
	if evt.Response == nil || evt.Response.IsPartial || len(evt.Choices) == 0 {
		return false
	}
	if !hasToolResultChoices(evt.Choices, 1) {
		for _, choice := range evt.Choices {
			if _, ok := effectiveModelMessageRole(choice.Message); ok &&
				hasVisibleMessageText(choice.Message) {
				return true
			}
		}
		return false
	}
	for _, choice := range evt.Choices {
		msg := choice.Message
		if !isToolResultMessage(msg) || toolResultForAttachment(msg, evt.Choices) != nil {
			continue
		}
		if _, ok := effectiveModelMessageRole(msg); ok && hasVisibleMessageText(msg) {
			return true
		}
	}
	return false
}

func extractSessionMessages(
	evt event.Event,
	includeAttachments bool,
) []extractedSessionMessage {
	if evt.Response == nil || evt.Response.IsPartial ||
		len(evt.Choices) == 0 {
		return nil
	}
	if !hasToolResultChoices(evt.Choices, 1) {
		text, role, ok := extractModelMessageText(evt.Choices[0].Message)
		if !ok {
			return nil
		}
		return []extractedSessionMessage{{
			Text: text,
			Role: role,
		}}
	}

	messages := make([]extractedSessionMessage, 0, len(evt.Choices))
	for _, choice := range evt.Choices {
		if !isToolResultMessage(choice.Message) {
			continue
		}
		// Captions may match a lexical query only when their own result is readable.
		if original := toolResultForAttachment(choice.Message, evt.Choices); original != nil {
			if !includeAttachments {
				continue
			}
			if _, _, ok := extractModelMessageText(*original); !ok {
				continue
			}
		}
		text, role, ok := extractModelMessageText(choice.Message)
		if !ok {
			continue
		}
		// Keep the prefix separate so snippets can truncate before copying the body.
		messages = append(messages, extractedSessionMessage{
			Prefix: toolNamePrefix(choice.Message),
			Text:   text,
			Role:   role,
		})
	}
	if len(messages) == 0 {
		return nil
	}
	return messages
}

func effectiveModelMessageRole(
	msg model.Message,
) (model.Role, bool) {
	if len(msg.ToolCalls) > 0 {
		return "", false
	}

	role := msg.Role
	if role == "" {
		role = model.RoleAssistant
	}
	if msg.ToolID != "" || role == model.RoleTool {
		role = model.RoleTool
	}
	if role != model.RoleUser && role != model.RoleAssistant && role != model.RoleTool {
		return "", false
	}
	return role, true
}

func extractModelMessageText(
	msg model.Message,
) (string, model.Role, bool) {
	role, ok := effectiveModelMessageRole(msg)
	if !ok {
		return "", "", false
	}

	text := visibleMessageText(msg)
	if text == "" {
		return "", "", false
	}
	return text, role, true
}

type loadContentWindow struct {
	AnchorEventID string
	ToolCallID    string
	Offset        int
	Limit         int
}

func toolResultMetadata(
	evt event.Event,
) (toolCallID, toolName string, contentBytes int, ok bool) {
	if evt.Response == nil || evt.Response.IsPartial || len(evt.Choices) == 0 {
		return "", "", 0, false
	}
	toolCount := 0
	for _, choice := range evt.Choices {
		msg := choice.Message
		if !isToolResultMessage(msg) || toolResultForAttachment(msg, evt.Choices) != nil {
			continue
		}
		text := visibleMessageText(msg)
		toolCount++
		contentBytes += len(text)
		if toolCount == 1 {
			toolCallID = strings.TrimSpace(msg.ToolID)
			toolName = strings.TrimSpace(msg.ToolName)
		} else {
			toolCallID = ""
			toolName = ""
		}
	}
	if toolCount == 0 {
		return "", "", 0, false
	}
	return toolCallID, toolName, contentBytes, true
}

func toolResultEventIDByToolCallID(
	events []event.Event,
	toolCallID string,
) string {
	toolCallID = strings.TrimSpace(toolCallID)
	if toolCallID == "" {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		evt := events[i]
		if evt.ID == "" || evt.Response == nil || evt.Response.IsPartial {
			continue
		}
		for _, choice := range evt.Choices {
			msg := choice.Message
			if msg.ToolID == toolCallID &&
				(msg.Role == model.RoleTool || msg.ToolID != "") {
				return evt.ID
			}
		}
	}
	return ""
}

func loadedMessagesFromWindow(
	window *session.EventWindow,
	contentWindow loadContentWindow,
) []LoadedSessionMessage {
	if window == nil || len(window.Entries) == 0 {
		return nil
	}

	entries := make([]loadedSessionEntry, 0, len(window.Entries))
	var anchorToolIndices []int
	var neighborToolIndices []int
	hasContentWindow := contentWindow.AnchorEventID != "" || contentWindow.ToolCallID != ""

	for _, entry := range window.Entries {
		loaded := loadedEntriesFromEvent(entry.Event, entry.CreatedAt, contentWindow)
		for _, item := range loaded {
			idx := len(entries)
			entries = append(entries, item)
			if item.message.Role != model.RoleTool {
				continue
			}
			if !hasContentWindow {
				if item.message.ToolName != "" {
					entries[idx].message.Content = item.message.ToolName + ": " + item.rawText
				}
				continue
			}
			if isAnchorToolResult(item.message.EventID, item.message.ToolCallID, contentWindow) {
				anchorToolIndices = append(anchorToolIndices, idx)
			} else if contentWindow.AnchorEventID != "" {
				neighborToolIndices = append(neighborToolIndices, idx)
			} else if item.message.ToolName != "" {
				entries[idx].message.Content = item.message.ToolName + ": " + item.rawText
			}
		}
	}
	if len(entries) == 0 || (contentWindow.ToolCallID != "" && len(anchorToolIndices) == 0) {
		return nil
	}

	if len(anchorToolIndices) == 1 {
		idx := anchorToolIndices[0]
		applyLoadedToolWindow(&entries[idx].message, entries[idx].rawText, contentWindow)
	} else if len(anchorToolIndices) > 1 {
		offset, limit := normalizeContentWindow(contentWindow.Offset, contentWindow.Limit)
		applyFairToolBudget(entries, anchorToolIndices, offset, limit, limit)
	}
	if len(neighborToolIndices) > 0 {
		_, limit := normalizeContentWindow(0, contentWindow.Limit)
		applyFairToolBudget(entries, neighborToolIndices, 0, loadNeighborToolBudget, limit)
	}

	messages := make([]LoadedSessionMessage, len(entries))
	for i := range entries {
		messages[i] = entries[i].message
	}
	return messages
}

type loadedSessionEntry struct {
	message LoadedSessionMessage
	rawText string
}

func loadedEntriesFromEvent(
	evt event.Event,
	createdAt time.Time,
	contentWindow loadContentWindow,
) []loadedSessionEntry {
	if evt.Response == nil || evt.Response.IsPartial || len(evt.Choices) == 0 {
		return nil
	}
	if !hasToolResultChoices(evt.Choices, 1) {
		for _, choice := range evt.Choices {
			loaded, rawText, ok := baseLoadedMessageFromModelMessage(
				evt.ID,
				createdAt,
				choice.Message,
			)
			if ok {
				return []loadedSessionEntry{{
					message: loaded,
					rawText: rawText,
				}}
			}
		}
		return nil
	}

	selectOne := contentWindow.ToolCallID != "" && evt.ID == contentWindow.AnchorEventID
	entries := make([]loadedSessionEntry, 0, len(evt.Choices))
	for _, choice := range evt.Choices {
		msg := choice.Message
		if !isToolResultMessage(msg) || toolResultForAttachment(msg, evt.Choices) != nil {
			continue
		}
		if selectOne && strings.TrimSpace(msg.ToolID) != contentWindow.ToolCallID {
			continue
		}
		loaded, rawText, ok := baseLoadedMessageFromModelMessage(
			evt.ID,
			createdAt,
			msg,
		)
		if !ok {
			continue
		}
		entries = append(entries, loadedSessionEntry{message: loaded, rawText: rawText})
		if selectOne {
			break
		}
	}
	if len(entries) == 0 {
		return nil
	}
	return entries
}

func loadedMessageFromModelMessage(
	eventID string,
	createdAt time.Time,
	msg model.Message,
	contentWindow loadContentWindow,
) (LoadedSessionMessage, bool) {
	loaded, text, ok := baseLoadedMessageFromModelMessage(
		eventID,
		createdAt,
		msg,
	)
	if !ok || loaded.Role != model.RoleTool {
		return loaded, ok
	}
	applyLoadedToolWindow(&loaded, text, contentWindow)
	return loaded, true
}

func baseLoadedMessageFromModelMessage(
	eventID string,
	createdAt time.Time,
	msg model.Message,
) (LoadedSessionMessage, string, bool) {
	if len(msg.ToolCalls) > 0 {
		return LoadedSessionMessage{}, "", false
	}

	role := msg.Role
	if role == "" {
		role = model.RoleAssistant
	}
	if msg.ToolID != "" || role == model.RoleTool {
		role = model.RoleTool
	}
	if role != model.RoleUser && role != model.RoleAssistant && role != model.RoleTool {
		return LoadedSessionMessage{}, "", false
	}

	text := visibleMessageText(msg)
	if text == "" {
		return LoadedSessionMessage{}, "", false
	}

	loaded := LoadedSessionMessage{
		EventID: eventID,
		Role:    role,
		Created: createdAt,
		Content: text,
	}
	if role != model.RoleTool {
		return loaded, text, true
	}

	loaded.ToolCallID = strings.TrimSpace(msg.ToolID)
	loaded.ToolName = strings.TrimSpace(msg.ToolName)
	loaded.ContentBytes = len(text)
	return loaded, text, true
}

func applyLoadedToolWindow(
	loaded *LoadedSessionMessage,
	rawText string,
	contentWindow loadContentWindow,
) {
	offset, limit, applyWindow := contentWindowForToolResult(
		loaded.EventID,
		loaded.ToolCallID,
		contentWindow,
	)
	if applyWindow {
		sliced, offset, returned, truncated := sliceContentByBytes(
			rawText,
			offset,
			limit,
		)
		applyToolContentSlice(loaded, rawText, sliced, offset, returned, truncated)
		return
	}
	if loaded.ToolName != "" {
		loaded.Content = loaded.ToolName + ": " + rawText
	}
}

func applyToolContentSlice(
	loaded *LoadedSessionMessage,
	rawText, sliced string,
	offset, returned int,
	truncated bool,
) {
	if truncated || offset > 0 {
		loaded.Content = sliced
	} else if loaded.ToolName != "" {
		loaded.Content = loaded.ToolName + ": " + rawText
	} else {
		loaded.Content = sliced
	}
	loaded.ContentOffset = offset
	loaded.ReturnedBytes = returned
	loaded.ContentTruncated = truncated
}

func applyFairToolBudget(
	entries []loadedSessionEntry,
	toolIndices []int,
	offset int,
	totalBudget int,
	perItemCap int,
) {
	if len(toolIndices) == 0 {
		return
	}
	ordered := append([]int(nil), toolIndices...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return remainingBytesFromOffset(entries[ordered[i]].rawText, offset) <
			remainingBytesFromOffset(entries[ordered[j]].rawText, offset)
	})
	if totalBudget < 0 {
		totalBudget = 0
	}
	remaining := totalBudget
	for pos, idx := range ordered {
		remainingCount := len(ordered) - pos
		limit := remaining / remainingCount
		if perItemCap > 0 && limit > perItemCap {
			limit = perItemCap
		}
		rawText := entries[idx].rawText
		sliced, start, returned, truncated := truncatePreviewByBytesFromOffset(
			rawText,
			offset,
			limit,
		)
		remaining -= returned
		applyToolContentSlice(
			&entries[idx].message,
			rawText,
			sliced,
			start,
			returned,
			truncated,
		)
	}
}

func remainingBytesFromOffset(content string, offset int) int {
	total := len(content)
	if offset <= 0 {
		return total
	}
	if offset >= total {
		return 0
	}
	return total - clampUTF8Boundary(content, offset)
}

func truncatePreviewByBytesFromOffset(
	content string,
	offset, limit int,
) (string, int, int, bool) {
	total := len(content)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	start := clampUTF8Boundary(content, offset)
	if limit <= 0 {
		return "", start, 0, start > 0 || start < total
	}
	end := start + limit
	if end > total {
		end = total
	}
	end = clampUTF8Boundary(content, end)
	sliced := content[start:end]
	return sliced, start, len(sliced), start > 0 || end < total
}

func visibleMessageText(msg model.Message) string {
	text := strings.TrimSpace(msg.Content)
	if text != "" || len(msg.ContentParts) == 0 {
		return text
	}
	var parts []string
	for _, part := range msg.ContentParts {
		if part.Text == nil {
			continue
		}
		partText := strings.TrimSpace(*part.Text)
		if partText == "" {
			continue
		}
		parts = append(parts, partText)
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func contentWindowForToolResult(
	eventID, toolCallID string,
	window loadContentWindow,
) (int, int, bool) {
	if window.AnchorEventID == "" && window.ToolCallID == "" {
		return 0, 0, false
	}
	if isAnchorToolResult(eventID, toolCallID, window) {
		return window.Offset, window.Limit, true
	}
	if window.AnchorEventID == "" {
		return 0, 0, false
	}
	return 0, window.Limit, true
}

func isAnchorToolResult(
	eventID, toolCallID string,
	window loadContentWindow,
) bool {
	if window.ToolCallID != "" && toolCallID != window.ToolCallID {
		return false
	}
	if window.AnchorEventID != "" && eventID != window.AnchorEventID {
		return false
	}
	return true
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
