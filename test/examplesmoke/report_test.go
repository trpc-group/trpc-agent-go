//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package examplesmoke

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type smokeStatus string

const (
	smokeStatusPassed  smokeStatus = "passed"
	smokeStatusFailed  smokeStatus = "failed"
	smokeStatusTimeout smokeStatus = "timeout"
	smokeStatusSkipped smokeStatus = "skipped"
)

type smokeMode string

const (
	smokeModeOffline smokeMode = "offline"
	smokeModeLive    smokeMode = "live"
	smokeModeDeps    smokeMode = "deps"
)

const (
	smokeReportTextName  = "report.txt"
	smokeJobSummaryName  = "job-summary.md"
	smokeSummaryJSONName = "summary.json"
	smokeOutEnvVar       = "EXAMPLESMOKE_OUT"
)

// smokeToolStep captures one paired model tool call and its subsequent tool
// result observed through the recording proxy.
type smokeToolStep struct {
	CallID    string `json:"callId,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
	Result    string `json:"result,omitempty"`
}

// smokeScenarioResult is the recorded outcome of one examplesmoke scenario.
type smokeScenarioResult struct {
	Name         string          `json:"name"`
	Group        string          `json:"group"`
	Mode         smokeMode       `json:"mode"`
	Entries      []string        `json:"entries"`
	Status       smokeStatus     `json:"status"`
	SkipReason   string          `json:"skipReason,omitempty"`
	Model        string          `json:"model,omitempty"`
	DurationS    float64         `json:"durationS"`
	ProxyCalls   int             `json:"proxyExchanges"`
	ToolCalls    []smokeToolStep `json:"toolCalls,omitempty"`
	FinalAnswer  string          `json:"finalAnswer,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
	ProxySummary string          `json:"proxySummary,omitempty"`
	OutputTail   string          `json:"outputTail,omitempty"`
	StartedAt    time.Time       `json:"startedAt,omitempty"`
	EndedAt      time.Time       `json:"endedAt,omitempty"`
}

// smokeModeSummary aggregates results for one execution mode (offline/live/deps).
type smokeModeSummary struct {
	Mode            smokeMode `json:"mode"`
	Executed        int       `json:"executed"`
	Passed          int       `json:"passed"`
	Failed          int       `json:"failed"`
	Timeout         int       `json:"timeout"`
	Skipped         int       `json:"skipped"`
	Correctness     float64   `json:"correctness"`
	MedianDurationS float64   `json:"medianDurationS"`
	Models          []string  `json:"models,omitempty"`
}

// smokeGroupSummary aggregates results for one scenario group.
type smokeGroupSummary struct {
	Name            string  `json:"name"`
	Executed        int     `json:"executed"`
	Passed          int     `json:"passed"`
	Failed          int     `json:"failed"`
	Timeout         int     `json:"timeout"`
	Skipped         int     `json:"skipped"`
	Correctness     float64 `json:"correctness"`
	MedianDurationS float64 `json:"medianDurationS"`
}

// smokeReport is the complete machine- and human-readable examplesmoke summary.
type smokeReport struct {
	SchemaVersion  int                   `json:"schemaVersion"`
	GeneratedAt    time.Time             `json:"generatedAt"`
	Model          string                `json:"model"`
	StatusCounts   map[smokeStatus]int   `json:"statusCounts"`
	Executed       int                   `json:"executed"`
	Total          int                   `json:"total"`
	Correctness    float64               `json:"correctness"`
	P50DurationS   float64               `json:"p50DurationS"`
	ProxyExchanges int                   `json:"proxyExchanges"`
	ToolCalls      int                   `json:"toolCalls"`
	Modes          []smokeModeSummary    `json:"modes"`
	Groups         []smokeGroupSummary   `json:"groups"`
	Scenarios      []smokeScenarioResult `json:"scenarios"`
	Failures       []smokeScenarioResult `json:"failures,omitempty"`
}

// scenarioCapture accumulates failure and diagnostic context for one scenario
// execution without altering existing scenario function signatures.
type scenarioCapture struct {
	mu           sync.Mutex
	timedOut     bool
	errorMessage string
	lastOutput   string
	skipReason   string
}

func (c *scenarioCapture) recordError(msg string, timedOut bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if timedOut {
		c.timedOut = true
	}
	if c.errorMessage == "" && strings.TrimSpace(msg) != "" {
		c.errorMessage = strings.TrimSpace(msg)
	}
}

func (c *scenarioCapture) recordOutput(out string) {
	if c == nil || strings.TrimSpace(out) == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastOutput = out
}

func (c *scenarioCapture) recordSkip(reason string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.skipReason = reason
}

func (c *scenarioCapture) snapshot() (timedOut bool, errMsg, lastOut, skipReason string) {
	if c == nil {
		return false, "", "", ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timedOut, c.errorMessage, c.lastOutput, c.skipReason
}

// smokeReportCollector collects per-scenario outcomes during TestExamples.
type smokeReportCollector struct {
	mu      sync.Mutex
	order   []string
	results map[string]smokeScenarioResult
}

func (rc *smokeReportCollector) record(res smokeScenarioResult) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.results == nil {
		rc.results = make(map[string]smokeScenarioResult)
	}
	if _, exists := rc.results[res.Name]; !exists {
		rc.order = append(rc.order, res.Name)
	}
	rc.results[res.Name] = res
}

func (rc *smokeReportCollector) downgradeIfSubtestFailed(name string, subtestPassed bool) {
	if subtestPassed {
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	res, ok := rc.results[name]
	if !ok || res.Status != smokeStatusPassed {
		return
	}
	res.Status = smokeStatusFailed
	if res.ErrorMessage == "" {
		res.ErrorMessage = "subtest failed after scenario completed (e.g. data race or cleanup failure)"
	}
	rc.results[name] = res
}

func (rc *smokeReportCollector) build(now time.Time) smokeReport {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	list := make([]smokeScenarioResult, 0, len(rc.order))
	for _, name := range rc.order {
		list = append(list, rc.results[name])
	}
	return summarizeSmoke(list, now)
}

func scenarioMode(s scenario) smokeMode {
	if s.deps {
		return smokeModeDeps
	}
	if s.live {
		return smokeModeLive
	}
	return smokeModeOffline
}

func smokeModeOrder(m smokeMode) int {
	switch m {
	case smokeModeOffline:
		return 0
	case smokeModeLive:
		return 1
	case smokeModeDeps:
		return 2
	default:
		return 3
	}
}

func extractProxyEvidence(p *recordingProxy) (modelName string, exchangesCount int, toolSteps []smokeToolStep, finalAnswer string, summary string) {
	if p == nil {
		return "", 0, nil, "", ""
	}
	p.WaitIdle()
	exs := p.Exchanges()
	exchangesCount = len(exs)
	if exchangesCount == 0 {
		return "", 0, nil, "", ""
	}
	summary = p.Summary()

	var chatExs []recordedExchange
	for _, ex := range exs {
		if ex.Kind == "chat" || ex.Kind == "responses" {
			chatExs = append(chatExs, ex)
		}
		if modelName == "" && (ex.Kind == "chat" || ex.Kind == "responses") {
			if m := strings.TrimSpace(ex.ForwardedModel); m != "" {
				modelName = m
			} else if m := strings.TrimSpace(ex.RequestModel); m != "" {
				modelName = m
			}
		}
	}

	for i, ex := range chatExs {
		if text := strings.TrimSpace(redactSensitive(ex.AssistantText, p.chatKey, p.embedKey)); text != "" {
			finalAnswer = text
		}
		for _, tc := range ex.ToolCalls {
			if tc.Name == "" {
				continue
			}
			var resultText string
			for j := i + 1; j < len(chatExs); j++ {
				if msg, ok := findExactToolResultMessage(chatExs[j].Messages, tc.ID); ok {
					resultText = redactSensitive(msg.Content, p.chatKey, p.embedKey)
					break
				}
			}
			toolSteps = append(toolSteps, smokeToolStep{
				CallID:    tc.ID,
				Name:      tc.Name,
				Arguments: redactSensitive(tc.Arguments, p.chatKey, p.embedKey),
				Result:    resultText,
			})
		}
	}
	return modelName, exchangesCount, toolSteps, finalAnswer, summary
}

func summarizeSmoke(results []smokeScenarioResult, now time.Time) smokeReport {
	report := smokeReport{
		SchemaVersion: 1,
		GeneratedAt:   now.UTC(),
		StatusCounts: map[smokeStatus]int{
			smokeStatusPassed:  0,
			smokeStatusFailed:  0,
			smokeStatusTimeout: 0,
			smokeStatusSkipped: 0,
		},
		Total:     len(results),
		Scenarios: append([]smokeScenarioResult(nil), results...),
	}

	modeBuckets := make(map[smokeMode][]smokeScenarioResult)
	groupBuckets := make(map[string][]smokeScenarioResult)
	var execDurations []float64
	liveModels := make(map[string]struct{})
	hasOffline := false

	for _, r := range results {
		report.StatusCounts[r.Status]++
		modeBuckets[r.Mode] = append(modeBuckets[r.Mode], r)
		groupBuckets[r.Group] = append(groupBuckets[r.Group], r)

		if r.Status != smokeStatusSkipped {
			report.Executed++
			execDurations = append(execDurations, r.DurationS)
			report.ProxyExchanges += r.ProxyCalls
			report.ToolCalls += len(r.ToolCalls)
			if r.Model == "" || r.Model == string(smokeModeOffline) {
				if r.Mode == smokeModeOffline {
					hasOffline = true
				}
			} else {
				liveModels[r.Model] = struct{}{}
			}
		}
		if r.Status == smokeStatusFailed || r.Status == smokeStatusTimeout {
			report.Failures = append(report.Failures, r)
		}
	}

	report.Correctness = smokeRatio(report.StatusCounts[smokeStatusPassed], report.Executed)
	report.P50DurationS = smokeMedian(execDurations)
	report.Model = resolveSmokeModelLabel(liveModels, hasOffline)

	for mode, bucket := range modeBuckets {
		ms := smokeModeSummary{Mode: mode}
		var durs []float64
		modelSet := make(map[string]struct{})
		for _, r := range bucket {
			switch r.Status {
			case smokeStatusPassed:
				ms.Passed++
				ms.Executed++
			case smokeStatusFailed:
				ms.Failed++
				ms.Executed++
			case smokeStatusTimeout:
				ms.Timeout++
				ms.Executed++
			case smokeStatusSkipped:
				ms.Skipped++
			}
			if r.Status != smokeStatusSkipped {
				durs = append(durs, r.DurationS)
				m := r.Model
				if m == "" {
					m = string(r.Mode)
				}
				modelSet[m] = struct{}{}
			}
		}
		if ms.Executed == 0 {
			continue
		}
		ms.Correctness = smokeRatio(ms.Passed, ms.Executed)
		ms.MedianDurationS = smokeMedian(durs)
		for m := range modelSet {
			ms.Models = append(ms.Models, m)
		}
		sort.Strings(ms.Models)
		report.Modes = append(report.Modes, ms)
	}
	sort.Slice(report.Modes, func(i, j int) bool {
		return smokeModeOrder(report.Modes[i].Mode) < smokeModeOrder(report.Modes[j].Mode)
	})

	for name, bucket := range groupBuckets {
		gs := smokeGroupSummary{Name: name}
		var durs []float64
		for _, r := range bucket {
			switch r.Status {
			case smokeStatusPassed:
				gs.Passed++
				gs.Executed++
			case smokeStatusFailed:
				gs.Failed++
				gs.Executed++
			case smokeStatusTimeout:
				gs.Timeout++
				gs.Executed++
			case smokeStatusSkipped:
				gs.Skipped++
			}
			if r.Status != smokeStatusSkipped {
				durs = append(durs, r.DurationS)
			}
		}
		if gs.Executed == 0 {
			continue
		}
		gs.Correctness = smokeRatio(gs.Passed, gs.Executed)
		gs.MedianDurationS = smokeMedian(durs)
		report.Groups = append(report.Groups, gs)
	}
	sort.Slice(report.Groups, func(i, j int) bool {
		return report.Groups[i].Name < report.Groups[j].Name
	})

	sort.SliceStable(report.Failures, func(i, j int) bool {
		if report.Failures[i].Group != report.Failures[j].Group {
			return report.Failures[i].Group < report.Failures[j].Group
		}
		return report.Failures[i].Name < report.Failures[j].Name
	})

	return report
}

func resolveSmokeModelLabel(liveModels map[string]struct{}, hasOffline bool) string {
	names := make([]string, 0, len(liveModels))
	for m := range liveModels {
		names = append(names, m)
	}
	sort.Strings(names)
	switch {
	case len(names) == 0 && hasOffline:
		return "offline"
	case len(names) == 0:
		return "none"
	case len(names) == 1 && !hasOffline:
		return names[0]
	case len(names) == 1 && hasOffline:
		return names[0] + " (+offline)"
	default:
		return "mixed"
	}
}

// renderSmokeText renders the quickeval-style plain-text summary report.
func renderSmokeText(report smokeReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "examplesmoke summary\n")
	fmt.Fprintf(&b, "created_at: %s\n", report.GeneratedAt.Format("2006-01-02T15:04:05Z07:00"))
	fmt.Fprintf(&b, "model: %s\n", report.Model)
	fmt.Fprintf(&b, "results: %d passed, %d failed, %d timeout, %d skipped (executed=%d, total=%d)\n",
		report.StatusCounts[smokeStatusPassed],
		report.StatusCounts[smokeStatusFailed],
		report.StatusCounts[smokeStatusTimeout],
		report.StatusCounts[smokeStatusSkipped],
		report.Executed,
		report.Total)
	fmt.Fprintf(&b, "correctness: %.4f\n", report.Correctness)

	if len(report.Modes) > 0 {
		fmt.Fprintf(&b, "--------------------------- per-mode -------------------------------------------\n")
		for _, m := range report.Modes {
			fmt.Fprintf(&b, "  %s: %.2f (%d/%d), median %.4fs, models %v\n",
				m.Mode, m.Correctness, m.Passed, m.Executed, m.MedianDurationS, m.Models)
		}
	}
	if len(report.Groups) > 0 {
		fmt.Fprintf(&b, "--------------------------- per-group correctness ------------------------------\n")
		for _, g := range report.Groups {
			fmt.Fprintf(&b, "  %s: %.2f (%d/%d)\n", g.Name, g.Correctness, g.Passed, g.Executed)
		}
	}
	fmt.Fprintf(&b, "proxy_exchanges: %d\n", report.ProxyExchanges)
	fmt.Fprintf(&b, "tool_calls: %d\n", report.ToolCalls)
	fmt.Fprintf(&b, "overall_median_duration_s: %.4f\n", report.P50DurationS)

	if len(report.Failures) == 0 {
		fmt.Fprintf(&b, "failures: none\n")
		return b.String()
	}
	fmt.Fprintf(&b, "--------------------------- failures ---------------------------\n")
	for _, f := range report.Failures {
		fmt.Fprintf(&b, "case: %s (group=%s, mode=%s)\n", f.Name, f.Group, f.Mode)
		if len(f.Entries) > 0 {
			fmt.Fprintf(&b, "  entries: %s\n", strings.Join(f.Entries, ", "))
		}
		fmt.Fprintf(&b, "  status: %s\n", f.Status)
		fmt.Fprintf(&b, "  duration_s: %.4f\n", f.DurationS)
		if f.ErrorMessage != "" {
			fmt.Fprintf(&b, "  message: %s\n", smokeOneLine(f.ErrorMessage))
		}
		if len(f.ToolCalls) > 0 {
			fmt.Fprintf(&b, "  trajectory:\n")
			for _, call := range f.ToolCalls {
				result := smokeCompact(call.Result, 120)
				if result == "" {
					result = "<no tool result observed>"
				}
				fmt.Fprintf(&b, "    - %s(%s) -> %s\n", call.Name, smokeCompact(call.Arguments, 80), result)
			}
		}
		if f.FinalAnswer != "" {
			fmt.Fprintf(&b, "  final: %s\n", smokeCompact(f.FinalAnswer, 180))
		} else if f.OutputTail != "" {
			fmt.Fprintf(&b, "  output: %s\n", smokeCompact(f.OutputTail, 180))
		}
	}
	return b.String()
}

// renderSmokeJobSummary renders a GitHub Actions / BKCI-friendly Markdown summary.
func renderSmokeJobSummary(report smokeReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Example Smoke Summary (`%s`)\n\n", report.Model)
	fmt.Fprintf(&b, "- results: **%d passed / %d failed / %d timeout / %d skipped** (executed=%d, total=%d)\n",
		report.StatusCounts[smokeStatusPassed],
		report.StatusCounts[smokeStatusFailed],
		report.StatusCounts[smokeStatusTimeout],
		report.StatusCounts[smokeStatusSkipped],
		report.Executed,
		report.Total)
	fmt.Fprintf(&b, "- correctness: **%.2f%%** (%d/%d)\n",
		report.Correctness*100, report.StatusCounts[smokeStatusPassed], report.Executed)
	fmt.Fprintf(&b, "- overall_median_duration_s: **%.4fs** | proxy_exchanges: **%d** | tool_calls: **%d**\n\n",
		report.P50DurationS, report.ProxyExchanges, report.ToolCalls)

	if len(report.Modes) > 0 {
		b.WriteString("### Per-mode\n\n")
		b.WriteString("| Mode | Correctness | Passed/Executed | Skipped | Median | Models |\n|---|---:|---:|---:|---:|---|\n")
		for _, m := range report.Modes {
			fmt.Fprintf(&b, "| %s | %.2f | %d/%d | %d | %.2fs | %s |\n",
				m.Mode, m.Correctness, m.Passed, m.Executed, m.Skipped, m.MedianDurationS, strings.Join(m.Models, ", "))
		}
		b.WriteString("\n")
	}

	if len(report.Groups) > 0 {
		b.WriteString("### Per-group correctness\n\n")
		b.WriteString("| Group | Correctness | Passed/Executed | Skipped | Median |\n|---|---:|---:|---:|---:|\n")
		for _, g := range report.Groups {
			fmt.Fprintf(&b, "| %s | %.2f | %d/%d | %d | %.2fs |\n",
				g.Name, g.Correctness, g.Passed, g.Executed, g.Skipped, g.MedianDurationS)
		}
		b.WriteString("\n")
	}

	b.WriteString("### Scenarios\n\n<details><summary>Expand scenario details</summary>\n\n")
	b.WriteString("| Scenario | Group | Mode | Entries | Result | Duration | Exchanges | ToolCalls |\n|---|---|---|---|---|---:|---:|---:|\n")
	for _, s := range report.Scenarios {
		fmt.Fprintf(&b, "| %s | %s | %s | `%s` | %s | %.2fs | %d | %d |\n",
			s.Name, s.Group, s.Mode, strings.Join(s.Entries, ", "),
			smokeStatusBadge(s.Status), s.DurationS, s.ProxyCalls, len(s.ToolCalls))
	}
	b.WriteString("\n</details>\n")

	if len(report.Failures) > 0 {
		b.WriteString("\n### Failures\n\n")
		for _, f := range report.Failures {
			msg := smokeOneLine(f.ErrorMessage)
			if msg == "" {
				msg = string(f.Status)
			}
			fmt.Fprintf(&b, "- **%s** (`%s`, %s): %s\n", f.Name, f.Group, f.Mode, msg)
		}
	}
	return b.String()
}

func smokeStatusBadge(st smokeStatus) string {
	switch st {
	case smokeStatusPassed:
		return "PASS"
	case smokeStatusFailed:
		return "FAIL"
	case smokeStatusTimeout:
		return "TIMEOUT"
	case smokeStatusSkipped:
		return "SKIP"
	default:
		return strings.ToUpper(string(st))
	}
}

func resolveSmokeOutDir(flagVal string) string {
	out := strings.TrimSpace(flagVal)
	if out == "" {
		out = strings.TrimSpace(os.Getenv(smokeOutEnvVar))
	}
	if out == "" {
		return ""
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return out
	}
	return abs
}

func writeSmokeReports(outDir string, report smokeReport, text string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create report dir: %w", err)
	}
	if err := writeAtomicFile(filepath.Join(outDir, smokeReportTextName), []byte(text)); err != nil {
		return err
	}
	if err := writeAtomicFile(filepath.Join(outDir, smokeJobSummaryName), []byte(renderSmokeJobSummary(report))); err != nil {
		return err
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal summary json: %w", err)
	}
	return writeAtomicFile(filepath.Join(outDir, smokeSummaryJSONName), data)
}

func writeAtomicFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".smoke-report-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp for %s: %w", filepath.Base(path), err)
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close %s: %w", filepath.Base(path), err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", filepath.Base(path), err)
	}
	return nil
}

func smokeRatio(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func smokeMedian(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	v := (sorted[mid-1] + sorted[mid]) / 2
	if math.IsNaN(v) {
		return 0
	}
	return v
}

func smokeOneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

func smokeCompact(s string, n int) string {
	s = strings.ReplaceAll(s, "\\n", " ")
	s = strings.ReplaceAll(s, "\\t", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = smokeOneLine(s)
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "..."
}

func TestSmokeReportSummarizeRenderAndWrite(t *testing.T) {
	now := time.Date(2026, 12, 10, 7, 30, 0, 0, time.UTC)
	results := []smokeScenarioResult{
		{
			Name:      "graph_join",
			Group:     "graph",
			Mode:      smokeModeOffline,
			Entries:   []string{"graph/join_edge"},
			Status:    smokeStatusPassed,
			Model:     "offline",
			DurationS: 0.40,
		},
		{
			Name:       "tool_retry",
			Group:      "tool",
			Mode:       smokeModeLive,
			Entries:    []string{"llmagent_tool_call_retry"},
			Status:     smokeStatusPassed,
			Model:      "glm-5.0",
			DurationS:  2.20,
			ProxyCalls: 2,
			ToolCalls: []smokeToolStep{
				{CallID: "c1", Name: "get_weather", Arguments: `{"location":"Shanghai"}`, Result: `{"forecast":"sunny"}`},
			},
			FinalAnswer: "Shanghai is sunny.",
		},
		{
			Name:         "team_coord",
			Group:        "multiagent",
			Mode:         smokeModeLive,
			Entries:      []string{"team/coord"},
			Status:       smokeStatusFailed,
			Model:        "glm-5.0",
			DurationS:    3.60,
			ProxyCalls:   3,
			ErrorMessage: "expected member delegation result in output",
			ToolCalls: []smokeToolStep{
				{CallID: "c2", Name: "solution_designer", Arguments: `{"request":"spec"}`, Result: `{"code":"SPEC-1"}`},
			},
			FinalAnswer: "partial reply",
		},
		{
			Name:       "eval_mysql",
			Group:      "deps",
			Mode:       smokeModeDeps,
			Entries:    []string{"evaluation/mysql"},
			Status:     smokeStatusSkipped,
			SkipReason: "deps_disabled",
		},
	}

	report := summarizeSmoke(results, now)
	if report.Executed != 3 || report.Total != 4 {
		t.Fatalf("executed/total = %d/%d, want 3/4", report.Executed, report.Total)
	}
	if report.StatusCounts[smokeStatusPassed] != 2 || report.StatusCounts[smokeStatusFailed] != 1 || report.StatusCounts[smokeStatusSkipped] != 1 {
		t.Fatalf("unexpected status counts: %+v", report.StatusCounts)
	}
	if math.Abs(report.Correctness-2.0/3.0) > 1e-6 {
		t.Fatalf("correctness = %.4f, want 0.6667", report.Correctness)
	}
	if report.Model != "glm-5.0 (+offline)" {
		t.Fatalf("model = %q, want glm-5.0 (+offline)", report.Model)
	}
	if report.ProxyExchanges != 5 || report.ToolCalls != 2 {
		t.Fatalf("exchanges/tools = %d/%d, want 5/2", report.ProxyExchanges, report.ToolCalls)
	}
	if len(report.Modes) != 2 {
		t.Fatalf("expected 2 executed modes (offline, live), got %+v", report.Modes)
	}

	text := renderSmokeText(report)
	for _, want := range []string{
		"examplesmoke summary",
		"results: 2 passed, 1 failed, 0 timeout, 1 skipped (executed=3, total=4)",
		"--------------------------- per-mode -------------------------------------------",
		"offline: 1.00 (1/1)",
		"live: 0.50 (1/2)",
		"--------------------------- per-group correctness ------------------------------",
		"graph: 1.00 (1/1)",
		"multiagent: 0.00 (0/1)",
		"tool: 1.00 (1/1)",
		"--------------------------- failures ---------------------------",
		"case: team_coord (group=multiagent, mode=live)",
		"message: expected member delegation result in output",
		`- solution_designer({"request":"spec"}) -> {"code":"SPEC-1"}`,
		"final: partial reply",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("report.txt missing %q:\n%s", want, text)
		}
	}

	outDir := t.TempDir()
	if err := writeSmokeReports(outDir, report, text); err != nil {
		t.Fatalf("writeSmokeReports: %v", err)
	}
	for _, name := range []string{smokeReportTextName, smokeJobSummaryName, smokeSummaryJSONName} {
		data, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil || len(data) == 0 {
			t.Fatalf("expected non-empty %s, err=%v len=%d", name, err, len(data))
		}
	}
	rawJSON, err := os.ReadFile(filepath.Join(outDir, smokeSummaryJSONName))
	if err != nil {
		t.Fatal(err)
	}
	var decoded smokeReport
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("decode summary.json: %v", err)
	}
	if decoded.Executed != 3 || len(decoded.Failures) != 1 || decoded.Failures[0].Name != "team_coord" {
		t.Fatalf("unexpected decoded summary.json: %+v", decoded)
	}
}

func TestSmokeCollectorDowngradesPostSubtestFailure(t *testing.T) {
	var rc smokeReportCollector
	rc.record(smokeScenarioResult{
		Name:   "graph_join",
		Group:  "graph",
		Mode:   smokeModeOffline,
		Status: smokeStatusPassed,
	})
	rc.downgradeIfSubtestFailed("graph_join", false)
	report := rc.build(time.Now().UTC())
	if report.StatusCounts[smokeStatusFailed] != 1 || len(report.Failures) != 1 {
		t.Fatalf("expected downgraded failure, got %+v", report)
	}
}

func TestExtractProxyEvidencePairsToolRoundtripAndRedactsSecrets(t *testing.T) {
	p := &recordingProxy{
		chatKey: "sk-super-secret-token",
		exchanges: []recordedExchange{
			{
				Seq:            1,
				Kind:           "chat",
				StatusCode:     200,
				RequestModel:   "glm-5.0",
				ForwardedModel: "glm-5.0",
				ToolCalls: []recordedToolCall{
					{ID: "call-1", Name: "lookup", Arguments: `{"key":"sk-super-secret-token"}`},
				},
			},
			{
				Seq:            2,
				Kind:           "chat",
				StatusCode:     200,
				RequestModel:   "glm-5.0",
				ForwardedModel: "glm-5.0",
				Messages: []recordedMessage{
					{Role: "tool", ToolCallID: "call-1", Content: `{"ok":true,"echo":"sk-super-secret-token"}`},
				},
				AssistantText: "Final answer without sk-super-secret-token",
			},
		},
	}
	modelName, count, steps, finalAnswer, _ := extractProxyEvidence(p)
	if modelName != "glm-5.0" || count != 2 || len(steps) != 1 {
		t.Fatalf("model=%q count=%d steps=%+v", modelName, count, steps)
	}
	if strings.Contains(steps[0].Arguments, "sk-super-secret-token") ||
		strings.Contains(steps[0].Result, "sk-super-secret-token") ||
		strings.Contains(finalAnswer, "sk-super-secret-token") {
		t.Fatalf("secret leaked into proxy evidence: steps=%+v final=%q", steps, finalAnswer)
	}
	if !strings.Contains(steps[0].Result, `"ok":true`) {
		t.Fatalf("expected paired tool result, got %+v", steps[0])
	}
}
