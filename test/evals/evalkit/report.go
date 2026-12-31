//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	trialsDirName = "trials"
	// CatalogFileName is the --list output.
	CatalogFileName = "cases.jsonl"
	// SummaryJSONName is the machine-readable aggregate.
	SummaryJSONName = "summary.json"
	// SummaryMarkdownName is the human-readable aggregate.
	SummaryMarkdownName = "summary.md"
)

var catalogMu sync.Mutex

// TrialPath returns the deterministic artifact path for one trial.
func TrialPath(outDir, caseID, model string, trial int) string {
	name := fmt.Sprintf("%s__%s__t%d.json", sanitizeName(caseID), sanitizeName(model), trial)
	return filepath.Join(outDir, trialsDirName, name)
}

// WriteTrial atomically writes a trial artifact using a unique temporary file.
func WriteTrial(outDir string, tr TrialResult) (string, error) {
	path := TrialPath(outDir, tr.Case.ID, tr.Model, tr.Trial)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create trials dir: %w", err)
	}
	data, err := json.MarshalIndent(tr, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal trial: %w", err)
	}
	f, err := os.CreateTemp(dir, ".trial-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create trial temp: %w", err)
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("write trial: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("sync trial: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("close trial: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("rename trial: %w", err)
	}
	return path, nil
}

// LoadTrials reads every trial artifact under outDir/trials.
func LoadTrials(outDir string) ([]TrialResult, error) {
	dir := filepath.Join(outDir, trialsDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read trials directory: %w", err)
	}
	trials := make([]TrialResult, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		var tr TrialResult
		if err := json.Unmarshal(data, &tr); err != nil {
			return nil, fmt.Errorf("decode %s: %w", path, err)
		}
		if tr.Status == "expected_failure" { // Older trial reports used this status for failed assertions.
			tr.Status = StatusFailed
		}
		trials = append(trials, tr)
	}
	return trials, nil
}

// AppendCatalog appends one CaseSpec to cases.jsonl. Multiple test packages
// may call this concurrently in separate processes, so each record is written
// with a single O_APPEND write.
func AppendCatalog(outDir string, spec CaseSpec) error {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create catalog dir: %w", err)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("marshal case spec: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(outDir, CatalogFileName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open catalog: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write catalog: %w", err)
	}
	return nil
}

// LoadCatalog reads cases.jsonl.
func LoadCatalog(outDir string) ([]CaseSpec, error) {
	f, err := os.Open(filepath.Join(outDir, CatalogFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var specs []CaseSpec
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var spec CaseSpec
		if err := json.Unmarshal([]byte(line), &spec); err != nil {
			return nil, fmt.Errorf("decode catalog line: %w", err)
		}
		specs = append(specs, spec)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return specs, nil
}

// WriteSummary writes summary.json and summary.md.
func WriteSummary(outDir string, report SuiteReport) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, SummaryJSONName), data, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, SummaryMarkdownName), []byte(Markdown(report)), 0o644)
}

// WriteTextReports writes the Deep-Agents-style terminal/CI artifacts:
// report.txt, job-summary.md, trials_summary.json and trials_matrix.md.
func WriteTextReports(outDir string, report SuiteReport, failures []Failure) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "report.txt"), []byte(RenderText(report, failures)), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "job-summary.md"), []byte(RenderJobSummary(report, failures)), 0o644); err != nil {
		return err
	}
	aggregate, err := json.MarshalIndent(report.Aggregate, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "trials_summary.json"), aggregate, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, "trials_matrix.md"), []byte(TrialMatrixMarkdown(report)), 0o644)
}

// TrialMatrixMarkdown renders trial x mainline correctness for CI.
func TrialMatrixMarkdown(report SuiteReport) string {
	var b strings.Builder
	cats := make([]string, 0, len(report.Mainlines))
	for _, c := range report.Mainlines {
		cats = append(cats, c.Name)
	}
	sort.Strings(cats)
	b.WriteString("### Trial x Mainline correctness\n\n| Trial |")
	for _, c := range cats {
		fmt.Fprintf(&b, " %s |", mainlineLabel(c))
	}
	b.WriteString("\n|---:|")
	for range cats {
		b.WriteString("---:|")
	}
	b.WriteString("\n")
	if report.Aggregate != nil {
		for _, row := range report.Aggregate.Matrix {
			fmt.Fprintf(&b, "| %d |", row.Trial)
			for _, c := range cats {
				fmt.Fprintf(&b, " %.0f%% |", 100*row.Mainlines[c])
			}
			b.WriteString("\n")
		}
	}
	b.WriteString("| **mean** |")
	byName := make(map[string]MainlineSummary, len(report.Mainlines))
	for _, c := range report.Mainlines {
		byName[c.Name] = c
	}
	for _, c := range cats {
		fmt.Fprintf(&b, " %.0f%% |", 100*byName[c].Correctness)
	}
	b.WriteString("\n")
	return b.String()
}

// Markdown renders the human-readable aggregate table.
func Markdown(report SuiteReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Quick Evals Summary (`%s`)\n\n", report.Model)
	fmt.Fprintf(&b, "Generated: %s | Planned cases: %d | Completed cases: %d | Planned trials: %d | Completed: %d | Missing: %d | Coverage: %.1f%%\n\n",
		report.GeneratedAt.Format(time.RFC3339), report.PlannedCases, report.CompletedCases,
		report.PlannedTrials, report.CompletedTrials, report.MissingTrials, report.Coverage*100)
	fmt.Fprintf(&b, "Correctness (planned denominator): %.1f%% | Evaluated correctness (pass/fail only): %.1f%% | pass@k: %.2f | pass^k: %.2f\n\n",
		report.Correctness*100, report.EvaluatedCorrectness*100, report.PassAtK, report.PassK)
	fmt.Fprintf(&b, "Step Ratio: %s | Tool Ratio: %s | Unexpected Tool Calls: %d | Solve Rate: %s\n\n",
		formatRatio(report.StepRatio), formatRatio(report.ToolRatio), report.UnexpectedToolCalls, formatRatio(report.SolveRate))
	b.WriteString("| Case | Planned | Completed | Missing | Passed | Failed | Infra | Timeout | Skipped | Coverage | Correctness | EvalCorrectness | pass@k | pass^k | Steps | Tools | Tokens | p50(s) |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, c := range report.Cases {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %d | %d | %d | %.1f%% | %.1f%% | %.1f%% | %.2f | %.2f | %.1f | %.1f | %.0f | %.2f |\n",
			c.ID, c.PlannedTrials, c.CompletedTrials, c.Missing, c.Passed, c.Failed, c.InfraError, c.Timeout, c.Skipped,
			c.Coverage*100, c.Correctness*100, c.EvaluatedCorrectness*100, c.PassAtK, c.PassK, c.AvgSteps, c.AvgTools, c.AvgTokens, c.P50DurationS)
	}
	fmt.Fprintf(&b, "\n**Total tokens:** %d | **Avg duration:** %.2fs | **p50:** %.2fs | **p95:** %.2fs\n",
		report.TotalTokens, report.AvgDurationS, report.P50DurationS, report.P95DurationS)
	return b.String()
}

func formatRatio(value *float64) string {
	if value == nil {
		return "N/A"
	}
	return fmt.Sprintf("%.2f", *value)
}
