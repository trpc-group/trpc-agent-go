//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package demo contains shared runners and invariant checks for runnable
// steering scenarios under examples/steer.
package demo

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	initialPrompt = "Q1: List 80 short software release checklist items, numbered 1 to 80. Start immediately with item 1."
	updatePrompt  = "Q2: Change the answer to a single short sentence about release testing."
)

type config struct {
	model           string
	check           bool
	stream          bool
	persist         bool
	parallel        bool
	perCall         bool
	beforeAdmission bool
	withdraw        bool
	interrupt       bool
	noSteer         bool
	benchPrompt     bool
	temperature     float64
	calls           int
	timeout         time.Duration
}

type scenarioSpec struct {
	isTool      bool
	question    string
	instruction string
	tools       []tool.Tool
	maxLLMCalls int
}

type runObservation struct {
	markers            int
	completions        int
	toolResponseEvents int
	consumed           []string
	oldID              string
	invocationID       string
	finalAnswer        bool
	interruptedAfter   time.Duration
	consumedAfter      time.Duration
	newTTFTAfter       time.Duration
	doneAfter          time.Duration
	wastedBytes        int
	wastedChunks       int
	seenStreamDelta    map[string]bool
	promptTokens       int
	completionTokens   int
	totalTokens        int
	lastPromptTokens   int
	interruptedText    strings.Builder
}

func defaultModel() string {
	for _, key := range []string{"OPENAI_MODEL", "MODEL_NAME"} {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return "gpt-4.1-mini"
}

func parse(args []string) (config, error) {
	c := config{}
	fs := flag.NewFlagSet("steer", flag.ContinueOnError)
	fs.StringVar(&c.model, "model", defaultModel(), "Model name")
	fs.BoolVar(&c.check, "check", false, "Verify scenario invariants and exit nonzero on failure")
	fs.BoolVar(&c.stream, "stream", true, "Use model streaming")
	fs.BoolVar(&c.persist, "persist-partial", false, "Persist interrupted assistant partial text")
	fs.BoolVar(&c.parallel, "parallel", false, "Execute accepted tool calls concurrently")
	fs.BoolVar(&c.perCall, "per-call", false, "Emit one tool.response event per completed tool call")
	fs.BoolVar(&c.beforeAdmission, "before-admission", false, "Interrupt a [A, B] tool batch in AfterModel before admission so only A runs in M2")
	fs.BoolVar(&c.withdraw, "withdraw", false, "Withdraw an earlier pending message before enqueueing Q2..Q4")
	fs.BoolVar(&c.interrupt, "interrupt", true, "Enable active steering via WithInterruptOnUserMessage")
	fs.BoolVar(&c.noSteer, "no-steer", false, "Run the scenario without enqueueing any follow-up steering input")
	fs.BoolVar(&c.benchPrompt, "bench-prompt", false, "Use identical long initial prompts for both queued and active modes")
	fs.Float64Var(&c.temperature, "temperature", -1, "Optional model temperature (>= 0 to set)")
	fs.IntVar(&c.calls, "calls", 3, "Number of calls in the accepted tool batch: 1, 2, or 3")
	fs.DurationVar(&c.timeout, "timeout", 120*time.Second, "Maximum scenario duration")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if c.calls < 1 || c.calls > 3 {
		return c, errors.New("calls must be 1, 2, or 3")
	}
	if c.timeout <= 0 {
		return c, errors.New("timeout must be positive")
	}
	return c, nil
}

// Main runs one independently executable steering scenario.
func Main(scenario string) {
	c, err := parse(os.Args[1:])
	if err == nil {
		if os.Getenv("OPENAI_API_KEY") == "" {
			err = errors.New("OPENAI_API_KEY is not set")
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
			defer cancel()
			if scenario == "chat" {
				err = runChat(ctx, c, os.Stdin, os.Stdout)
			} else {
				err = run(ctx, scenario, c)
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}

type demo struct {
	config         config
	scenario       string
	runner         runner.Runner
	requestID      string
	mu             sync.Mutex
	requests       [][]model.Message
	counts         map[string]int
	firstErr       error
	enqueued       []string
	queuedAt       time.Time
	once           sync.Once
	transportCalls atomic.Int32
	cancelAccepted atomic.Bool
	cancelObserved atomic.Bool
	cancelFinished chan struct{}
}

func (d *demo) fail(err error) {
	if err == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.firstErr == nil {
		d.firstErr = err
	}
}

func (d *demo) enqueueMessages(messages ...string) {
	d.once.Do(func() {
		if d.config.withdraw {
			if err := runner.EnqueueUserMessage(d.runner, d.requestID, model.NewUserMessage("withdrawn input")); err != nil {
				d.fail(err)
				return
			}
			if !runner.CancelQueuedUserMessages(d.runner, d.requestID) {
				d.fail(errors.New("could not withdraw queued input"))
				return
			}
			fmt.Println("[queue] withdrew pending input")
		}
		for _, text := range messages {
			if err := runner.EnqueueUserMessage(d.runner, d.requestID, model.NewUserMessage(text)); err != nil {
				d.fail(err)
				return
			}
			d.mu.Lock()
			d.enqueued = append(d.enqueued, text)
			if d.queuedAt.IsZero() {
				d.queuedAt = time.Now()
			}
			d.mu.Unlock()
			fmt.Printf("[queue] accepted %s\n", text)
		}
	})
}

func (d *demo) enqueueDefault() {
	if d.config.noSteer {
		return
	}
	switch {
	case d.scenario == "multi_input":
		d.enqueueMessages(updatePrompt, "Q3: Mention automated tests.", "Q4: Answer in English.")
	case d.scenario == "tool_batch" && d.config.beforeAdmission:
		d.enqueueMessages("Q2: Only use job A. Do NOT call work for job B. If job A has not run yet, call work once for job A; otherwise summarize job A briefly without calling any more tools.")
	case d.scenario == "preflight":
		d.enqueueMessages("Q2: Answer in one short sentence and include the word PREFLIGHT.")
	default:
		d.enqueueMessages(updatePrompt)
	}
}

type transport struct{ demo *demo }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	n := t.demo.transportCalls.Add(1)
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err != nil {
			return
		}
		if n == 1 && t.demo.scenario == "before_response" {
			t.demo.enqueueDefault()
		}
		if n == 2 && t.demo.scenario == "cancel" {
			t.demo.cancelAccepted.Store(t.demo.runner.(runner.ManagedRunner).Cancel(t.demo.requestID))
			fmt.Println("[run] explicitly cancelled")
		}
	}}
	resp, err := http.DefaultTransport.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if n == 2 && t.demo.scenario == "cancel" {
		t.demo.cancelObserved.Store(errors.Is(err, context.Canceled) && req.Context().Err() == context.Canceled)
		close(t.demo.cancelFinished)
	}
	return resp, err
}

type workArgs struct {
	Job string `json:"job"`
}

func (d *demo) work(ctx context.Context, in workArgs) (string, error) {
	d.mu.Lock()
	d.counts[in.Job]++
	d.mu.Unlock()
	fmt.Printf("[tool] start %s\n", in.Job)
	if in.Job == "A" && !d.config.beforeAdmission {
		d.enqueueDefault()
	}
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		d.fail(fmt.Errorf("tool %s cancelled: %w", in.Job, ctx.Err()))
		return "", ctx.Err()
	case <-timer.C:
	}
	fmt.Printf("[tool] end %s\n", in.Job)
	return "completed " + in.Job, nil
}

func (d *demo) buildSpec() scenarioSpec {
	isTool := d.scenario == "tool_batch" || d.scenario == "multi_input"
	spec := scenarioSpec{
		isTool:      isTool,
		question:    initialPrompt,
		instruction: "Follow the latest user instructions. Do not call tools unless asked.",
		maxLLMCalls: 4,
	}
	workTool := function.NewFunctionTool(
		d.work,
		function.WithName("work"),
		function.WithDescription("Complete a local job. job must be A, B, or C."),
	)
	switch {
	case d.config.noSteer && !isTool:
		spec.question = "Q1: Give a 3-sentence summary of software release testing best practices."
		spec.instruction = "Answer concisely in 3 short sentences."
		spec.maxLLMCalls = 2
	case d.scenario == "preflight":
		if d.config.benchPrompt {
			spec.question = initialPrompt
			spec.instruction = "Follow the latest user instructions concisely. If a newer user message replaces the task, follow only the newer instruction."
		} else {
			spec.question = "Q1: Briefly describe software release readiness."
			spec.instruction = "Follow every user instruction carefully and reply in one short sentence."
		}
		spec.maxLLMCalls = 2
	case d.scenario == "stream" && !d.config.interrupt && !d.config.benchPrompt:
		spec.question = "Q1: Give a 2-sentence overview of software release readiness."
		spec.instruction = "Follow the latest user instructions concisely."
	case isTool && d.config.beforeAdmission:
		spec.question = "Q1: Call work for jobs A and B in ONE assistant tool-call batch, then summarize all results."
		spec.instruction = "When asked for jobs A and B, call work for each requested job in ONE response. If a newer user message tells you to only use job A and not job B: if job A has not been called yet, call work ONLY for job A; if tool results for job A are already in the conversation, do NOT call any tools and reply immediately in one short sentence."
		spec.tools = []tool.Tool{workTool}
	case isTool:
		spec.question = "Q1: Call work for jobs " + requestedJobsText(d.config.calls) + " in ONE assistant tool-call batch, then summarize all results."
		spec.instruction = "Your first response must contain exactly one work tool call for EACH requested job, all in the SAME response. Do not call any job twice. After tool results, follow the newer user instructions and answer briefly."
		spec.tools = []tool.Tool{workTool}
	}
	return spec
}

func requestedJobsText(calls int) string {
	switch calls {
	case 1:
		return "A"
	case 2:
		return "A, B"
	default:
		return "A, B, C"
	}
}

func (d *demo) buildCallbacks(isTool bool) *model.Callbacks {
	callbacks := model.NewCallbacks()
	callbacks.RegisterBeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
		d.mu.Lock()
		d.requests = append(d.requests, append([]model.Message(nil), args.Request.Messages...))
		n := len(d.requests)
		d.mu.Unlock()
		fmt.Printf("[model] request %d request_id=%s\n", n, d.requestID)
		if isTool && shouldDisableToolsForRequest(d.config.beforeAdmission, d.config.interrupt, n) {
			args.Request.Tools = nil
		}
		return nil, nil
	})
	if d.scenario == "tool_batch" && d.config.beforeAdmission {
		callbacks.RegisterAfterModel(func(_ context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
			if args.Response != nil && !args.Response.IsPartial && args.Response.IsToolCallResponse() {
				d.mu.Lock()
				reqCount := len(d.requests)
				d.mu.Unlock()
				if reqCount == 1 {
					d.enqueueDefault()
				}
			}
			return nil, nil
		})
	}
	return callbacks
}

func shouldDisableToolsForRequest(beforeAdmission, interrupt bool, reqNum int) bool {
	if beforeAdmission && interrupt {
		return reqNum >= 3
	}
	return reqNum > 1
}

func (d *demo) buildAgent(spec scenarioSpec) *llmagent.LLMAgent {
	provider := openai.New(d.config.model, openai.WithHTTPClientOptions(openai.WithHTTPClientTransport(transport{d})))
	maxTokens := 4096
	genCfg := model.GenerationConfig{
		Stream:    d.config.stream,
		MaxTokens: &maxTokens,
	}
	if d.config.temperature >= 0 {
		temp := d.config.temperature
		genCfg.Temperature = &temp
	}
	agentOpts := []llmagent.Option{
		llmagent.WithModel(provider),
		llmagent.WithInstruction(spec.instruction),
		llmagent.WithTools(spec.tools),
		llmagent.WithModelCallbacks(d.buildCallbacks(spec.isTool)),
		llmagent.WithInterruptOnUserMessage(d.config.interrupt),
		llmagent.WithEnableParallelTools(d.config.parallel),
		llmagent.WithMaxLLMCalls(spec.maxLLMCalls),
		llmagent.WithGenerationConfig(genCfg),
	}
	if d.scenario == "preflight" {
		var selectorCalls atomic.Int32
		agentOpts = append(agentOpts, llmagent.WithModelSelector(func(context.Context, *agent.Invocation) (model.Model, error) {
			if selectorCalls.Add(1) == 1 {
				d.enqueueDefault()
			}
			return provider, nil
		}))
	}
	return llmagent.New("steer-agent", agentOpts...)
}

func run(ctx context.Context, scenario string, c config) error {
	started := time.Now()
	d := &demo{
		config:         c,
		scenario:       scenario,
		requestID:      fmt.Sprintf("steer-%d", time.Now().UnixNano()),
		counts:         map[string]int{},
		cancelFinished: make(chan struct{}),
	}
	spec := d.buildSpec()
	d.runner = runner.NewRunner("steer-examples", d.buildAgent(spec), runner.WithPersistInterruptedAssistant(c.persist))
	defer d.runner.Close()

	fmt.Printf("Scenario: %s Model: %s RequestID: %s\n", scenario, c.model, d.requestID)
	runOpts := []agent.RunOption{agent.WithRequestID(d.requestID)}
	if c.perCall {
		runOpts = append(runOpts, agent.WithToolResultEventPerCallEnabled(true))
	}
	events, err := d.runner.Run(ctx, "demo-user", d.requestID, model.NewUserMessage(spec.question), runOpts...)
	if err != nil {
		return err
	}

	obs := d.consumeEvents(events)
	if err := d.finalizeRun(ctx); err != nil {
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.firstErr != nil {
		return d.firstErr
	}
	if c.check {
		if err := d.verify(spec, obs); err != nil {
			return err
		}
		fmt.Println("PASS: scenario invariants verified")
	}
	d.printSummary(started, obs)
	return nil
}

func (d *demo) consumeEvents(events <-chan *event.Event) *runObservation {
	obs := &runObservation{
		seenStreamDelta: map[string]bool{},
	}
	for evt := range events {
		d.observeEvent(evt, obs)
	}
	return obs
}

func (d *demo) observeEvent(evt *event.Event, obs *runObservation) {
	if evt.Response == nil {
		return
	}
	if obs.invocationID == "" {
		obs.invocationID = evt.InvocationID
	}
	if evt.InvocationID != obs.invocationID || evt.RequestID != d.requestID {
		d.fail(errors.New("run identity changed"))
	}
	if evt.IsRunnerCompletion() {
		obs.completions++
		if !d.isQueuedZero() {
			obs.doneAfter = d.sinceQueued()
		}
		fmt.Println("[run] completion")
		return
	}
	if evt.Error != nil {
		d.fail(fmt.Errorf("model/run error: %s", evt.Error.Message))
		return
	}
	if evt.Object == model.ObjectTypeModelInterrupted {
		obs.markers++
		obs.interruptedAfter = d.sinceQueued()
		obs.oldID = evt.Response.ID
		fmt.Printf("[model] interrupted response_id=%s\n", obs.oldID)
		return
	}
	if obs.oldID != "" && evt.Response.ID == obs.oldID {
		d.fail(errors.New("old response appeared after interruption"))
	}
	if !evt.IsPartial && evt.Usage != nil &&
		(evt.Usage.PromptTokens > 0 || evt.Usage.CompletionTokens > 0 || evt.Usage.TotalTokens > 0) {
		obs.promptTokens += evt.Usage.PromptTokens
		obs.completionTokens += evt.Usage.CompletionTokens
		obs.totalTokens += evt.Usage.TotalTokens
		if evt.Usage.PromptTokens > 0 {
			obs.lastPromptTokens = evt.Usage.PromptTokens
		}
	}
	if evt.Object == model.ObjectTypeToolResponse {
		obs.toolResponseEvents++
	}
	for _, choice := range evt.Choices {
		d.observeChoice(evt, choice, obs)
	}
}

func (d *demo) observeChoice(evt *event.Event, choice model.Choice, obs *runObservation) {
	if choice.Message.Role == model.RoleUser {
		obs.consumed = append(obs.consumed, choice.Message.Content)
		obs.consumedAfter = d.sinceQueued()
		fmt.Printf("[queue] consumed %s\n", choice.Message.Content)
	}
	if choice.Message.Role == model.RoleTool {
		fmt.Printf("[tool] result %s\n", choice.Message.Content)
	}
	if !evt.IsPartial && len(choice.Message.ToolCalls) > 0 {
		fmt.Printf("[model] accepted %d tool calls\n", len(choice.Message.ToolCalls))
	}
	if !evt.IsPartial && choice.Message.Role == model.RoleAssistant {
		finish := ""
		if choice.FinishReason != nil {
			finish = *choice.FinishReason
		}
		fmt.Printf("[model] completed response_id=%s finish=%s text_bytes=%d tool_calls=%d\n",
			evt.Response.ID, finish, len(choice.Message.Content), len(choice.Message.ToolCalls))
	}
	if d.scenario == "cancel" && evt.IsPartial && choice.Delta.ReasoningContent != "" {
		fmt.Println("[model] received a reasoning delta")
		d.enqueueDefault()
	}
	if evt.IsPartial && choice.Delta.Content != "" {
		obs.seenStreamDelta[evt.Response.ID] = true
		if obs.markers == 0 {
			obs.interruptedText.WriteString(choice.Delta.Content)
		}
		if !d.isQueuedZero() {
			if len(obs.consumed) == 0 {
				obs.wastedBytes += len(choice.Delta.Content)
				obs.wastedChunks++
			} else if obs.newTTFTAfter == 0 {
				obs.newTTFTAfter = d.sinceQueued()
			}
		}
		fmt.Printf("[assistant] delta response_id=%s %s\n", evt.Response.ID, strings.TrimSpace(choice.Delta.Content))
		if d.scenario == "stream" || d.scenario == "cancel" {
			d.enqueueDefault()
		}
	}
	if !evt.IsPartial && choice.Message.Role == model.RoleAssistant && choice.Message.Content != "" {
		if !d.isQueuedZero() && !obs.seenStreamDelta[evt.Response.ID] {
			if len(obs.consumed) == 0 {
				obs.wastedBytes += len(choice.Message.Content)
				obs.wastedChunks++
			} else if obs.newTTFTAfter == 0 {
				obs.newTTFTAfter = d.sinceQueued()
			}
		}
		obs.finalAnswer = true
		fmt.Printf("[assistant] %s\n", choice.Message.Content)
	}
}

func (d *demo) isQueuedZero() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queuedAt.IsZero()
}

func (d *demo) sinceQueued() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.queuedAt.IsZero() {
		return 0
	}
	return time.Since(d.queuedAt)
}

func (d *demo) finalizeRun(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if d.config.check && d.scenario == "cancel" && d.transportCalls.Load() >= 2 {
		select {
		case <-d.cancelFinished:
		case <-ctx.Done():
			return fmt.Errorf("waiting for cancelled provider request: %w", ctx.Err())
		}
	}
	if d.config.check {
		if lateErr := runner.EnqueueUserMessage(d.runner, d.requestID, model.NewUserMessage("late")); !errors.Is(lateErr, runner.ErrRunNotFound) {
			return fmt.Errorf("expected ErrRunNotFound after run close, got %v", lateErr)
		}
	}
	return nil
}

func (d *demo) printSummary(started time.Time, obs *runObservation) {
	toolTotal := 0
	for _, c := range d.counts {
		toolTotal += c
	}
	summary := map[string]any{
		"scenario":                    d.scenario,
		"interrupt":                   d.config.interrupt,
		"stream":                      d.config.stream,
		"no_steer":                    d.config.noSteer,
		"status":                      "PASS",
		"model_requests":              len(d.requests),
		"interruptions":               obs.markers,
		"completions":                 obs.completions,
		"tool_response_events":        obs.toolResponseEvents,
		"tool_calls_executed":         toolTotal,
		"tool_counts":                 d.counts,
		"duration_ms":                 time.Since(started).Milliseconds(),
		"checked":                     d.config.check,
		"enqueue_to_interrupt_ms":     obs.interruptedAfter.Milliseconds(),
		"enqueue_to_consumed_ms":      obs.consumedAfter.Milliseconds(),
		"enqueue_to_new_ttft_ms":      obs.newTTFTAfter.Milliseconds(),
		"enqueue_to_done_ms":          obs.doneAfter.Milliseconds(),
		"wasted_bytes_after_enqueue":  obs.wastedBytes,
		"wasted_chunks_after_enqueue": obs.wastedChunks,
		"prompt_tokens":               obs.promptTokens,
		"completion_tokens":           obs.completionTokens,
		"total_tokens":                obs.totalTokens,
		"last_prompt_tokens":          obs.lastPromptTokens,
	}
	payload, _ := json.Marshal(summary)
	fmt.Println(string(payload))
}

func (d *demo) verify(spec scenarioSpec, obs *runObservation) error {
	if obs.completions != 1 {
		return fmt.Errorf("expected one completion, got %d", obs.completions)
	}
	if d.config.noSteer {
		if obs.markers != 0 || len(obs.consumed) != 0 {
			return fmt.Errorf("no-steer expected 0 interruptions and 0 consumed inputs, got markers=%d consumed=%d", obs.markers, len(obs.consumed))
		}
		if !obs.finalAnswer {
			return errors.New("missing final answer")
		}
		if spec.isTool {
			return d.verifyToolBatchCounts(obs.toolResponseEvents)
		}
		return nil
	}
	if len(d.enqueued) == 0 || !equalStrings(obs.consumed, d.enqueued) {
		return fmt.Errorf("queued input was not consumed exactly once in FIFO order: got=%q want=%q", obs.consumed, d.enqueued)
	}
	switch {
	case d.scenario == "preflight":
		return d.verifyPreflight(spec, obs)
	case d.scenario == "tool_batch" && d.config.beforeAdmission:
		return d.verifyBeforeAdmission(spec, obs)
	default:
		return d.verifyTwoRequestScenario(spec, obs)
	}
}

func (d *demo) verifyPreflight(spec scenarioSpec, obs *runObservation) error {
	if !d.config.interrupt {
		return d.verifyTwoRequestScenario(spec, obs)
	}
	if len(d.requests) != 1 {
		return fmt.Errorf("scenario not covered: preflight expected 1 model request, got %d", len(d.requests))
	}
	if obs.markers != 0 {
		return fmt.Errorf("preflight must not emit model.interrupted, got %d", obs.markers)
	}
	if !obs.finalAnswer {
		return errors.New("missing final answer")
	}
	expected := append([]string{spec.question}, d.enqueued...)
	if users := collectUserMessages(d.requests[0]); !equalStrings(users, expected) {
		return fmt.Errorf("unexpected preflight request history: user messages=%q", users)
	}
	return nil
}

func (d *demo) verifyBeforeAdmission(spec scenarioSpec, obs *runObservation) error {
	if !d.config.interrupt {
		if obs.markers != 0 {
			return fmt.Errorf("queued mode expected 0 interruptions, got %d", obs.markers)
		}
		if len(d.requests) < 2 {
			return fmt.Errorf("scenario not covered: queued before-admission expected at least 2 model requests, got %d", len(d.requests))
		}
		if !obs.finalAnswer {
			return errors.New("missing final answer")
		}
		if d.counts["A"] < 1 || d.counts["B"] != 1 {
			return fmt.Errorf("scenario not covered: queued mode expected jobs A>=1, B=1, got A=%d, B=%d", d.counts["A"], d.counts["B"])
		}
		return nil
	}
	if obs.markers != 1 {
		return fmt.Errorf("scenario not covered: expected 1 pre-admission interruption, got %d", obs.markers)
	}
	if len(d.requests) < 2 {
		return fmt.Errorf("scenario not covered: expected at least 2 model requests, got %d", len(d.requests))
	}
	if !obs.finalAnswer {
		return errors.New("missing final answer")
	}
	for _, msg := range d.requests[1] {
		if len(msg.ToolCalls) > 0 || msg.Role == model.RoleTool {
			return errors.New("interrupted pre-admission tool batch leaked into M2 history")
		}
	}
	expected := append([]string{spec.question}, d.enqueued...)
	if users := collectUserMessages(d.requests[1]); !equalStrings(users, expected) {
		return fmt.Errorf("unexpected M2 history: user messages=%q", users)
	}
	if d.counts["B"] != 0 {
		return fmt.Errorf("scenario not covered: job B should never run after pre-admission steer, ran %d times", d.counts["B"])
	}
	if d.counts["A"] != 1 {
		return fmt.Errorf("scenario not covered: expected job A to run once in M2, ran %d times", d.counts["A"])
	}
	return nil
}

func (d *demo) verifyTwoRequestScenario(spec scenarioSpec, obs *runObservation) error {
	if d.scenario == "cancel" && (!d.cancelAccepted.Load() || !d.cancelObserved.Load()) {
		return errors.New("run cancellation was not accepted and observed by the provider request")
	}
	if len(d.requests) != 2 {
		return fmt.Errorf("scenario not covered: expected two model requests, got %d", len(d.requests))
	}
	wantMarkers := 1
	if spec.isTool || !d.config.interrupt {
		wantMarkers = 0
	}
	if obs.markers != wantMarkers {
		return fmt.Errorf("scenario not covered: expected %d interruptions, got %d", wantMarkers, obs.markers)
	}
	if d.scenario != "cancel" && !obs.finalAnswer {
		return errors.New("missing final answer")
	}
	if d.scenario == "cancel" && d.transportCalls.Load() < 2 {
		return errors.New("second provider request was not sent before cancellation")
	}
	if err := d.verifySecondRequestHistory(spec, obs); err != nil {
		return err
	}
	if spec.isTool {
		return d.verifyToolBatchCounts(obs.toolResponseEvents)
	}
	return nil
}

func (d *demo) verifySecondRequestHistory(spec scenarioSpec, obs *runObservation) error {
	last := d.requests[1]
	users := []string{}
	results := 0
	assistantBeforeQ2 := false
	for _, message := range last {
		if message.Role == model.RoleTool {
			results++
		}
		if message.Role == model.RoleAssistant && message.Content != "" && len(users) == 1 {
			assistantBeforeQ2 = true
		}
		if message.Role == model.RoleUser {
			users = append(users, message.Content)
			if message.Content == updatePrompt && spec.isTool && results != d.config.calls {
				return fmt.Errorf("input appeared before all %d tool results (saw %d)", d.config.calls, results)
			}
		}
	}
	expected := append([]string{spec.question}, d.enqueued...)
	if !equalStrings(users, expected) {
		return fmt.Errorf("unexpected request history: user messages=%q", users)
	}
	if d.scenario == "stream" {
		return d.verifyStreamDraft(last, assistantBeforeQ2, obs.interruptedText.String())
	}
	return nil
}

func (d *demo) verifyStreamDraft(last []model.Message, assistantBeforeQ2 bool, interruptedText string) error {
	if !d.config.interrupt {
		if !assistantBeforeQ2 {
			return errors.New("queued mode follow-up M2 missing committed R1 before Q2")
		}
		return nil
	}
	found := false
	for _, message := range last {
		if message.Role == model.RoleAssistant && message.Content == interruptedText && message.Content != "" {
			found = true
		}
	}
	if found != d.config.persist {
		return errors.New("interrupted text persistence did not match configuration")
	}
	return nil
}

func (d *demo) verifyToolBatchCounts(toolResponseEvents int) error {
	expectedJobs := []string{"A", "B", "C"}[:d.config.calls]
	for _, job := range []string{"A", "B", "C"} {
		want := 0
		for _, e := range expectedJobs {
			if e == job {
				want = 1
			}
		}
		if d.counts[job] != want {
			return fmt.Errorf("scenario not covered: job %s ran %d times, expected %d", job, d.counts[job], want)
		}
	}
	wantToolEvents := 1
	if d.config.perCall && d.config.calls > 1 {
		wantToolEvents = d.config.calls
	}
	if toolResponseEvents != wantToolEvents {
		return fmt.Errorf("expected %d tool.response events, got %d", wantToolEvents, toolResponseEvents)
	}
	return nil
}

func collectUserMessages(messages []model.Message) []string {
	var users []string
	for _, m := range messages {
		if m.Role == model.RoleUser {
			users = append(users, m.Content)
		}
	}
	return users
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
