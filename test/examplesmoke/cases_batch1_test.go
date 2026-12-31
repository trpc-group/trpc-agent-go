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
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func toolResultFormat(t *testing.T, f fixture) {
	out := f.execute(t, "toolresultformat", "")
	for _, want := range []string{
		"bash_xml_like (estimated content tokens:",
		"<returncode>0</returncode>",
		"<output>",
		"bash_default_json (estimated content tokens:",
		`"returncode":0`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in toolresultformat output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
}

func pluginToolLoopWarning(t *testing.T, f fixture) {
	out := f.execute(t, "plugin/toolloopwarning", "")
	for _, want := range []string{
		"model request 1: loop warning=false",
		"tool search_docs:",
		"model request 3: loop warning=true",
		"tool calls: 2",
		"session contains loop warning: false",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in plugin/toolloopwarning output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
}

func managedRunner(t *testing.T, f fixture) {
	out := f.execute(t, "managedrunner", "")
	if !managedRunnerCompleted(out) {
		t.Fatalf("expected all three managedrunner demos to execute and complete cleanly:\n%s", f.diagnostic([]byte(out)))
	}
}

func managedRunnerCompleted(out string) bool {
	if strings.Contains(out, "demo failed:") {
		return false
	}
	_, rest1, ok1 := strings.Cut(out, "Demo 1: detached cancellation + max runtime")
	d1, rest2, ok2 := strings.Cut(rest1, "Demo 2: cancel a run by requestID")
	d2, d3, ok3 := strings.Cut(rest2, "Demo 3: earlier of parent deadline and max runtime")
	if !ok1 || !ok2 || !ok3 {
		return false
	}
	return strings.Contains(d1, "observed requestID: demo-run-detached") &&
		strings.Contains(d1, "-> parent ctx cancelled") &&
		strings.Contains(d1, "runner completion") &&
		strings.Contains(d2, "observed requestID: demo-run-manual-cancel") &&
		strings.Contains(d2, "-> managed cancel called") &&
		strings.Contains(d2, "runner completion") &&
		strings.Contains(d3, "observed requestID: demo-run-min-deadline") &&
		strings.Contains(d3, "runner completion")
}

func graphCheckpoint(t *testing.T, f fixture) {
	out := f.execute(t, "graph/checkpoint", "demo\nexit\n", "-storage", "memory")
	if !checkpointRestored(out) {
		t.Fatalf("expected a fork from step 1 to resume and finish with counter=3, steps=4:\n%s", f.diagnostic([]byte(out)))
	}
}

func checkpointRestored(out string) bool {
	branch, resume, ok := strings.Cut(out, "7️⃣ Resuming from branched checkpoint...")
	ids := regexp.MustCompile(`(?m)^   Branched checkpoint ID: (\S+)\n   Parent checkpoint ID: (\S+)\n   Lineage ID \(unchanged\): (\S+)$`).FindStringSubmatch(branch)
	if !ok || ids == nil || ids[1] == ids[2] || !strings.Contains(branch, "   Using checkpoint: "+ids[2]+"\n") || strings.Contains(out, "❌") {
		return false
	}
	// Match the fork's parent against the checkpoint listed for step 1.
	parent := regexp.MustCompile(`(?m)^\d+\. ID: (\S+)\n   Namespace: [^\n]+\n   Created: [^\n]+ \| Source: loop \| Step: 1$`).FindStringSubmatch(branch)
	if parent == nil || parent[1] != ids[2] {
		return false
	}
	_, execution, ok := strings.Cut(resume, "Resuming workflow from lineage: "+ids[3]+", checkpoint: "+ids[1]+"\n")
	return ok && strings.Contains(execution, "🔄 Resuming workflow from checkpoint\n") &&
		!strings.Contains(execution, "🔧 Executing node: increment1\n") &&
		!strings.Contains(execution, "🔧 Executing node: increment2\n") &&
		strings.Contains(execution, "✅ final: Workflow complete, counter=3, total steps=4\n") &&
		strings.Contains(execution, "✅ Demo completed successfully!")
}

func steerExample(t *testing.T, f fixture) {
	tag := randomSmokeToken(t, "STEER")
	out := f.execute(
		t,
		"steer",
		"",
		"-model", f.chat["MODEL_NAME"],
		"-tool-delay", "1s",
		"-steer-after", "300ms",
		"-steer", "Update the draft: explicitly include the exact approval tag "+tag+" in your final reply.",
	)
	f.requireProxyOK(t)
	if !steerApplied(out, tag) {
		t.Fatalf("expected the queued steer tag %s in the final assistant answer:\n%s", tag, f.diagnostic([]byte(out)))
	}
}

func steerApplied(out, tag string) bool {
	run, _, completed := strings.Cut(out, "\n[run] runner completion")
	start := strings.LastIndex(run, "\n[assistant] ")
	if !completed || start < 0 {
		return false
	}
	before := run[:start]
	answer := run[start+len("\n[assistant] "):]
	// Subsequent event lines can echo the original prompt or tool arguments.
	if end := regexp.MustCompile(`(?m)^\[(?:steer|tool|model|queue|run)\] `).FindStringIndex(answer); end != nil {
		answer = answer[:end[0]]
	}
	return strings.Contains(before, "[steer] queued extra user message") &&
		strings.Contains(before, "[tool] loading brief for") && strings.Contains(answer, tag)
}

func evaluationLocal(t *testing.T, f fixture) {
	dataDir := filepath.Join(f.exampleDir(t, "evaluation/local"), "data")
	outDir := filepath.Join(f.dir, "eval-out")
	out := f.execute(
		t,
		"evaluation/local",
		"",
		"-data-dir", dataDir,
		"-output-dir", outDir,
		"-model", f.chat["MODEL_NAME"],
		"-runs", "1",
	)
	f.requireProxyOK(t)
	for _, want := range []string{
		"Evaluation completed with local storage",
		"Eval Set: math-basic",
		"Overall Status: passed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in evaluation/local output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	files, err := filepath.Glob(filepath.Join(outDir, "math-eval-app", "*.evalset_result.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("expected evalset_result.json in %s, got %v (%v)", outDir, files, err)
	}
}

func knowledgeBatchEmbedding(t *testing.T, f fixture) {
	const maxBatchSize = 8
	out := f.executeWith(
		t,
		"knowledge/features/batch-embedding",
		f.dir,
		f.embedding,
		"",
		"-batch-size", strconv.Itoa(maxBatchSize),
	)
	f.requireProxyOK(t)
	if !strings.Contains(out, "Batch Embedding Demo") {
		t.Fatalf("missing demo banner:\n%s", f.diagnostic([]byte(out)))
	}
	re := regexp.MustCompile(`Embedding requests for (\d+) documents:\s+(\d+) without batching,\s+(\d+) with batching`)
	m := re.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("expected embedding request summary:\n%s", f.diagnostic([]byte(out)))
	}
	docs, _ := strconv.Atoi(m[1])
	perDoc, _ := strconv.Atoi(m[2])
	batched, _ := strconv.Atoi(m[3])
	if docs <= 0 || perDoc <= 0 || batched <= 0 || batched >= perDoc {
		t.Fatalf("expected batched < perDoc for docs=%d: perDoc=%d batched=%d\n%s", docs, perDoc, batched, f.diagnostic([]byte(out)))
	}
	if !batchEmbeddingVerified(f.proxy.EmbeddingExchanges(), docs, perDoc, batched, maxBatchSize) {
		t.Fatalf("expected recorded /embeddings traffic to prove %d per-doc (1 input each) followed by %d batched requests (>1 inputs, total %d docs):\n%s",
			perDoc, batched, docs, f.proxy.Summary())
	}
	t.Logf("docs=%d embedding_requests: per_doc=%d batched=%d", docs, perDoc, batched)
}

func batchEmbeddingVerified(exs []recordedExchange, docs, perDoc, batched, maxBatchSize int) bool {
	if docs <= 0 || perDoc <= 0 || batched <= 0 || batched >= perDoc || len(exs) != perDoc+batched {
		return false
	}
	phase1Sum := 0
	for _, ex := range exs[:perDoc] {
		if ex.Err != "" || ex.StatusCode < 200 || ex.StatusCode >= 300 || ex.EmbeddingCount != 1 {
			return false
		}
		phase1Sum += ex.EmbeddingCount
	}
	phase2Sum := 0
	sawMultiInput := false
	for _, ex := range exs[perDoc:] {
		if ex.Err != "" || ex.StatusCode < 200 || ex.StatusCode >= 300 || ex.EmbeddingCount < 1 || ex.EmbeddingCount > maxBatchSize {
			return false
		}
		if ex.EmbeddingCount > 1 {
			sawMultiInput = true
		}
		phase2Sum += ex.EmbeddingCount
	}
	return phase1Sum == docs && phase2Sum == phase1Sum && sawMultiInput
}

func todoExample(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"todo",
		"/list\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
		"-seed", "Use todo_write to save exactly two items. Use the exact titles 'Check logs' (completed) and 'Deploy patch' (pending).",
	)
	f.requireProxyOK(t)
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "todo_write" }); !ok {
		t.Fatalf("expected todo_write tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !checklistSaved(out) {
		t.Fatalf("expected todo_write and both requested statuses in /list:\n%s", f.diagnostic([]byte(out)))
	}
}

func checklistSaved(out string) bool {
	before, list, ok := strings.Cut(out, "You: ----- Current checklist -----\n")
	items, _, end := strings.Cut(list, "\n-----------------------------\n")
	return ok && end && strings.Contains(before, "  [tool-call] todo_write ") &&
		(items == "- [x] Check logs\n- [ ] Deploy patch" || items == "- [ ] Deploy patch\n- [x] Check logs")
}
