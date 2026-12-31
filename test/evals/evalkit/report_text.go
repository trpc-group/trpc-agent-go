//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"fmt"
	"sort"
	"strings"
)

// Failure is the compact failure view consumed by terminal and CI summaries.
type Failure struct {
	Case        CaseSpec
	Trial       int
	Status      Status
	Message     string
	Assertions  []AssertionResult
	ToolCalls   []ToolCallRecord
	FinalAnswer string
}

func caseLabel(spec CaseSpec) (name, scene string) {
	name = spec.Name
	if name == "" {
		name = spec.ID
	}
	scene = spec.Scenario
	if scene == "" {
		scene = spec.Notes
	}
	return name, scene
}

func mainlineLabel(name string) string {
	return MainlineTitle(Mainline(name))
}

func layerLabel(layer Layer) string {
	if layer == LayerContract {
		return "contract"
	}
	return "behavior"
}

func caseResultLabel(c CaseSummary) string {
	switch {
	case c.Failed > 0:
		return "FAIL"
	case c.Timeout > 0:
		return "TIMEOUT"
	case c.InfraError > 0:
		return "INFRA"
	case c.Missing > 0:
		return "MISSING"
	case c.Skipped > 0 && c.Passed == 0:
		return "SKIP"
	case c.PlannedTrials > 0 && c.Passed == c.PlannedTrials:
		return "PASS"
	default:
		return "FAIL"
	}
}

// CollectFailures returns non-passing trials with enough detail for a compact
// failure section. Skipped capability cases are not failures.
func CollectFailures(trials []TrialResult) []Failure {
	var out []Failure
	for _, tr := range trials {
		if tr.Status == StatusPassed || tr.Status == StatusSkippedCapability {
			continue
		}
		out = append(out, Failure{
			Case:        tr.Case,
			Trial:       tr.Trial,
			Status:      tr.Status,
			Message:     tr.ErrorMessage,
			Assertions:  tr.Assertions,
			ToolCalls:   tr.Trace.ToolCalls,
			FinalAnswer: tr.Trace.FinalAnswer,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Case.Mainline != out[j].Case.Mainline {
			return MainlineOrder(out[i].Case.Mainline) < MainlineOrder(out[j].Case.Mainline)
		}
		if out[i].Case.ID != out[j].Case.ID {
			return out[i].Case.ID < out[j].Case.ID
		}
		return out[i].Trial < out[j].Trial
	})
	return out
}

// RenderText renders the Deep-Agents-style plain-text summary.
func RenderText(report SuiteReport, failures []Failure) string {
	var b strings.Builder
	fmt.Fprintf(&b, "quickeval summary\n")
	fmt.Fprintf(&b, "created_at: %s\n", report.GeneratedAt.Format("2006-01-02T15:04:05Z07:00"))
	fmt.Fprintf(&b, "model: %s\n", report.Model)
	fmt.Fprintf(&b, "results: %d passed, %d failed, %d infra, %d timeout, %d skipped, %d missing (total=%d)\n",
		report.StatusCounts[StatusPassed], report.StatusCounts[StatusFailed],
		report.StatusCounts[StatusInfraError], report.StatusCounts[StatusTimeout],
		report.StatusCounts[StatusSkippedCapability],
		report.StatusCounts[StatusMissing], report.PlannedTrials)
	fmt.Fprintf(&b, "correctness: %.4f\n", report.Correctness)

	if len(report.Layers) > 0 {
		fmt.Fprintf(&b, "--------------------------- per-layer ------------------------------------------\n")
		for _, layer := range report.Layers {
			fmt.Fprintf(&b, "  %s: %.2f (%d/%d), median %.4fs, models %v\n",
				layerLabel(layer.Name), layer.Correctness, layer.Passed, layer.Trials,
				layer.MedianDurationS, layer.Models)
		}
	}
	if len(report.Mainlines) > 1 {
		fmt.Fprintf(&b, "--------------------------- per-mainline correctness ---------------------------\n")
		for _, c := range report.Mainlines {
			fmt.Fprintf(&b, "  %s: %.2f (%d/%d)\n", mainlineLabel(c.Name), c.Correctness, c.Passed, c.Trials)
		}
	}
	fmt.Fprintf(&b, "step_ratio: %s\n", ratioText(report.StepRatio))
	fmt.Fprintf(&b, "tool_call_ratio: %s\n", ratioText(report.ToolRatio))
	fmt.Fprintf(&b, "unexpected_tool_calls: %d\n", report.UnexpectedToolCalls)
	fmt.Fprintf(&b, "solve_rate: %s\n", ratioText(report.SolveRate))
	fmt.Fprintf(&b, "overall_median_duration_s: %.4f\n", report.P50DurationS)

	if len(failures) == 0 {
		fmt.Fprintf(&b, "failures: none\n")
		return b.String()
	}
	fmt.Fprintf(&b, "--------------------------- failures ---------------------------\n")
	for _, f := range failures {
		name, scene := caseLabel(f.Case)
		fmt.Fprintf(&b, "case: %s (%s, trial %d)\n", name, f.Case.ID, f.Trial)
		if scene != "" {
			fmt.Fprintf(&b, "  scenario: %s\n", scene)
		}
		fmt.Fprintf(&b, "  status: %s\n", f.Status)
		if f.Message != "" {
			fmt.Fprintf(&b, "  message: %s\n", oneLine(f.Message))
		}
		for _, a := range f.Assertions {
			if a.Passed {
				continue
			}
			fmt.Fprintf(&b, "  assertion: %s: %s\n", a.Name, oneLine(a.Message))
		}
		if len(f.ToolCalls) > 0 {
			fmt.Fprintf(&b, "  trajectory:\n")
			for _, call := range f.ToolCalls {
				result := compact(call.Result, 120)
				if result == "" {
					result = compact(call.Error, 120)
				}
				fmt.Fprintf(&b, "    - %s(%s) -> %s\n", call.Name, compact(call.Arguments, 80), result)
			}
		}
		if f.FinalAnswer != "" {
			fmt.Fprintf(&b, "  final: %s\n", compact(f.FinalAnswer, 180))
		}
	}
	return b.String()
}

// RenderJobSummary renders a GitHub Actions / BKCI-friendly Markdown summary.
func RenderJobSummary(report SuiteReport, failures []Failure) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Quick Evals Summary (`%s`)\n\n", report.Model)
	fmt.Fprintf(&b, "- results: **%d passed / %d failed / %d infra / %d timeout / %d skipped / %d missing / %d total**\n",
		report.StatusCounts[StatusPassed], report.StatusCounts[StatusFailed],
		report.StatusCounts[StatusInfraError], report.StatusCounts[StatusTimeout],
		report.StatusCounts[StatusSkippedCapability], report.StatusCounts[StatusMissing],
		report.PlannedTrials)
	fmt.Fprintf(&b, "- correctness: **%.2f%%**\n", report.Correctness*100)
	fmt.Fprintf(&b, "- coverage: **%.1f%%** (%d/%d)\n", report.Coverage*100, report.CompletedTrials, report.PlannedTrials)
	fmt.Fprintf(&b, "- pass@k: %.2f | pass^k: %.2f\n", report.PassAtK, report.PassK)
	fmt.Fprintf(&b, "- step_ratio: %s | tool_call_ratio: %s | solve_rate: %s\n\n",
		ratioText(report.StepRatio), ratioText(report.ToolRatio), ratioText(report.SolveRate))

	if len(report.Mainlines) > 1 {
		b.WriteString("### Per-mainline correctness\n\n")
		b.WriteString("| Mainline | Correctness | Passed/Total |\n|---|---:|---:|\n")
		for _, c := range report.Mainlines {
			fmt.Fprintf(&b, "| %s | %.2f | %d/%d |\n", mainlineLabel(c.Name), c.Correctness, c.Passed, c.Trials)
		}
		b.WriteString("\n")
	}
	b.WriteString("### Cases\n\n<details><summary>Expand case details</summary>\n\n")
	b.WriteString("| Case | Mainline | Layer | Result | p50 | Tokens | Steps/Tools |\n|---|---|---|---|---:|---:|---:|\n")
	for _, c := range report.Cases {
		name := c.Name
		if name == "" {
			name = c.ID
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %.2fs | %.0f | %.1f/%.1f |\n",
			name, mainlineLabel(c.Mainline), layerLabel(c.Layer), caseResultLabel(c), c.P50DurationS, c.AvgTokens, c.AvgSteps, c.AvgTools)
	}
	b.WriteString("\n</details>\n")
	if len(failures) > 0 {
		b.WriteString("\n### Failures\n\n")
		for _, f := range failures {
			name, _ := caseLabel(f.Case)
			fmt.Fprintf(&b, "- **%s** (`%s`): %s\n", name, f.Case.ID, oneLine(f.Message))
		}
	}
	return b.String()
}

// AggregateJSON returns the N-trial aggregate for trials_summary.json.
func AggregateJSON(report SuiteReport) *TrialAggregate { return report.Aggregate }

func ratioText(v *float64) string {
	if v == nil {
		return "N/A"
	}
	return fmt.Sprintf("%.4f", *v)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

func compact(s string, n int) string {
	s = strings.ReplaceAll(s, "\\n", " ")
	s = strings.ReplaceAll(s, "\\t", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return truncate(oneLine(s), n)
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "..."
}
