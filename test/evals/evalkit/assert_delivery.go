//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"encoding/json"
	"fmt"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// AssertTerminal checks the merged/observed terminal state.
func AssertTerminal(s *TraceSnapshot, want Terminal) AssertionResult {
	return AssertionResult{
		Name:     "terminal_state",
		Passed:   s != nil && s.Terminal == want,
		Expected: want,
		Actual:   terminalOf(s),
		Message:  "run must end in the expected terminal state",
	}
}

// AssertRunTerminal checks the terminal state of one labelled run.
func AssertRunTerminal(s *TraceSnapshot, label string, want Terminal) AssertionResult {
	result := AssertionResult{
		Name:     "terminal_state:" + label,
		Expected: want,
		Message:  "run " + label + " must end in the expected terminal state",
	}
	if s == nil {
		result.Actual = "<nil snapshot>"
		return result
	}
	for _, run := range s.Runs {
		if run.Label != label {
			continue
		}
		result.Passed = run.Terminal == want
		result.Actual = run.Terminal
		if !result.Passed {
			result.Message += fmt.Sprintf(" (outcome=%q errors=%v)", run.RunOutcome, run.ErrorMessages)
		}
		return result
	}
	result.Actual = "run label not found"
	return result
}

// AssertCompletionCount checks how many runner completion events were seen.
func AssertCompletionCount(s *TraceSnapshot, want int) AssertionResult {
	return AssertionResult{
		Name:     "completion_count",
		Passed:   s != nil && s.CompletionCount == want,
		Expected: want,
		Actual:   completionCountOf(s),
		Message:  "a run must emit exactly the expected number of runner completions",
	}
}

// AssertStreamCompletions checks how many completion events the caller saw.
func AssertStreamCompletions(st *Stream, want int) AssertionResult {
	got := 0
	var sequence string
	if st != nil {
		got = len(st.Completions())
		sequence = st.DescribeStream(16)
	}
	return AssertionResult{
		Name:     "caller_completion_count",
		Passed:   got == want,
		Expected: want,
		Actual:   got,
		Message:  "caller stream: " + sequence,
	}
}

// AssertStreamHasError checks that the caller received an error event.
func AssertStreamHasError(st *Stream) AssertionResult {
	errs := st.Errors()
	return AssertionResult{
		Name:     "caller_error_event",
		Passed:   len(errs) > 0,
		Expected: "at least one error event",
		Actual:   len(errs),
		Message:  "a runtime failure must be delivered as an error event",
	}
}

// AssertStreamExcludes checks that no caller event carries the token.
func AssertStreamExcludes(st *Stream, token string) AssertionResult {
	found := false
	if st != nil {
		for _, evt := range st.Events {
			if strings.Contains(evt.Content, token) {
				found = true
				break
			}
		}
	}
	return AssertionResult{
		Name:     "caller_excludes:" + shortToken(token),
		Passed:   !found,
		Expected: "no caller event contains " + token,
		Actual:   found,
		Message:  "runs must not leak other runs' content into the caller stream",
	}
}

// AssertStreamContains checks that some caller event carries the token.
func AssertStreamContains(st *Stream, token string) AssertionResult {
	found := false
	if st != nil {
		for _, evt := range st.Events {
			if strings.Contains(evt.Content, token) {
				found = true
				break
			}
		}
	}
	return AssertionResult{
		Name:     "caller_contains:" + shortToken(token),
		Passed:   found,
		Expected: "a caller event contains " + token,
		Actual:   found,
		Message:  "the caller must receive the run's answer",
	}
}

// AssertStreamTerminal checks the caller-observed terminal state.
func AssertStreamTerminal(st *Stream, want Terminal) AssertionResult {
	return AssertionResult{
		Name:     "caller_terminal_state",
		Passed:   st.Terminal() == want,
		Expected: want,
		Actual:   st.Terminal(),
		Message:  "caller-observed stream must end in the expected terminal state",
	}
}

// AssertSessionMatchesStream checks history and state separately: history must
// contain every complete event with valid content, state must receive every
// state delta, no streaming partial may enter history, and completion history
// follows the content rule.
func AssertSessionMatchesStream(st *Stream, sess *session.Session) []AssertionResult {
	missing := st.MissingSessionEvents(sess)
	partials := UnexpectedSessionPartial(sess)
	return []AssertionResult{
		{
			Name:     "session_covers_stream",
			Passed:   len(missing) == 0,
			Expected: "every history-eligible caller event is stored",
			Actual:   missing,
			Message:  "complete events with valid content must be persisted",
		},
		{
			Name:     "no_partial_persisted",
			Passed:   len(partials) == 0,
			Expected: "no partial events stored in history",
			Actual:   partials,
			Message:  "streaming chunks must never enter the event history",
		},
		stateDeltaAssertion(st, sess),
		completionHistoryAssertion(st, sess),
	}
}

// stateDeltaAssertion checks the second half of persistence: state deltas are
// applied to Session.State even when the event itself never enters history.
func stateDeltaAssertion(st *Stream, sess *session.Session) AssertionResult {
	result := AssertionResult{
		Name:     "state_delta_applied",
		Expected: "every state delta is merged into Session.State",
		Message:  "state updates and event history are separate outcomes",
	}
	if sess == nil {
		result.Actual = "<nil session>"
		return result
	}
	// Only the last write per key matters for the final state. Intermediate
	// values are transient; checking them against the final state would fail
	// correct runs such as status=running followed by status=done.
	last := make(map[string]string)
	graphRun := hasGraphEvents(st)
	for _, evt := range st.Events {
		graphCompletion := graphRun && isGraphCompletionRecord(evt)
		if strings.HasPrefix(evt.Object, "graph.") && !graphCompletion {
			continue
		}
		if graphCompletion {
			// The runner drops only its own bookkeeping keys before
			// persisting a graph completion. Business state still has to be
			// stored, both on the graph snapshot and the runner completion.
			for key, value := range evt.StateDelta {
				if isRunnerFilteredGraphStateKey(key) {
					continue
				}
				last[key] = value
			}
			continue
		}
		for key, value := range evt.StateDelta {
			last[key] = value
		}
	}
	if len(last) == 0 {
		result.Passed = true
		result.Actual = "no state deltas"
		return result
	}
	var mismatches []string
	for key, want := range last {
		got, ok := sess.GetState(key)
		if !ok || string(got) != want {
			mismatches = append(mismatches, fmt.Sprintf("%s want=%s got=%q", key, want, got))
		}
	}
	result.Passed = len(mismatches) == 0
	result.Actual = mismatches
	return result
}

// completionHistoryAssertion checks the dedicated completion rule. A bare
// completion stays out of history; a completion with content either enters
// history itself or is represented once by the final assistant answer (Graph
// deduplicates the duplicated body when writing history).
func hasGraphEvents(st *Stream) bool {
	for _, evt := range st.Events {
		if strings.HasPrefix(evt.Object, "graph.") {
			return true
		}
	}
	return false
}

// isGraphCompletionRecord reports whether the caller event is a graph
// completion snapshot or a completion rewritten from one.
func isGraphCompletionRecord(evt EventRecord) bool {
	if evt.IsCompletion {
		return true
	}
	if evt.Object == graph.ObjectTypeGraphExecution && evt.Done {
		return true
	}
	if evt.Done {
		if _, ok := evt.StateDelta[graph.MetadataKeyCompletion]; ok {
			return true
		}
	}
	return false
}

// isRunnerFilteredGraphStateKey mirrors runner.shouldDropGraphCompletionSessionStateKey.
// These keys are internal graph bookkeeping and are deliberately not persisted
// on a graph completion event.
func isRunnerFilteredGraphStateKey(key string) bool {
	switch key {
	case graph.StateKeyMessages,
		graph.StateKeyUserInput,
		graph.StateKeyLastResponse,
		graph.StateKeyLastToolResponse,
		graph.StateKeyNodeResponses,
		graph.MetadataKeyCompletion:
		return true
	default:
		return false
	}
}

func completionHistoryAssertion(st *Stream, sess *session.Session) AssertionResult {
	result := AssertionResult{
		Name:     "completion_history",
		Expected: "bare completion absent; answer content stored exactly once",
		Message:  "delivery answer and history retention are separate checks",
	}
	stored := make(map[string]struct{})
	for _, evt := range sess.GetEvents() {
		stored[evt.ID] = struct{}{}
	}
	var mismatches []string
	for _, comp := range st.Completions() {
		_, ok := stored[comp.ID]
		if !comp.ValidContent {
			if ok {
				mismatches = append(mismatches, comp.ID+": bare completion stored")
			}
			continue
		}
		bodies := sessionEventAnswerBodies(sess, comp.ID)
		storedCorrect := false
		for _, body := range bodies {
			if body == comp.Content {
				storedCorrect = true
				break
			}
		}
		if len(bodies) > 0 && !storedCorrect {
			mismatches = append(mismatches,
				fmt.Sprintf("%s: stored answer %q differs from %q", comp.ID, bodies[0], comp.Content))
			continue
		}
		count := sessionAnswerCountForRequest(sess, comp.Content, comp.RequestID)
		if count > 1 {
			mismatches = append(mismatches, fmt.Sprintf("%s: answer stored %d times", comp.ID, count))
			continue
		}
		if count == 0 && !storedCorrect {
			mismatches = append(mismatches, comp.ID+": answer missing from history")
		}
	}
	result.Passed = len(mismatches) == 0
	result.Actual = mismatches
	return result
}

// sessionEventAnswerBodies returns assistant text stored under one event ID.
// Checking the ID alone is insufficient: a correct answer must not hide a
// different body persisted for the same completion.
func sessionEventAnswerBodies(sess *session.Session, eventID string) []string {
	if sess == nil {
		return nil
	}
	var bodies []string
	for _, evt := range sess.GetEvents() {
		if evt.ID != eventID || evt.Response == nil {
			continue
		}
		for _, choice := range evt.Choices {
			if isAnswerRole(choice.Message.Role) {
				if body := strings.TrimSpace(choice.Message.Content); body != "" {
					bodies = append(bodies, body)
				}
			}
			if isAnswerRole(choice.Delta.Role) {
				if body := strings.TrimSpace(choice.Delta.Content); body != "" {
					bodies = append(bodies, body)
				}
			}
		}
	}
	return bodies
}

// sessionAnswerCountForRequest counts the answer within the current runner
// request. A graph parent may emit the completion while a child invocation
// writes the answer, so invocation IDs are not a valid scope; RequestID is.
func sessionAnswerCountForRequest(sess *session.Session, answer, requestID string) int {
	answer = strings.TrimSpace(answer)
	if sess == nil || answer == "" {
		return 0
	}
	count := 0
	for _, evt := range sess.GetEvents() {
		if requestID != "" && evt.RequestID != requestID {
			continue
		}
		if evt.Response == nil {
			continue
		}
		for _, choice := range evt.Choices {
			if choiceContainsAnswer(choice, answer) {
				count++
				break
			}
		}
	}
	return count
}

// choiceContainsAnswer pairs each body with its own role. A user body must not
// be accepted just because the sibling Delta has an empty role.
func choiceContainsAnswer(choice model.Choice, answer string) bool {
	if isAnswerRole(choice.Message.Role) &&
		strings.TrimSpace(choice.Message.Content) == answer {
		return true
	}
	if isAnswerRole(choice.Delta.Role) &&
		strings.TrimSpace(choice.Delta.Content) == answer {
		return true
	}
	return false
}

// isAnswerRole accepts assistant output and runtime completion events that
// carry no explicit role. User and tool messages never count as an answer.
func isAnswerRole(role model.Role) bool {
	return role == "" || role == model.RoleAssistant
}

// AssertRequestEvidence requires at least min captured requests. Negative-only
// assertions must call it first so missing evidence cannot look like isolation.
func AssertRequestEvidence(s *TraceSnapshot, min int) AssertionResult {
	got := 0
	if s != nil {
		got = len(s.Requests)
		if got == 0 {
			got = len(s.ProjectedRequests)
		}
	}
	return AssertionResult{
		Name:     "request_evidence",
		Passed:   got >= min,
		Expected: fmt.Sprintf("at least %d captured request(s)", min),
		Actual:   got,
		Message:  "negative request assertions require positive evidence",
	}
}

// AssertSessionContains requires a session to exist and contain the token.
func AssertSessionContains(sess *session.Session, token string) AssertionResult {
	passed := sess != nil && sessionContentContains(sess, token)
	return AssertionResult{
		Name:     "session_contains:" + shortToken(token),
		Passed:   passed,
		Expected: "session contains " + token,
		Actual:   sessionEventCount(sess),
		Message:  "the run must persist its own input",
	}
}

// AssertSessionExcludes requires a non-nil session that does not contain the
// token. Missing sessions fail instead of silently passing.
func AssertSessionExcludes(sess *session.Session, token string) AssertionResult {
	return AssertionResult{
		Name:     "session_excludes:" + shortToken(token),
		Passed:   sess != nil && !sessionContentContains(sess, token),
		Expected: "session does not contain " + token,
		Actual:   sessionEventCount(sess),
		Message:  "runs must not persist another run's content",
	}
}

func sessionContentContains(sess *session.Session, token string) bool {
	if sess == nil || token == "" {
		return false
	}
	for _, evt := range sess.GetEvents() {
		if evt.Response == nil {
			continue
		}
		for _, choice := range evt.Choices {
			if strings.Contains(choice.Message.Content, token) ||
				strings.Contains(choice.Delta.Content, token) {
				return true
			}
		}
	}
	return false
}

func sessionEventCount(sess *session.Session) any {
	if sess == nil {
		return "<nil session>"
	}
	return len(sess.GetEvents())
}

// AssertRequestContainsAnywhere checks that any model request contains substr.
func AssertRequestContainsAnywhere(s *TraceSnapshot, substr string) AssertionResult {
	result := AssertionResult{
		Name:     "request_contains:" + shortToken(substr),
		Expected: "any model request contains " + substr,
		Message:  "the framework must project the expected content into a model request",
	}
	for _, text := range requestTexts(s) {
		if strings.Contains(text, substr) {
			result.Passed = true
			return result
		}
	}
	return result
}

// AssertRequestExcludesEverywhere checks that no model request contains secret.
// It fails when request evidence is truncated, because a negative assertion is
// meaningless without complete evidence.
func AssertRequestExcludesEverywhere(s *TraceSnapshot, secret string) AssertionResult {
	result := AssertionResult{
		Name:     "request_excludes:" + shortToken(secret),
		Expected: "no model request contains " + secret,
		Message:  "the framework must not project the forbidden content into any model request",
	}
	if s == nil {
		result.Actual = "<nil snapshot>"
		return result
	}
	if secret == "" {
		result.Actual = "empty secret"
		result.Message += " (an empty secret cannot prove exclusion)"
		return result
	}
	texts, complete := requestDecodedTexts(s)
	if !complete || len(texts) == 0 {
		result.Actual = "insufficient request evidence"
		result.Message += " (no complete request evidence; negative assertion cannot be trusted)"
		return result
	}
	for _, text := range texts {
		if strings.Contains(text, secret) {
			result.Actual = "secret found in a request"
			return result
		}
	}
	result.Passed = true
	return result
}

// AssertRequestsComplete reports whether request evidence can be trusted for
// assertions. Structured messages are complete even when the display strings
// were truncated; the truncation flag only affects the fallback view.
func AssertRequestsComplete(s *TraceSnapshot) AssertionResult {
	_, complete := requestEvidence(s)
	actual := "structured"
	switch {
	case s == nil:
		actual = "<nil snapshot>"
	case structuredRequestsTruncated(s):
		actual = "truncated"
	case !complete && len(s.Requests) == 0 && s.ProjectedRequestsTruncated:
		actual = "truncated"
	case !complete:
		actual = "missing"
	}
	return AssertionResult{
		Name:     "request_evidence_complete",
		Passed:   complete,
		Expected: "complete",
		Actual:   actual,
		Message:  "structured request messages are the source of truth; truncation is display-only",
	}
}

// AssertTurnMessages checks the count of messages with role in one request.
func AssertTurnMessages(s *TraceSnapshot, requestIndex int, role model.Role, want int) AssertionResult {
	result := AssertionResult{
		Name:     fmt.Sprintf("request_%d_role_%s_count", requestIndex, role),
		Expected: want,
		Message:  "request history cardinality must match the contract",
	}
	req, ok := requestAt(s, requestIndex)
	if !ok {
		result.Actual = "request not captured"
		return result
	}
	got := 0
	for _, msg := range req.Messages {
		if msg.Role == role {
			got++
		}
	}
	result.Passed = got == want
	result.Actual = got
	return result
}

// AssertRequestToolCallsClosed checks that every assistant tool call in a
// request is closed by a tool result that appears after it. Replaying an open
// call is a protocol error for most providers; an old result from a previous
// invocation must not close a new call with the same ID.
func AssertRequestToolCallsClosed(s *TraceSnapshot, requestIndex int) AssertionResult {
	result := AssertionResult{
		Name:     fmt.Sprintf("request_%d_tool_results_closed", requestIndex),
		Expected: "every tool call has a later tool result",
		Message:  "a request must not replay an unresolved tool call",
	}
	req, ok := requestAt(s, requestIndex)
	if !ok {
		result.Actual = "request not captured"
		return result
	}
	pending := make(map[string]int)
	var problems []string
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool && msg.ToolID != "" {
			if pending[msg.ToolID] > 0 {
				pending[msg.ToolID]--
				if pending[msg.ToolID] == 0 {
					delete(pending, msg.ToolID)
				}
			} else {
				problems = append(problems, msg.ToolID+":result before call")
			}
		}
		for _, call := range msg.ToolCalls {
			if call.ID != "" {
				pending[call.ID]++
			}
		}
	}
	for id, count := range pending {
		problems = append(problems, fmt.Sprintf("%s:%d unresolved", id, count))
	}
	result.Passed = len(problems) == 0
	result.Actual = problems
	return result
}

// requestEvidence returns the decision-grade request texts and whether the
// evidence is complete. Structured messages captured at call time always win;
// the truncated display strings are only a fallback when they are complete.
// A structured record marked Truncated cannot support a negative assertion.
func requestEvidence(s *TraceSnapshot) ([]string, bool) {
	if s == nil {
		return nil, false
	}
	if len(s.Requests) > 0 {
		out := make([]string, 0, len(s.Requests))
		for _, req := range s.Requests {
			if req.Truncated {
				return nil, false
			}
			data, err := json.Marshal(req.Messages)
			if err != nil {
				return nil, false
			}
			out = append(out, string(data))
		}
		return out, true
	}
	if len(s.ProjectedRequests) > 0 && !s.ProjectedRequestsTruncated {
		return s.ProjectedRequests, true
	}
	return nil, false
}

func requestTexts(s *TraceSnapshot) []string {
	texts, _ := requestEvidence(s)
	return texts
}

// requestDecodedTexts returns one searchable text per request with every
// message projection decoded. json.Marshal escapes characters such as <, >, &,
// quotes and newlines, so raw JSON substring checks can miss a leak that the
// model actually received.
func requestDecodedTexts(s *TraceSnapshot) ([]string, bool) {
	if s == nil {
		return nil, false
	}
	if len(s.Requests) > 0 {
		out := make([]string, 0, len(s.Requests))
		for _, req := range s.Requests {
			if req.Truncated {
				return nil, false
			}
			out = append(out, messagesText(req.Messages))
		}
		return out, true
	}
	if len(s.ProjectedRequests) > 0 && !s.ProjectedRequestsTruncated {
		out := make([]string, 0, len(s.ProjectedRequests))
		for _, raw := range s.ProjectedRequests {
			var messages []model.Message
			if err := json.Unmarshal([]byte(raw), &messages); err != nil {
				// Unknown projection shape: keep the raw text so a leak is not
				// silently ignored just because decoding failed.
				out = append(out, raw)
				continue
			}
			out = append(out, messagesText(messages))
		}
		return out, true
	}
	return nil, false
}

func messagesText(messages []model.Message) string {
	var b strings.Builder
	for _, msg := range messages {
		b.WriteString(messageText(msg))
		b.WriteByte('\n')
	}
	return b.String()
}

// messageText flattens every model-visible projection of one message.
func messageText(msg model.Message) string {
	var b strings.Builder
	b.WriteString(msg.Content)
	for _, part := range msg.ContentParts {
		if part.Text != nil {
			b.WriteByte('\n')
			b.WriteString(*part.Text)
		}
	}
	for _, call := range msg.ToolCalls {
		b.WriteByte('\n')
		b.WriteString(call.Function.Name)
		b.WriteByte(' ')
		b.Write(call.Function.Arguments)
	}
	return b.String()
}

func messageContains(msg model.Message, substr string) bool {
	if substr == "" {
		return false
	}
	if strings.Contains(msg.Content, substr) {
		return true
	}
	for _, part := range msg.ContentParts {
		if part.Text != nil && strings.Contains(*part.Text, substr) {
			return true
		}
	}
	for _, call := range msg.ToolCalls {
		if strings.Contains(string(call.Function.Arguments), substr) {
			return true
		}
	}
	return false
}

func structuredRequestsTruncated(s *TraceSnapshot) bool {
	if s == nil {
		return false
	}
	for _, req := range s.Requests {
		if req.Truncated {
			return true
		}
	}
	return false
}

// AssertRequestRoleContains checks that at least one message with the given
// role in requestIndex (negative counts from end) contains substr.
func AssertRequestRoleContains(
	s *TraceSnapshot,
	requestIndex int,
	role model.Role,
	substr string,
) AssertionResult {
	result := AssertionResult{
		Name:     fmt.Sprintf("request_%d_role_%s_contains", requestIndex, role),
		Expected: fmt.Sprintf("role=%s message containing %q", role, substr),
		Message:  "the framework must place the expected content in the target message role",
	}
	req, ok := requestAt(s, requestIndex)
	if !ok {
		result.Actual = "request not captured"
		return result
	}
	if req.Truncated {
		result.Actual = "request truncated"
		return result
	}
	var roleMessages []string
	for _, msg := range req.Messages {
		if msg.Role != role {
			continue
		}
		roleMessages = append(roleMessages, msg.Content)
		if substr != "" && messageContains(msg, substr) {
			result.Passed = true
			return result
		}
	}
	if substr == "" {
		result.Message = "an empty substring cannot prove role content"
	}
	result.Actual = roleMessages
	return result
}

// AssertRequestRoleExcludes checks that no message with the given role in
// requestIndex (negative counts from end) contains secret.
func AssertRequestRoleExcludes(
	s *TraceSnapshot,
	requestIndex int,
	role model.Role,
	secret string,
) AssertionResult {
	result := AssertionResult{
		Name:     fmt.Sprintf("request_%d_role_%s_excludes", requestIndex, role),
		Expected: fmt.Sprintf("no role=%s message contains %q", role, secret),
		Message:  "the forbidden content must not appear in the target message role",
	}
	req, ok := requestAt(s, requestIndex)
	if !ok {
		result.Actual = "request not captured"
		return result
	}
	if req.Truncated {
		result.Actual = "request truncated"
		return result
	}
	if secret == "" {
		result.Actual = "empty secret"
		result.Message = "an empty secret cannot prove exclusion"
		return result
	}
	roleSeen := false
	for i, msg := range req.Messages {
		if msg.Role != role {
			continue
		}
		roleSeen = true
		if messageContains(msg, secret) {
			result.Actual = fmt.Sprintf("found in message[%d]", i)
			return result
		}
	}
	if !roleSeen {
		result.Actual = "no message with the target role"
		result.Message = "the target role must exist for the exclusion check to be meaningful"
		return result
	}
	result.Passed = true
	return result
}

// AssertToolResultInRequest verifies that requestIndex (negative counts from
// end) carries a role=tool message matching callID whose content contains substr.
func AssertToolResultInRequest(
	s *TraceSnapshot,
	requestIndex int,
	callID, substr string,
) AssertionResult {
	result := AssertionResult{
		Name:     fmt.Sprintf("request_%d_tool_result:%s", requestIndex, callID),
		Expected: fmt.Sprintf("role=tool ToolID=%q containing %q", callID, substr),
		Message:  "the tool result must be fed back under its matching call ID",
	}
	req, ok := requestAt(s, requestIndex)
	if !ok {
		result.Actual = "request not captured"
		return result
	}
	if req.Truncated {
		result.Actual = "request truncated"
		return result
	}
	if substr == "" {
		result.Actual = "empty expected content"
		result.Message = "an empty substring cannot prove the tool result was fed back"
		return result
	}
	var seen []string
	for _, msg := range req.Messages {
		if msg.Role != model.RoleTool {
			continue
		}
		seen = append(seen, msg.ToolID+"="+shortToken(msg.Content))
		if msg.ToolID == callID && messageContains(msg, substr) {
			result.Passed = true
			return result
		}
	}
	result.Actual = seen
	return result
}

// AssertRequestStructuredOutput checks that requestIndex carried a JSON schema
// StructuredOutput configuration with the expected schema name (when non-empty).
func AssertRequestStructuredOutput(
	s *TraceSnapshot,
	requestIndex int,
	wantSchemaName string,
) AssertionResult {
	result := AssertionResult{
		Name:     fmt.Sprintf("request_%d_structured_output_schema", requestIndex),
		Expected: "StructuredOutput JSON schema " + wantSchemaName,
		Message:  "the model request must carry the structured output schema",
	}
	req, ok := requestAt(s, requestIndex)
	if !ok {
		result.Actual = "request not captured"
		return result
	}
	if req.StructuredOutput == nil || req.StructuredOutput.JSONSchema == nil {
		result.Actual = "<nil StructuredOutput>"
		return result
	}
	gotName := req.StructuredOutput.JSONSchema.Name
	hasSchema := len(req.StructuredOutput.JSONSchema.Schema) > 0
	nameOK := wantSchemaName == "" || gotName == wantSchemaName
	result.Passed = hasSchema && nameOK
	result.Actual = fmt.Sprintf("name=%q schemaKeys=%d", gotName, len(req.StructuredOutput.JSONSchema.Schema))
	return result
}

func requestAt(s *TraceSnapshot, index int) (RequestRecord, bool) {
	if s == nil {
		return RequestRecord{}, false
	}
	resolved := resolveIndex(len(s.Requests), index)
	if resolved < 0 || resolved >= len(s.Requests) {
		return RequestRecord{}, false
	}
	return s.Requests[resolved], true
}

func terminalOf(s *TraceSnapshot) any {
	if s == nil {
		return "<nil snapshot>"
	}
	return s.Terminal
}

func completionCountOf(s *TraceSnapshot) any {
	if s == nil {
		return "<nil snapshot>"
	}
	return s.CompletionCount
}

func shortToken(token string) string {
	const max = 24
	if len(token) <= max {
		return token
	}
	return token[:max] + "..."
}
