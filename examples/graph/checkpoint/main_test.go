//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package main

import (
	"context"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/graph"
)

func TestStepCheckpointForBranch(t *testing.T) {
	tupleAtStep := func(step int) *graph.CheckpointTuple {
		return &graph.CheckpointTuple{
			Metadata: &graph.CheckpointMetadata{Step: step},
		}
	}

	if _, _, err := stepCheckpointForBranch(nil); err == nil {
		t.Fatal("expected an error for an empty lineage")
	}
	if _, _, err := stepCheckpointForBranch([]*graph.CheckpointTuple{tupleAtStep(3), tupleAtStep(0), tupleAtStep(-1)}); err == nil {
		t.Fatal("expected an error when the lineage has no step 1 checkpoint")
	}
	if _, _, err := stepCheckpointForBranch([]*graph.CheckpointTuple{{}}); err == nil {
		t.Fatal("expected an error for a tuple without metadata")
	}

	index, tuple, err := stepCheckpointForBranch([]*graph.CheckpointTuple{
		tupleAtStep(3), tupleAtStep(1), tupleAtStep(0),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if index != 1 {
		t.Fatalf("expected index 1, got %d", index)
	}
	if tuple == nil || tuple.Metadata == nil || tuple.Metadata.Step != 1 {
		t.Fatalf("expected the step 1 tuple, got %+v", tuple)
	}
}

// TestRunDemoBranchesFromStepOne runs the demo end to end and checks that it
// forks the step 1 checkpoint and resumes the fork, rather than reporting
// success after skipping both steps.
func TestRunDemoBranchesFromStepOne(t *testing.T) {
	w := &checkpointWorkflow{
		modelName:        "test-model",
		storageType:      "memory",
		currentNamespace: "checkpoint-demo",
	}
	if err := w.setup(); err != nil {
		t.Fatalf("setup: %v", err)
	}
	defer w.runner.Close()

	out := captureStdout(t, func() error {
		return w.runDemo(context.Background())
	})

	const branchHeader = "6️⃣ Creating a branch from checkpoint..."
	const resumeHeader = "7️⃣ Resuming from branched checkpoint..."
	branchAt := strings.Index(out, branchHeader)
	resumeAt := strings.Index(out, resumeHeader)
	if branchAt < 0 || resumeAt < 0 || resumeAt < branchAt {
		t.Fatalf("demo did not reach the branch and resume steps:\n%s", out)
	}
	branch := out[branchAt:resumeAt]
	if strings.Contains(branch, "No checkpoint found for branching") {
		t.Fatalf("demo skipped branching:\n%s", branch)
	}

	// The fork source is the step 1 checkpoint of the lineage.
	if !regexp.MustCompile(`(?m)^   Created: [^\n]+ \| Source: loop \| Step: 1$`).MatchString(branch) {
		t.Fatalf("expected the step 1 checkpoint as the fork source:\n%s", branch)
	}
	used := regexp.MustCompile(`(?m)^   Using checkpoint: (\S+)$`).FindStringSubmatch(branch)
	if used == nil {
		t.Fatalf("no fork source printed:\n%s", branch)
	}
	if !strings.Contains(branch, "Parent checkpoint ID: "+used[1]) {
		t.Fatalf("fork parent is not the printed checkpoint %q:\n%s", used[1], branch)
	}
	branched := regexp.MustCompile(`(?m)^   Branched checkpoint ID: (\S+)$`).FindStringSubmatch(branch)
	if branched == nil {
		t.Fatalf("no branched checkpoint printed:\n%s", branch)
	}

	// The resume continues on the fork returned by Fork.
	resume := out[resumeAt:]
	if !strings.Contains(resume, "checkpoint: "+branched[1]) {
		t.Fatalf("resume did not use the branched checkpoint %q:\n%s", branched[1], resume)
	}
	if strings.Contains(resume, "Executing node: increment1") ||
		strings.Contains(resume, "Executing node: increment2") {
		t.Fatalf("resume replayed already completed nodes:\n%s", resume)
	}
	for _, want := range []string{
		"Executing node: increment3",
		"Executing node: final",
		"final: Workflow complete, counter=3, total steps=4",
		"Demo completed successfully!",
	} {
		if !strings.Contains(resume, want) {
			t.Fatalf("resume output is missing %q:\n%s", want, resume)
		}
	}
}

func captureStdout(t *testing.T, fn func() error) string {
	t.Helper()
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("create pipe: %v", err)
	}
	os.Stdout = writer

	readDone := make(chan string, 1)
	go func() {
		var b strings.Builder
		_, _ = io.Copy(&b, reader)
		readDone <- b.String()
	}()

	runErr := fn()

	os.Stdout = original
	if err := writer.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	out := <-readDone
	if err := reader.Close(); err != nil {
		t.Fatalf("close pipe reader: %v", err)
	}
	if runErr != nil {
		t.Fatalf("run demo: %v\n%s", runErr, out)
	}
	return out
}
