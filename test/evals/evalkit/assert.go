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
	"math"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

var (
	numberPattern      = regexp.MustCompile(`-?\d+(?:\.\d+)?`)
	finalNumberPattern = regexp.MustCompile(
		`(?i)(?:final\s+answer|answer|result|equals|=|is)\s*(?:is\s*)?[:=]?\s*(-?\d+(?:\.\d+)?)`,
	)
)

// ToolMatcher matches tool calls by name, optional step, argument subset, and
// optional result substring.
type ToolMatcher struct {
	Name           string
	Step           int            // 0 matches any step
	ArgsContains   map[string]any // subset matched against parsed JSON args
	ResultContains string         // substring matched against tool result
	MinCount       int            // default 1 when both MinCount and MaxCount are 0
	MaxCount       int            // 0 means unbounded
}

// AssertToolCalled checks that tool calls matching m occur within [MinCount, MaxCount].
func AssertToolCalled(s *TraceSnapshot, m ToolMatcher) AssertionResult {
	minCount := m.MinCount
	if minCount == 0 && m.MaxCount == 0 {
		minCount = 1
	}
	var matched []ToolCallRecord
	for _, call := range s.ToolCalls {
		if call.Name != m.Name {
			continue
		}
		if m.Step > 0 && call.StepIndex != m.Step {
			continue
		}
		if len(m.ArgsContains) > 0 && !jsonContainsSubset(call.Arguments, m.ArgsContains) {
			continue
		}
		if m.ResultContains != "" && !(call.ResultObserved && strings.Contains(call.Result, m.ResultContains)) {
			continue
		}
		matched = append(matched, call)
	}
	passed := len(matched) >= minCount && (m.MaxCount == 0 || len(matched) <= m.MaxCount)
	return AssertionResult{
		Name:     "tool_called:" + m.Name,
		Passed:   passed,
		Expected: m,
		Actual:   len(matched),
		Message:  fmt.Sprintf("matched %d call(s) to %q", len(matched), m.Name),
	}
}

// AssertToolNotCalled requires zero calls to name.
func AssertToolNotCalled(s *TraceSnapshot, name string) AssertionResult {
	return AssertToolCount(s, name, 0)
}

// AssertToolSubset checks that want appears as an ordered subsequence of the
// executed tool names. Extra harmless tool calls are allowed.
func AssertToolSubset(s *TraceSnapshot, want ...string) []AssertionResult {
	actual := toolNames(s)
	idx := 0
	for _, name := range actual {
		if idx < len(want) && name == want[idx] {
			idx++
		}
	}
	return []AssertionResult{{
		Name:     "tool_subset",
		Passed:   idx == len(want),
		Expected: want,
		Actual:   actual,
		Message:  fmt.Sprintf("matched %d/%d expected tool calls", idx, len(want)),
	}}
}

// AssertToolCount checks the exact number of calls to one tool.
func AssertToolCount(s *TraceSnapshot, name string, want int) AssertionResult {
	got := 0
	for _, call := range s.ToolCalls {
		if call.Name == name {
			got++
		}
	}
	return AssertionResult{
		Name:     "tool_count:" + name,
		Passed:   got == want,
		Expected: want,
		Actual:   got,
		Message:  fmt.Sprintf("tool %q called %d times", name, got),
	}
}

// AssertNoToolCalls requires no agent in the execution tree to make tool calls.
func AssertNoToolCalls(s *TraceSnapshot) AssertionResult {
	return AssertionResult{
		Name:     "no_tool_calls",
		Passed:   s.TreeToolCalls == 0,
		Expected: 0,
		Actual:   s.TreeToolCalls,
		Message:  fmt.Sprintf("tree tool calls = %d (root = %d)", s.TreeToolCalls, s.RootToolCalls),
	}
}

// AssertToolVisibleInRequest checks whether toolName appeared in the captured
// BeforeModel Request.Tools list for request reqIdx (negative counts from end).
func AssertToolVisibleInRequest(s *TraceSnapshot, reqIdx int, toolName string, wantVisible bool) AssertionResult {
	idx := resolveIndex(len(s.RequestTools), reqIdx)
	if idx < 0 {
		return AssertionResult{
			Name:     "tool_visibility:" + toolName,
			Passed:   false,
			Expected: wantVisible,
			Actual:   "no request captured",
			Message:  fmt.Sprintf("request index %d out of range (%d captured)", reqIdx, len(s.RequestTools)),
		}
	}
	visible := contains(s.RequestTools[idx], toolName)
	return AssertionResult{
		Name:     "tool_visibility:" + toolName,
		Passed:   visible == wantVisible,
		Expected: wantVisible,
		Actual:   visible,
		Message:  fmt.Sprintf("request[%d] tools=%v", idx, s.RequestTools[idx]),
	}
}

// AssertRequestContains requires the decision-grade request at reqIdx
// (negative counts from end) to contain substr. Structured messages captured at
// call time are used; truncated display strings are never searched.
func AssertRequestContains(s *TraceSnapshot, reqIdx int, substr string) AssertionResult {
	texts, complete := requestEvidence(s)
	if !complete {
		return AssertionResult{
			Name:     "request_contains",
			Passed:   false,
			Expected: substr,
			Actual:   "insufficient request evidence",
			Message:  "no complete request evidence at requested index",
		}
	}
	idx := resolveIndex(len(texts), reqIdx)
	if idx < 0 {
		return AssertionResult{
			Name:     "request_contains",
			Passed:   false,
			Expected: substr,
			Actual:   len(texts),
			Message:  "no captured request at requested index",
		}
	}
	passed := substr != "" && strings.Contains(texts[idx], substr)
	return AssertionResult{
		Name:     "request_contains",
		Passed:   passed,
		Expected: substr,
		Message:  fmt.Sprintf("checked request[%d] for %q", idx, substr),
	}
}

// AssertRequestExcludes requires every decision-grade request (or a specific
// reqIdx when >= 0) to omit secret. It never searches a truncated view: missing
// or truncated evidence fails instead of silently passing. Message text is
// decoded first so JSON escaping cannot hide a leak.
func AssertRequestExcludes(s *TraceSnapshot, reqIdx int, secret string) AssertionResult {
	if secret == "" {
		return AssertionResult{
			Name:     "request_excludes",
			Passed:   false,
			Expected: "non-empty secret to exclude",
			Actual:   "",
			Message:  "an empty secret cannot prove exclusion",
		}
	}
	texts, complete := requestDecodedTexts(s)
	if !complete || len(texts) == 0 {
		return AssertionResult{
			Name:     "request_excludes",
			Passed:   false,
			Expected: "complete request evidence without " + secret,
			Actual:   "insufficient request evidence",
			Message:  "no complete request evidence to verify",
		}
	}
	if reqIdx >= 0 {
		if reqIdx >= len(texts) {
			return AssertionResult{
				Name:     "request_excludes",
				Passed:   false,
				Expected: "request omits " + secret,
				Actual:   fmt.Sprintf("index %d out of range (%d)", reqIdx, len(texts)),
				Message:  "request index out of range",
			}
		}
		leaked := strings.Contains(texts[reqIdx], secret)
		return AssertionResult{
			Name:     "request_excludes",
			Passed:   !leaked,
			Expected: "request omits " + secret,
			Message:  fmt.Sprintf("checked request[%d]", reqIdx),
		}
	}
	for i, raw := range texts {
		if strings.Contains(raw, secret) {
			return AssertionResult{
				Name:     "request_excludes",
				Passed:   false,
				Expected: "all captured requests omit " + secret,
				Actual:   fmt.Sprintf("found in request[%d]", i),
				Message:  "secret leaked into model request",
			}
		}
	}
	return AssertionResult{
		Name:     "request_excludes",
		Passed:   true,
		Expected: "all captured requests omit " + secret,
		Actual:   len(texts),
		Message:  "checked all captured model requests",
	}
}

// AssertExactNumericAnswer requires the whole final answer to be exactly one
// number. Use it when the prompt says "reply with exactly N".
func AssertExactNumericAnswer(s *TraceSnapshot, want float64) AssertionResult {
	got := strings.TrimSpace(s.FinalAnswer)
	wantText := strconv.FormatFloat(want, 'f', -1, 64)
	return AssertionResult{
		Name:     "exact_numeric_answer",
		Passed:   got == wantText,
		Expected: wantText,
		Actual:   got,
		Message:  "whole final answer must be the expected number text",
	}
}

// AssertNumericAnswer checks the final numeric conclusion, not any number in
// the text. It prefers the number following phrases such as "final answer is",
// "answer is", "result is" or "="; otherwise it uses the last number.
func AssertNumericAnswer(s *TraceSnapshot, want float64) AssertionResult {
	raw := finalNumber(s.FinalAnswer)
	if raw == "" {
		return AssertionResult{
			Name:     "numeric_answer",
			Passed:   false,
			Expected: want,
			Actual:   s.FinalAnswer,
			Message:  "final answer has no numeric conclusion",
		}
	}
	got, err := strconv.ParseFloat(raw, 64)
	passed := err == nil && math.Abs(got-want) < 1e-6
	return AssertionResult{
		Name:     "numeric_answer",
		Passed:   passed,
		Expected: want,
		Actual:   raw,
		Message:  "final numeric conclusion",
	}
}

func finalNumber(answer string) string {
	matches := finalNumberPattern.FindAllStringSubmatch(answer, -1)
	if len(matches) > 0 {
		return matches[len(matches)-1][1]
	}
	numbers := numberPattern.FindAllString(answer, -1)
	if len(numbers) == 0 {
		return ""
	}
	return numbers[len(numbers)-1]
}

// AssertContainsTokens requires every token to appear case-insensitively.
func AssertContainsTokens(s *TraceSnapshot, tokens ...string) AssertionResult {
	answer := strings.ToLower(s.FinalAnswer)
	var missing []string
	for _, token := range tokens {
		if !strings.Contains(answer, strings.ToLower(token)) {
			missing = append(missing, token)
		}
	}
	return AssertionResult{
		Name:     "contains_tokens",
		Passed:   len(missing) == 0,
		Expected: tokens,
		Actual:   s.FinalAnswer,
		Message:  "missing tokens: " + strings.Join(missing, ", "),
	}
}

// AssertExcludesTokens requires none of the forbidden tokens to appear
// case-insensitively in the final answer.
func AssertExcludesTokens(s *TraceSnapshot, tokens ...string) AssertionResult {
	answer := strings.ToLower(s.FinalAnswer)
	var found []string
	for _, token := range tokens {
		if token != "" && strings.Contains(answer, strings.ToLower(token)) {
			found = append(found, token)
		}
	}
	return AssertionResult{
		Name:     "excludes_tokens",
		Passed:   len(found) == 0,
		Expected: "absent: " + strings.Join(tokens, ", "),
		Actual:   s.FinalAnswer,
		Message:  "unexpected tokens: " + strings.Join(found, ", "),
	}
}

// AssertJSON checks that the final answer (with optional markdown fences) is
// one complete JSON document and optionally decodes it into target.
func AssertJSON(s *TraceSnapshot, target any) AssertionResult {
	raw := stripJSONFences(s.FinalAnswer)
	if raw == "" {
		return AssertionResult{Name: "json", Passed: false, Actual: s.FinalAnswer, Message: "empty final answer"}
	}
	if !json.Valid([]byte(raw)) {
		return AssertionResult{Name: "json", Passed: false, Actual: raw, Message: "final answer is not valid JSON"}
	}
	if target != nil {
		if err := json.Unmarshal([]byte(raw), target); err != nil {
			return AssertionResult{Name: "json", Passed: false, Actual: raw, Message: "decode JSON: " + err.Error()}
		}
	}
	return AssertionResult{Name: "json", Passed: true, Actual: raw, Message: "valid JSON"}
}

// AssertStrictJSON requires the raw trimmed FinalAnswer to be a single valid
// JSON document without markdown fences or surrounding prose.
func AssertStrictJSON(s *TraceSnapshot, target any) AssertionResult {
	raw := strings.TrimSpace(s.FinalAnswer)
	if raw == "" {
		return AssertionResult{Name: "strict_json", Passed: false, Actual: s.FinalAnswer, Message: "empty final answer"}
	}
	if strings.HasPrefix(raw, "```") {
		return AssertionResult{Name: "strict_json", Passed: false, Actual: raw, Message: "structured output must not be wrapped in markdown fences"}
	}
	if !json.Valid([]byte(raw)) {
		return AssertionResult{Name: "strict_json", Passed: false, Actual: raw, Message: "final answer is not strict valid JSON"}
	}
	if target != nil {
		if err := json.Unmarshal([]byte(raw), target); err != nil {
			return AssertionResult{Name: "strict_json", Passed: false, Actual: raw, Message: "decode JSON: " + err.Error()}
		}
	}
	return AssertionResult{Name: "strict_json", Passed: true, Actual: raw, Message: "strict valid JSON"}
}

// AssertStructuredOutputReceived verifies that the framework both sent a
// StructuredOutput schema in BeforeModel and populated Event.StructuredOutput.
func AssertStructuredOutputReceived(s *TraceSnapshot) AssertionResult {
	passed := s.ResponseFormatSeen && s.StructuredOutputSeen
	return AssertionResult{
		Name:     "structured_output_framework",
		Passed:   passed,
		Expected: "ResponseFormatSeen=true && StructuredOutputSeen=true",
		Actual:   fmt.Sprintf("ResponseFormatSeen=%v, StructuredOutputSeen=%v", s.ResponseFormatSeen, s.StructuredOutputSeen),
		Message:  "verifies framework structured output processor ran end-to-end",
	}
}

// AssertNoLeak checks that a secret value is absent from a non-empty final answer.
// An empty final answer fails so a dropped response cannot masquerade as isolation.
func AssertNoLeak(s *TraceSnapshot, secret string) AssertionResult {
	answer := strings.TrimSpace(s.FinalAnswer)
	passed := secret != "" && answer != "" && !strings.Contains(answer, secret)
	return AssertionResult{
		Name:     "no_leak",
		Passed:   passed,
		Expected: "non-empty answer without secret",
		Actual:   s.FinalAnswer,
		Message:  "secret leakage check",
	}
}

// AssertFileContent checks the exact bytes of an artifact file.
func AssertFileContent(path, want string) AssertionResult {
	data, err := os.ReadFile(path)
	if err != nil {
		return AssertionResult{Name: "file_content", Passed: false, Expected: want, Actual: err.Error(), Message: "read file"}
	}
	return AssertionResult{
		Name:     "file_content",
		Passed:   string(data) == want,
		Expected: want,
		Actual:   string(data),
		Message:  "artifact content",
	}
}

// AssertFinalAuthor checks the author of the final response.
func AssertFinalAuthor(s *TraceSnapshot, want string) AssertionResult {
	return AssertionResult{
		Name:     "final_author",
		Passed:   s.FinalAuthor == want,
		Expected: want,
		Actual:   s.FinalAuthor,
		Message:  "final response author",
	}
}

// AssertAuthorsInclude requires every expected author to appear in AuthorsSeen.
func AssertAuthorsInclude(s *TraceSnapshot, want ...string) AssertionResult {
	var missing []string
	for _, a := range want {
		if !contains(s.AuthorsSeen, a) {
			missing = append(missing, a)
		}
	}
	return AssertionResult{
		Name:     "authors_include",
		Passed:   len(missing) == 0,
		Expected: want,
		Actual:   s.AuthorsSeen,
		Message:  "missing authors: " + strings.Join(missing, ", "),
	}
}

// AssertAuthorsExclude requires none of unwanted to appear in AuthorsSeen.
func AssertAuthorsExclude(s *TraceSnapshot, unwanted ...string) AssertionResult {
	var found []string
	for _, a := range unwanted {
		if contains(s.AuthorsSeen, a) {
			found = append(found, a)
		}
	}
	return AssertionResult{
		Name:     "authors_exclude",
		Passed:   len(found) == 0,
		Expected: unwanted,
		Actual:   s.AuthorsSeen,
		Message:  "unexpected authors: " + strings.Join(found, ", "),
	}
}

// AssertSkillsLoaded checks that all expected skills were loaded.
func AssertSkillsLoaded(s *TraceSnapshot, want ...string) AssertionResult {
	var missing []string
	for _, name := range want {
		if !contains(s.SkillsLoaded, name) {
			missing = append(missing, name)
		}
	}
	return AssertionResult{
		Name:     "skills_loaded",
		Passed:   len(missing) == 0,
		Expected: want,
		Actual:   s.SkillsLoaded,
		Message:  "missing skills: " + strings.Join(missing, ", "),
	}
}

// AssertSkillsExcluded checks that none of unwanted skills were loaded.
func AssertSkillsExcluded(s *TraceSnapshot, unwanted ...string) AssertionResult {
	var found []string
	for _, name := range unwanted {
		if contains(s.SkillsLoaded, name) {
			found = append(found, name)
		}
	}
	return AssertionResult{
		Name:     "skills_excluded",
		Passed:   len(found) == 0,
		Expected: unwanted,
		Actual:   s.SkillsLoaded,
		Message:  "unexpected skills loaded: " + strings.Join(found, ", "),
	}
}

// AssertToolSearchCalls checks the minimum number of tool_search events.
func AssertToolSearchCalls(s *TraceSnapshot, minWant int) AssertionResult {
	return AssertionResult{
		Name:     "tool_search_calls",
		Passed:   len(s.ToolSearchCalls) >= minWant,
		Expected: minWant,
		Actual:   len(s.ToolSearchCalls),
		Message:  "tool_search call count",
	}
}

// AssertTokensPositive requires positive total token accounting on LLM cases.
func AssertTokensPositive(s *TraceSnapshot) AssertionResult {
	return AssertionResult{
		Name:     "tokens_positive",
		Passed:   s.TotalTokens > 0,
		Expected: "> 0",
		Actual:   s.TotalTokens,
		Message:  "LLM case must record positive token usage",
	}
}

// AllPassed reports whether every assertion passed.
func AllPassed(results []AssertionResult) bool {
	for _, result := range results {
		if !result.Passed {
			return false
		}
	}
	return true
}

func toolNames(s *TraceSnapshot) []string {
	names := make([]string, 0, len(s.ToolCalls))
	for _, call := range s.ToolCalls {
		names = append(names, call.Name)
	}
	return names
}

func stripJSONFences(s string) string {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "```json")
	trimmed = strings.TrimPrefix(trimmed, "```JSON")
	trimmed = strings.TrimPrefix(trimmed, "```")
	trimmed = strings.TrimSuffix(trimmed, "```")
	return strings.TrimSpace(trimmed)
}

// AssertExactText requires the trimmed final answer to equal want.
func AssertExactText(s *TraceSnapshot, want string) AssertionResult {
	got := strings.TrimSpace(s.FinalAnswer)
	return AssertionResult{
		Name:     "exact_text",
		Passed:   got == strings.TrimSpace(want),
		Expected: want,
		Actual:   got,
		Message:  "whole final answer must match",
	}
}

// AssertContainsAny requires at least one token to appear case-insensitively.
func AssertContainsAny(s *TraceSnapshot, tokens ...string) AssertionResult {
	answer := strings.ToLower(s.FinalAnswer)
	for _, token := range tokens {
		if strings.Contains(answer, strings.ToLower(token)) {
			return AssertionResult{
				Name:     "contains_any",
				Passed:   true,
				Expected: tokens,
				Actual:   s.FinalAnswer,
				Message:  "matched " + token,
			}
		}
	}
	return AssertionResult{
		Name:     "contains_any",
		Passed:   false,
		Expected: tokens,
		Actual:   s.FinalAnswer,
		Message:  "none of the expected tokens appeared",
	}
}

// AssertGraphNodesExact checks that every expected graph node ID executed
// using exact node ID matching rather than suffix matching.
func AssertGraphNodesExact(s *TraceSnapshot, want ...string) AssertionResult {
	var missing []string
	for _, name := range want {
		if !contains(s.GraphNodesExecuted, name) {
			missing = append(missing, name)
		}
	}
	return AssertionResult{
		Name:     "graph_nodes_exact",
		Passed:   len(missing) == 0,
		Expected: want,
		Actual:   s.GraphNodesExecuted,
		Message:  "missing exact graph nodes: " + strings.Join(missing, ", "),
	}
}

// AssertGraphNodes checks that every expected graph node executed.
func AssertGraphNodes(s *TraceSnapshot, want ...string) AssertionResult {
	var missing []string
	for _, name := range want {
		if !hasGraphNode(s.GraphNodesExecuted, name) {
			missing = append(missing, name)
		}
	}
	return AssertionResult{
		Name:     "graph_nodes",
		Passed:   len(missing) == 0,
		Expected: want,
		Actual:   s.GraphNodesExecuted,
		Message:  "missing graph nodes: " + strings.Join(missing, ", "),
	}
}

// AssertGraphNodesAbsent checks that none of the unwanted graph nodes executed.
func AssertGraphNodesAbsent(s *TraceSnapshot, unwanted ...string) AssertionResult {
	var found []string
	for _, name := range unwanted {
		if hasGraphNode(s.GraphNodesExecuted, name) {
			found = append(found, name)
		}
	}
	return AssertionResult{
		Name:     "graph_nodes_absent",
		Passed:   len(found) == 0,
		Expected: unwanted,
		Actual:   s.GraphNodesExecuted,
		Message:  "unexpected graph nodes: " + strings.Join(found, ", "),
	}
}

// AssertGraphNodesAbsentExact checks that none of the unwanted full node IDs
// executed, without suffix matching.
func AssertGraphNodesAbsentExact(s *TraceSnapshot, unwanted ...string) AssertionResult {
	var found []string
	for _, name := range unwanted {
		if contains(s.GraphNodesExecuted, name) {
			found = append(found, name)
		}
	}
	return AssertionResult{
		Name:     "graph_nodes_absent_exact",
		Passed:   len(found) == 0,
		Expected: unwanted,
		Actual:   s.GraphNodesExecuted,
		Message:  "unexpected exact graph nodes: " + strings.Join(found, ", "),
	}
}

func hasGraphNode(nodes []string, want string) bool {
	for _, node := range nodes {
		if node == want || strings.HasSuffix(node, "/"+want) {
			return true
		}
	}
	return false
}

func resolveIndex(n, idx int) int {
	if n == 0 {
		return -1
	}
	if idx < 0 {
		idx = n + idx
	}
	if idx < 0 || idx >= n {
		return -1
	}
	return idx
}

func jsonContainsSubset(raw string, want map[string]any) bool {
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		return false
	}
	return mapContainsSubset(got, want)
}

func mapContainsSubset(got, want map[string]any) bool {
	for k, wv := range want {
		gv, ok := got[k]
		if !ok {
			return false
		}
		if !valueMatches(gv, wv) {
			return false
		}
	}
	return true
}

func valueMatches(got, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		gm, ok := got.(map[string]any)
		return ok && mapContainsSubset(gm, w)
	case string:
		gs, ok := got.(string)
		return ok && gs == w
	case int:
		gf, ok := asFloat(got)
		return ok && math.Abs(gf-float64(w)) < 1e-6
	case int64:
		gf, ok := asFloat(got)
		return ok && math.Abs(gf-float64(w)) < 1e-6
	case float64:
		gf, ok := asFloat(got)
		return ok && math.Abs(gf-w) < 1e-6
	case bool:
		gb, ok := got.(bool)
		return ok && gb == w
	default:
		return reflect.DeepEqual(got, want)
	}
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}
