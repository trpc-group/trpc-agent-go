//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Command quickeval runs the live evaluation suites and renders a summary.
package main

import (
	"bytes"
	"crypto/rand"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

func main() {
	fs := flag.NewFlagSet("quickeval", flag.ExitOnError)
	dir := fs.String("dir", ".", "directory containing the evals go.mod")
	model := fs.String("model", "", "model name (default: MODEL_NAME)")
	baseURL := fs.String("base-url", "", "OpenAI-compatible base URL (default: OPENAI_BASE_URL)")
	apiKey := fs.String("api-key", "", "API key (default: OPENAI_API_KEY; prefer the environment)")
	tier := fs.String("tier", "", "only run this tier (baseline|hillclimb|integration)")
	mainline := fs.String("mainline", "", "only run this mainline (runtime|context|model|tool|multi_agent|graph|persistence|delivery)")
	layer := fs.String("layer", "", "only run this layer (contract|behavior)")
	filter := fs.String("filter", "", "only run case IDs matching this regular expression")
	capabilities := fs.String("capabilities", "", "comma-separated declared capabilities (default: QUICKEVAL_CAPABILITIES)")
	runs := fs.Int("runs", 1, "number of trials per case")
	temperature := fs.Float64("temperature", 0, "sampling temperature for tested model")
	maxTokens := fs.Int("max-tokens", evalkit.DefaultMaxTokens, "max output tokens for tested model")
	out := fs.String("out", "quickeval-artifacts", "artifact output directory")
	list := fs.Bool("list", false, "list the case catalog without calling a model")
	summarizeOnly := fs.Bool("summarize-only", false, "rebuild reports from existing trials without running go test")
	caseTimeout := fs.Duration("case-timeout", 2*time.Minute, "timeout for one case")
	testTimeout := fs.Duration("test-timeout", 30*time.Minute, "timeout for the whole go test run")
	noFail := fs.Bool("no-fail", false, "exit 0 even when the underlying go test fails")
	allowCapSkip := fs.Bool("allow-capability-skip", false, "do not fail when a case is skipped for an undeclared capability")
	race := fs.Bool("race", false, "pass -race to go test (default: auto-enabled when running contract cases)")
	verbose := fs.Bool("v", true, "pass -v to go test")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if *runs < 1 {
		fatalf("--runs must be >= 1")
	}
	if *tier != "" && !evalkit.IsValidTier(*tier) {
		fatalf("invalid --tier %q: expected baseline, hillclimb, or integration", *tier)
	}
	if *layer != "" && !evalkit.IsValidLayer(*layer) {
		fatalf("invalid --layer %q: expected contract or behavior", *layer)
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	moduleDir, err := filepath.Abs(*dir)
	if err != nil {
		fatalf("resolve dir: %v", err)
	}
	outDir, err := filepath.Abs(*out)
	if err != nil {
		fatalf("resolve out: %v", err)
	}
	modelName := resolveModel(*model, explicit["model"])
	if *summarizeOnly {
		trials, err := evalkit.LoadTrials(outDir)
		if err != nil {
			fatalf("load trials: %v", err)
		}
		plan, err := evalkit.LoadPlan(outDir)
		if err != nil {
			fatalf("load plan: %v", err)
		}
		trials, modelName, err = selectSummarizeTrials(plan, modelName, trials)
		if err != nil {
			fatalf("summarize-only: %v", err)
		}
		if len(trials) == 0 {
			fatalf("no trials or plan under %s", outDir)
		}
		if modelName == "" {
			modelName = trials[0].Model
		}
		report := evalkit.Summarize(modelName, trials)
		failures := evalkit.CollectFailures(trials)
		if err := evalkit.WriteSummary(outDir, report); err != nil {
			fatalf("write summary: %v", err)
		}
		if err := evalkit.WriteTextReports(outDir, report, failures); err != nil {
			fatalf("write text reports: %v", err)
		}
		fmt.Print(evalkit.RenderText(report, failures))
		fmt.Printf("\nArtifacts: %s\n", outDir)
		return
	}

	baseEnv := setOrClearEnv(os.Environ(), "MODEL_NAME", modelName, true)
	baseEnv = setOrClearEnv(baseEnv, "OPENAI_BASE_URL", *baseURL, explicit["base-url"])
	baseEnv = setOrClearEnv(baseEnv, "OPENAI_API_KEY", *apiKey, explicit["api-key"])
	baseEnv = setEnv(baseEnv, "QUICKEVAL_OUT", outDir)
	baseEnv = setEnv(baseEnv, "QUICKEVAL_RUNS", fmt.Sprintf("%d", *runs))
	baseEnv = setOrClearEnv(baseEnv, "QUICKEVAL_TIER", *tier, explicit["tier"])
	baseEnv = setOrClearEnv(baseEnv, "QUICKEVAL_MAINLINE", *mainline, explicit["mainline"])
	baseEnv = setOrClearEnv(baseEnv, "QUICKEVAL_LAYER", *layer, explicit["layer"])
	baseEnv = setOrClearEnv(baseEnv, "QUICKEVAL_FILTER", *filter, explicit["filter"])
	baseEnv = setOrClearEnv(baseEnv, "QUICKEVAL_CAPABILITIES", *capabilities, explicit["capabilities"])
	baseEnv = setEnv(baseEnv, "QUICKEVAL_CASE_TIMEOUT", caseTimeout.String())
	if explicit["temperature"] {
		baseEnv = setEnv(baseEnv, "QUICKEVAL_TEMPERATURE", fmt.Sprintf("%g", *temperature))
	}
	if explicit["max-tokens"] {
		baseEnv = setEnv(baseEnv, "QUICKEVAL_MAX_TOKENS", fmt.Sprintf("%d", *maxTokens))
	}
	if commit := gitCommit(moduleDir); commit != "" {
		baseEnv = setEnv(baseEnv, "QUICKEVAL_FRAMEWORK_COMMIT", commit)
	}

	// Discover the full unfiltered catalog first so unknown --mainline values
	// fail fast with a clear list of known mainlines (matching Deep Agents).
	allSpecs, err := discoverCatalog(moduleDir, outDir, unfilteredEnv(baseEnv), *testTimeout)
	if err != nil {
		fatalf("catalog discovery failed: %v", err)
	}
	if err := validateMainline(allSpecs, effectiveEnv(baseEnv, "QUICKEVAL_MAINLINE")); err != nil {
		fatalf("%v", err)
	}

	if *list {
		specs, err := discoverCatalog(moduleDir, outDir, baseEnv, *testTimeout)
		if err != nil {
			fatalf("case discovery failed: %v", err)
		}
		printCatalog(specs)
		return
	}

	specs, err := discoverCatalog(moduleDir, outDir, baseEnv, *testTimeout)
	if err != nil {
		fatalf("case discovery failed: %v", err)
	}
	if len(specs) == 0 {
		fatalf("no cases matched the selected filters")
	}
	plan, err := evalkit.BuildPlan(specs, *runs, modelName)
	if err != nil {
		fatalf("build plan: %v", err)
	}
	if err := startRun(outDir, &plan); err != nil {
		fatalf("start run: %v", err)
	}

	liveEnv := setEnv(baseEnv, "QUICKEVAL_LIST", "0")
	liveEnv = setEnv(liveEnv, "QUICKEVAL_RUN_ID", plan.RunID)
	useRace := resolveRaceFlag(explicit["race"], *race, specs)
	output, runErr := runGoTest(moduleDir, liveEnv, *testTimeout, *verbose, useRace, false)
	fmt.Print(output)

	trials, err := evalkit.LoadTrials(outDir)
	if err != nil {
		fatalf("load trials: %v", err)
	}
	trials = evalkit.Reconcile(&plan, trials)
	for _, tr := range trials {
		if tr.Status == evalkit.StatusMissing {
			if _, err := evalkit.WriteTrial(outDir, tr); err != nil {
				fatalf("write missing trial %s#%d: %v", tr.Case.ID, tr.Trial, err)
			}
		}
	}
	report := evalkit.Summarize(modelName, trials)
	failures := evalkit.CollectFailures(trials)
	if err := evalkit.WriteSummary(outDir, report); err != nil {
		fatalf("write summary: %v", err)
	}
	if err := evalkit.WriteTextReports(outDir, report, failures); err != nil {
		fatalf("write text reports: %v", err)
	}

	gateErr := evaluateGate(report, runErr, *allowCapSkip)

	fmt.Print(evalkit.RenderText(report, failures))
	fmt.Printf("\nArtifacts: %s\n", outDir)
	fmt.Printf("Reports: report.txt, job-summary.md, trials_summary.json, trials_matrix.md\n")

	if gateErr != nil && !*noFail {
		fmt.Fprintf(os.Stderr, "quickeval: gate failed: %v\n", gateErr)
		os.Exit(1)
	}
}

func resolveModel(value string, explicit bool) string {
	if !explicit {
		value = os.Getenv("MODEL_NAME")
	}
	return strings.TrimSpace(value)
}

// Clear previous results before publishing a plan for the next run.
func startRun(outDir string, plan *evalkit.Plan) error {
	if err := os.RemoveAll(filepath.Join(outDir, "trials")); err != nil {
		return fmt.Errorf("clear trials: %w", err)
	}
	for _, name := range []string{
		evalkit.SummaryJSONName, evalkit.SummaryMarkdownName,
		"report.txt", "job-summary.md", "trials_summary.json", "trials_matrix.md",
	} {
		if err := os.Remove(filepath.Join(outDir, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("clear summary: %w", err)
		}
	}
	plan.RunID = rand.Text()
	return evalkit.WritePlan(outDir, *plan)
}

// selectSummarizeTrials applies the plan when present and otherwise chooses
// one artifact per case/trial for the target model. The plan's model wins over
// an ambient MODEL_NAME so rebuilding a report cannot turn recorded failures
// into missing trials.
func selectSummarizeTrials(
	plan *evalkit.Plan,
	modelName string,
	trials []evalkit.TrialResult,
) ([]evalkit.TrialResult, string, error) {
	if plan != nil {
		trials = evalkit.Reconcile(plan, trials)
		// The plan owns the model identity. An ambient MODEL_NAME from the
		// current shell must not relabel or invalidate recorded artifacts.
		return trials, plan.Model, nil
	}
	selected, err := evalkit.SelectTrials(trials, modelName)
	if err != nil {
		return nil, modelName, err
	}
	if modelName == "" && len(selected) > 0 {
		modelName = selected[0].Model
	}
	return selected, modelName, nil
}

func evaluateGate(report evalkit.SuiteReport, runErr error, allowCapSkip bool) error {
	failed := report.StatusCounts[evalkit.StatusFailed]
	infra := report.StatusCounts[evalkit.StatusInfraError] +
		report.StatusCounts[evalkit.StatusTimeout] +
		report.StatusCounts[evalkit.StatusMissing]
	capSkip := report.StatusCounts[evalkit.StatusSkippedCapability]
	switch {
	case infra > 0:
		return fmt.Errorf("%d infra/timeout/missing trial(s)", infra)
	case capSkip > 0 && !allowCapSkip:
		return fmt.Errorf("%d case(s) skipped for missing capability", capSkip)
	case report.Coverage < 1:
		return fmt.Errorf("coverage %.1f%% is below 100%%", report.Coverage*100)
	case failed > 0:
		return fmt.Errorf("%d failed trial(s)", failed)
	default:
		return runErr
	}
}

func discoverCatalog(moduleDir, outDir string, env []string, timeout time.Duration) ([]evalkit.CaseSpec, error) {
	_ = os.Remove(filepath.Join(outDir, evalkit.CatalogFileName))
	listEnv := setEnv(append([]string(nil), env...), "QUICKEVAL_LIST", "1")
	output, err := runGoTest(moduleDir, listEnv, timeout, false, false, true)
	if err != nil {
		return nil, fmt.Errorf("%w\n%s", err, output)
	}
	return evalkit.LoadCatalog(outDir)
}

func validateMainline(allSpecs []evalkit.CaseSpec, mainline string) error {
	if mainline == "" {
		return nil
	}
	known := make(map[string]struct{})
	for _, s := range allSpecs {
		if s.Mainline != "" {
			known[string(s.Mainline)] = struct{}{}
		}
	}
	if _, ok := known[mainline]; ok {
		return nil
	}
	names := make([]string, 0, len(known))
	for k := range known {
		names = append(names, k)
	}
	sort.Strings(names)
	return fmt.Errorf("unknown mainline %q; known mainlines: %s", mainline, strings.Join(names, ", "))
}

func unfilteredEnv(env []string) []string {
	out := append([]string(nil), env...)
	out = unsetEnv(out, "QUICKEVAL_TIER")
	out = unsetEnv(out, "QUICKEVAL_MAINLINE")
	out = unsetEnv(out, "QUICKEVAL_LAYER")
	out = unsetEnv(out, "QUICKEVAL_FILTER")
	return out
}

func resolveRaceFlag(explicit, flagVal bool, specs []evalkit.CaseSpec) bool {
	if explicit {
		return flagVal
	}
	for _, spec := range specs {
		if spec.EffectiveLayer() == evalkit.LayerContract {
			return true
		}
	}
	return false
}

func buildGoTestArgs(testTimeout time.Duration, verbose, race bool) []string {
	args := []string{"test", "./suites", "-count=1", "-timeout", testTimeout.String()}
	if race {
		args = append(args, "-race")
	}
	if verbose {
		args = append(args, "-v")
	}
	return args
}

func runGoTest(
	moduleDir string,
	env []string,
	testTimeout time.Duration,
	verbose bool,
	race bool,
	quiet bool,
) (string, error) {
	args := buildGoTestArgs(testTimeout, verbose, race)
	cmd := exec.Command("go", args...)
	cmd.Dir = moduleDir
	cmd.Env = env
	if quiet {
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		return buf.String(), err
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return "", err
}

func printCatalog(specs []evalkit.CaseSpec) {
	if len(specs) == 0 {
		fmt.Println("no cases matched")
		return
	}
	sort.SliceStable(specs, func(i, j int) bool {
		if specs[i].Mainline != specs[j].Mainline {
			return evalkit.MainlineOrder(specs[i].Mainline) < evalkit.MainlineOrder(specs[j].Mainline)
		}
		return specs[i].ID < specs[j].ID
	})
	fmt.Printf("%-40s %-14s %-10s %-12s %s\n", "ID", "MAINLINE", "LAYER", "TIER", "PROTOCOL")
	for _, spec := range specs {
		fmt.Printf("%-40s %-14s %-10s %-12s %s\n", spec.ID, spec.Mainline, spec.EffectiveLayer(), spec.Tier, spec.Protocol)
	}
	fmt.Printf("\n%d case(s)\n", len(specs))
}

func setEnv(env []string, key, value string) []string {
	if value == "" {
		return env
	}
	prefix := key + "="
	for i, item := range env {
		if strings.HasPrefix(item, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func setOrClearEnv(env []string, key, value string, explicit bool) []string {
	if explicit && value == "" {
		return unsetEnv(env, key)
	}
	return setEnv(env, key, value)
}

func unsetEnv(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func effectiveEnv(env []string, key string) string {
	prefix := key + "="
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix)
		}
	}
	return ""
}

func gitCommit(dir string) string {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "quickeval: "+format+"\n", args...)
	os.Exit(2)
}
