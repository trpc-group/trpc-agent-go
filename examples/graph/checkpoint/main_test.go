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
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"trpc.group/trpc-go/trpc-agent-go/agent/graphagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	checkpointinmemory "trpc.group/trpc-go/trpc-agent-go/graph/checkpoint/inmemory"
	agentlog "trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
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

func TestStreamingResponseReturnsFirstErrorAfterDone(t *testing.T) {
	w := &checkpointWorkflow{logger: agentlog.Default}
	events := make(chan *event.Event, 5)
	events <- &event.Event{Response: &model.Response{Done: true}}
	events <- nil
	events <- &event.Event{}
	for _, message := range []string{"first failure", "later failure"} {
		events <- &event.Event{Author: "test-node", Response: &model.Response{Error: &model.ResponseError{Message: message}}}
	}
	close(events)

	var streamErr error
	out := captureStdout(t, func() error {
		streamErr = w.processStreamingResponse(events)
		return nil
	})
	if streamErr == nil || !strings.Contains(streamErr.Error(), "first failure") {
		t.Fatalf("expected first failure, got %v", streamErr)
	}
	if len(events) != 0 || !strings.Contains(out, "later failure") {
		t.Fatalf("did not consume the later error: %s", out)
	}
	if strings.Contains(out, "✅ Workflow execution finished") {
		t.Fatalf("reported success for a failed stream: %s", out)
	}
}

func TestStreamingResponseTerminalStates(t *testing.T) {
	completion := func(status event.RunOutcomeStatus) *event.Event {
		ev := &event.Event{Response: &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true}}
		if status != "" {
			ev.RunOutcome = &event.RunOutcome{Status: status}
		}
		return ev
	}
	interrupt := graph.NewPregelInterruptEvent(graph.WithPregelEventInterruptKey("approval"))
	saved := graph.NewCheckpointInterruptEvent(graph.WithCheckpointEventCheckpointID("checkpoint"))
	for _, tc := range []struct {
		name     string
		events   []*event.Event
		wantErr  error
		wantText string
		saved    bool
	}{
		{name: "closed after ordinary event", events: []*event.Event{{Response: &model.Response{}}}, wantText: "before runner completion"},
		{name: "closed after intermediate done", events: []*event.Event{{Response: &model.Response{Done: true}}}, wantText: "before runner completion"},
		{name: "interrupt without completion", events: []*event.Event{interrupt}, wantErr: errWorkflowInterrupted},
		{name: "interrupt followed by completion", events: []*event.Event{interrupt, completion("")}, wantErr: errWorkflowInterrupted},
		{name: "persisted interrupt", events: []*event.Event{saved, interrupt, completion("")}, wantErr: errWorkflowInterrupted, saved: true},
		{name: "cancelled", events: []*event.Event{completion(event.RunOutcomeStatusCancelled)}, wantErr: context.Canceled},
		{name: "timed out", events: []*event.Event{completion(event.RunOutcomeStatusTimedOut)}, wantErr: context.DeadlineExceeded},
		{name: "error before timeout", events: []*event.Event{
			{Response: &model.Response{Error: &model.ResponseError{Message: "node failed"}}}, completion(event.RunOutcomeStatusTimedOut),
		}, wantText: "node failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make(chan *event.Event, len(tc.events))
			for _, ev := range tc.events {
				events <- ev
			}
			close(events)

			w := &checkpointWorkflow{logger: agentlog.Default}
			var err error
			out := captureStdout(t, func() error {
				err = w.processStreamingResponse(events)
				reportWorkflowResult("Error", err)
				return nil
			})
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if tc.wantText != "" && (err == nil || !strings.Contains(err.Error(), tc.wantText)) {
				t.Fatalf("got %v, want an error containing %q", err, tc.wantText)
			}
			if strings.Contains(out, "✅ Workflow execution finished") || strings.Contains(out, "checkpoint saved") != tc.saved {
				t.Fatalf("unexpected summary: %s", out)
			}
		})
	}
}

func TestRunDemoStopsOnInterruptedBranch(t *testing.T) {
	w := &checkpointWorkflow{logger: agentlog.Default, currentNamespace: "checkpoint-demo", saver: checkpointinmemory.NewSaver()}
	noop := func(context.Context, graph.State) (any, error) { return graph.State{}, nil }
	visited := false
	workflow := graph.NewStateGraph(graph.NewStateSchema()).
		AddNode("one", noop).
		AddNode("two", noop).
		AddNode("approval", func(ctx context.Context, state graph.State) (any, error) {
			if visited {
				return graph.Interrupt(ctx, state, "approval", "approve the branch")
			}
			visited = true
			return graph.State{}, nil
		}).
		SetEntryPoint("one").AddEdge("one", "two").AddEdge("two", "approval").SetFinishPoint("approval")
	agt, err := graphagent.New("test", workflow.MustCompile(), graphagent.WithCheckpointSaver(w.saver))
	if err != nil {
		t.Fatal(err)
	}
	w.graphAgent = agt
	w.manager = agt.Executor().CheckpointManager()
	w.runner = runner.NewRunner(defaultAppName, agt)
	defer w.runner.Close()
	out := captureStdout(t, func() error {
		err = w.runDemo(context.Background())
		reportWorkflowResult("Demo failed", err)
		return nil
	})
	if !errors.Is(err, errWorkflowInterrupted) {
		t.Fatalf("expected a paused demo, got %v\n%s", err, out)
	}
	_, resume, ok := strings.Cut(out, "Resuming from branched checkpoint")
	if !ok || !strings.Contains(resume, "⚠️  workflow interrupted") {
		t.Fatalf("missing interrupt on branch resume:\n%s", out)
	}
	if strings.Contains(resume, "Demo completed successfully!") || strings.Contains(resume, "Demo failed") {
		t.Fatalf("unexpected final status for paused demo:\n%s", resume)
	}
}

func TestShowTreeUsesCurrentNamespaceWithRedis(t *testing.T) {
	server := miniredis.RunT(t)
	w := &checkpointWorkflow{
		storageType:      "redis",
		redisClientURL:   "redis://" + server.Addr(),
		currentNamespace: "test-namespace",
	}
	if err := w.setup(); err != nil {
		t.Fatal(err)
	}
	defer w.saver.Close()
	defer w.runner.Close()

	ctx := context.Background()
	const lineage = "tree-test"
	createRoot := func(namespace string) string {
		t.Helper()
		config := graph.NewCheckpointConfig(lineage).WithNamespace(namespace)
		root, err := w.manager.CreateCheckpoint(ctx, config.ToMap(), graph.State{}, "input", 0)
		if err != nil {
			t.Fatal(err)
		}
		return root.ID
	}
	rootID := createRoot(w.currentNamespace)
	otherID := createRoot("other-namespace")
	forkID, err := w.branchCheckpoint(ctx, lineage, rootID)
	if err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() error { return w.showTree(ctx, lineage) })
	for _, want := range []string{rootID[:8], "└── 📍 " + forkID[:8], "Total checkpoints: 2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("tree output is missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, otherID[:8]) {
		t.Fatalf("tree includes a checkpoint from another namespace: %s", out)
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
