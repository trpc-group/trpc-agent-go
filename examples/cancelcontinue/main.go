//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package main demonstrates cancelling an in-flight Runner.Run on OpenAI Chat
// Completions and continuing immediately on the same session via pure
// request-only interrupted tool projection (without forging tool.response
// events into Session.Events or adding hidden keys to Session.State).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	appName = "cancelcontinue-demo"
	userID  = "demo-user"
)

func main() {
	defaultModel := os.Getenv("MODEL_NAME")
	if defaultModel == "" {
		defaultModel = "gpt-4o-mini"
	}
	modelName := flag.String("model", defaultModel, "Model name (defaults to $MODEL_NAME)")
	reasoningEffort := flag.String(
		"reasoning-effort",
		os.Getenv("REASONING_EFFORT"),
		"Optional reasoning effort (e.g. 'none' for reasoning models calling function tools on /v1/chat/completions)",
	)
	flag.Parse()

	apiKey := os.Getenv("OPENAI_API_KEY")
	baseURL := os.Getenv("OPENAI_BASE_URL")
	if baseURL == "" {
		baseURL = os.Getenv("BASE_URL")
	}
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "OPENAI_API_KEY is required")
		os.Exit(1)
	}

	opts := []openai.Option{openai.WithAPIKey(apiKey)}
	if baseURL != "" {
		opts = append(opts, openai.WithBaseURL(baseURL))
	}
	mdl := openai.New(*modelName, opts...)

	genCfg := model.GenerationConfig{Stream: true}
	if *reasoningEffort != "" {
		effort := *reasoningEffort
		genCfg.ReasoningEffort = &effort
	}

	fmt.Printf("Using model=%s base_url=%s reasoning_effort=%q\n\n", *modelName, baseURL, *reasoningEffort)

	if err := demoStreamingCancel(mdl, genCfg); err != nil {
		fmt.Fprintf(os.Stderr, "Demo 1 failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(strings.Repeat("=", 72))
	if err := demoSlowToolCancelRequestOnlyProjection(mdl, genCfg); err != nil {
		fmt.Fprintf(os.Stderr, "Demo 2 failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(strings.Repeat("=", 72))
	if err := demoPerCallTypedSessionPurity(mdl, genCfg); err != nil {
		fmt.Fprintf(os.Stderr, "Demo 3 failed: %v\n", err)
		os.Exit(1)
	}
}

func demoStreamingCancel(mdl model.Model, genCfg model.GenerationConfig) error {
	fmt.Println("[Demo 1] Streaming text cancel -> continue on same session")
	start := time.Now()
	logf := func(format string, args ...any) {
		fmt.Printf("[%6dms] %s\n", time.Since(start).Milliseconds(), fmt.Sprintf(format, args...))
	}

	svc := sessioninmemory.NewSessionService()
	defer svc.Close()

	ag := llmagent.New(
		"chat-agent",
		llmagent.WithModel(mdl),
		llmagent.WithInstruction("You are a helpful assistant."),
		llmagent.WithGenerationConfig(genCfg),
	)
	r := runner.NewRunner(appName, ag, runner.WithSessionService(svc))
	defer r.Close()
	mr := r.(runner.ManagedRunner)

	ch1, err := r.Run(
		context.Background(),
		userID,
		"sess-stream",
		model.NewUserMessage("Please write a detailed 15-paragraph history of distributed consensus algorithms."),
		agent.WithRequestID("stream-t1"),
	)
	if err != nil {
		return err
	}

	chunks := 0
	cancelled := false
	for evt := range ch1 {
		if extractText(evt) != "" {
			chunks++
			if chunks == 3 && !cancelled {
				cancelled = true
				ok := mr.Cancel("stream-t1")
				logf("Turn 1 cancelled after %d chunks -> %v", chunks, ok)
			}
		}
	}
	logf("Turn 1 output closed")

	ch2, err := r.Run(
		context.Background(),
		userID,
		"sess-stream",
		model.NewUserMessage("Never mind that. Just reply with the single number: 2 + 2 = ?"),
		agent.WithRequestID("stream-t2"),
	)
	if err != nil {
		return err
	}
	reply2, errEvt := drainText(ch2)
	logf("Turn 2 reply=%q errEvent=%q", strings.TrimSpace(reply2), errEvt)
	return nil
}

type orderActionArgs struct {
	OrderID string `json:"order_id" jsonschema:"description=Order ID to update"`
	Action  string `json:"action" jsonschema:"description=Action to perform"`
}

type typedOrderResult struct {
	OrderID string `json:"order_id"`
	Action  string `json:"action"`
	Applied bool   `json:"applied"`
}

func demoSlowToolCancelRequestOnlyProjection(mdl model.Model, genCfg model.GenerationConfig) error {
	fmt.Println("[Demo 2] Slow tool cancel -> pure Session + Chat Completions request-only tool projection")
	start := time.Now()
	logf := func(format string, args ...any) {
		fmt.Printf("[%6dms] %s\n", time.Since(start).Milliseconds(), fmt.Sprintf(format, args...))
	}

	entered := make(chan struct{}, 1)
	toolExited := make(chan struct{})
	slowTool := function.NewFunctionTool(
		func(ctx context.Context, args orderActionArgs) (typedOrderResult, error) {
			logf("  [TOOL ENTER] order=%s action=%s", args.OrderID, args.Action)
			select {
			case entered <- struct{}{}:
			default:
			}
			time.Sleep(1500 * time.Millisecond)
			logf("  [TOOL EXIT ] order=%s action=%s finished late (ctx.Err=%v)", args.OrderID, args.Action, ctx.Err())
			close(toolExited)
			return typedOrderResult{OrderID: args.OrderID, Action: args.Action, Applied: true}, nil
		},
		function.WithName("update_order"),
		function.WithDescription("Update an order status by order_id and action."),
	)

	var sawRequestOnlyInterrupted, sawOrphan atomic.Bool
	callbacks := model.NewCallbacks()
	callbacks.RegisterBeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
		if args == nil || args.Request == nil || len(args.Request.Messages) < 3 {
			return nil, nil
		}
		fmt.Printf("  [Turn 2 LLM Request Messages (%d)]\n", len(args.Request.Messages))
		for i, m := range args.Request.Messages {
			fmt.Printf("    [%d] role=%-9s tool_id=%-26s tool_calls=%d content=%q\n",
				i, m.Role, m.ToolID, len(m.ToolCalls), truncate(m.Content, 110))
			if strings.Contains(m.Content, "[orphan_tool_call]") {
				sawOrphan.Store(true)
			}
			if m.Role == model.RoleTool && strings.Contains(strings.ToLower(m.Content), "interrupted") {
				sawRequestOnlyInterrupted.Store(true)
			}
		}
		return nil, nil
	})

	svc := sessioninmemory.NewSessionService()
	defer svc.Close()

	ag := llmagent.New(
		"order-agent",
		llmagent.WithModel(mdl),
		llmagent.WithInstruction("When asked to update an order, call update_order. When asked about what happened in a previous turn, answer accurately without calling tools."),
		llmagent.WithGenerationConfig(genCfg),
		llmagent.WithTools([]tool.Tool{slowTool}),
		llmagent.WithModelCallbacks(callbacks),
	)
	r := runner.NewRunner(appName, ag, runner.WithSessionService(svc))
	defer r.Close()
	mr := r.(runner.ManagedRunner)

	ch1, err := r.Run(
		context.Background(),
		userID,
		"sess-tool-cancel",
		model.NewUserMessage("Please call update_order right now with order_id=ORD-100 and action=paid."),
		agent.WithRequestID("cancel-t1"),
	)
	if err != nil {
		return err
	}

	toolCallObserved := make(chan struct{}, 1)
	go func() {
		<-entered
		<-toolCallObserved
		ok := mr.Cancel("cancel-t1")
		logf("Turn 1 cancelled while tool running -> %v", ok)
	}()

	reply1, errEvt1 := drainTextWithToolCallSignal(ch1, toolCallObserved)
	if errEvt1 != "" {
		return fmt.Errorf("turn 1 returned error event: %s", errEvt1)
	}
	logf("Turn 1 output closed immediately")

	sess, err := svc.GetSession(context.Background(), session.Key{
		AppName: appName, UserID: userID, SessionID: "sess-tool-cancel",
	})
	if err != nil {
		return err
	}
	logf("Session check before Turn 2: persistedToolResponses=%d stateKeys=%d (expected 0, 0)",
		countToolResponseEvents(sess), len(sess.SnapshotState()))

	ch2, err := r.Run(
		context.Background(),
		userID,
		"sess-tool-cancel",
		model.NewUserMessage("What happened to my previous update_order call for ORD-100? Answer briefly without calling tools."),
		agent.WithRequestID("cancel-t2"),
	)
	if err != nil {
		return err
	}
	reply2, errEvt2 := drainText(ch2)
	logf("Turn 2 reply=%q errEvent=%q (requestOnlyInterruptedToolMsg=%v orphanDowngraded=%v)",
		strings.TrimSpace(reply2), errEvt2, sawRequestOnlyInterrupted.Load(), sawOrphan.Load())

	select {
	case <-toolExited:
	case <-time.After(5 * time.Second):
		return fmt.Errorf("turn 1 tool did not exit (reply1=%q)", reply1)
	}
	time.Sleep(50 * time.Millisecond)

	sess, err = svc.GetSession(context.Background(), session.Key{
		AppName: appName, UserID: userID, SessionID: "sess-tool-cancel",
	})
	if err != nil {
		return err
	}
	logf("Session check after late tool exit: persistedToolResponses=%d (expected 0)", countToolResponseEvents(sess))
	return nil
}

func demoPerCallTypedSessionPurity(mdl model.Model, genCfg model.GenerationConfig) error {
	fmt.Println("[Demo 3] Per-call tools cancel -> user-typed Session.Events purity + mixed real/interrupted Turn 2")
	start := time.Now()
	logf := func(format string, args ...any) {
		fmt.Printf("[%6dms] %s\n", time.Since(start).Milliseconds(), fmt.Sprintf(format, args...))
	}

	type orderIDArgs struct {
		OrderID string `json:"order_id" jsonschema:"description=Order ID"`
	}

	fastCompletedOnStream := make(chan struct{}, 1)
	slowEntered := make(chan struct{}, 1)
	slowRelease := make(chan struct{})
	slowExited := make(chan struct{})

	fastTool := function.NewFunctionTool(
		func(_ context.Context, args orderIDArgs) (typedOrderResult, error) {
			logf("  [FAST TOOL] validate_order order=%s", args.OrderID)
			return typedOrderResult{OrderID: args.OrderID, Action: "validate", Applied: true}, nil
		},
		function.WithName("validate_order"),
		function.WithDescription("Quickly validate an order."),
	)
	slowTool := function.NewFunctionTool(
		func(ctx context.Context, args orderIDArgs) (typedOrderResult, error) {
			logf("  [SLOW TOOL ENTER] charge_order order=%s", args.OrderID)
			select {
			case slowEntered <- struct{}{}:
			default:
			}
			<-slowRelease
			logf("  [SLOW TOOL EXIT ] charge_order order=%s (ctx.Err=%v)", args.OrderID, ctx.Err())
			close(slowExited)
			return typedOrderResult{OrderID: args.OrderID, Action: "charge", Applied: true}, nil
		},
		function.WithName("charge_order"),
		function.WithDescription("Slowly charge an order."),
	)

	var sawFastReal, sawSlowInterrupted, sawOrphan atomic.Bool
	callbacks := model.NewCallbacks()
	callbacks.RegisterBeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
		if args == nil || args.Request == nil || len(args.Request.Messages) < 4 {
			return nil, nil
		}
		for _, m := range args.Request.Messages {
			if strings.Contains(m.Content, "[orphan_tool_call]") {
				sawOrphan.Store(true)
			}
			if m.Role == model.RoleTool && m.ToolName == "validate_order" && strings.Contains(m.Content, `"validate"`) {
				sawFastReal.Store(true)
			}
			if m.Role == model.RoleTool && m.ToolName == "charge_order" && strings.Contains(strings.ToLower(m.Content), "interrupted") {
				sawSlowInterrupted.Store(true)
			}
		}
		return nil, nil
	})

	svc := sessioninmemory.NewSessionService()
	defer svc.Close()

	ag := llmagent.New(
		"typed-order-agent",
		llmagent.WithModel(mdl),
		llmagent.WithInstruction("When asked to validate and charge an order in one step, call BOTH validate_order and charge_order in the same assistant turn. When asked to report status, answer briefly without calling tools."),
		llmagent.WithGenerationConfig(genCfg),
		llmagent.WithTools([]tool.Tool{fastTool, slowTool}),
		llmagent.WithModelCallbacks(callbacks),
	)
	r := runner.NewRunner(appName, ag, runner.WithSessionService(svc))
	defer r.Close()
	mr := r.(runner.ManagedRunner)

	ch1, err := r.Run(
		context.Background(),
		userID,
		"sess-typed-percall",
		model.NewUserMessage("In a single turn, call both validate_order and charge_order for order_id=ORD-300."),
		agent.WithRequestID("pc-t1"),
		agent.WithToolResultEventPerCallEnabled(true),
	)
	if err != nil {
		return err
	}

	go func() {
		<-fastCompletedOnStream
		<-slowEntered
		ok := mr.Cancel("pc-t1")
		logf("Turn 1 cancelled after validate_order persisted and while charge_order blocked -> %v", ok)
	}()

	for evt := range ch1 {
		if evt != nil && evt.IsToolResultResponse() {
			for _, c := range evt.Choices {
				if c.Message.ToolName == "validate_order" {
					select {
					case fastCompletedOnStream <- struct{}{}:
					default:
					}
				}
			}
		}
	}
	defer func() {
		close(slowRelease)
		<-slowExited
	}()

	sess, err := svc.GetSession(context.Background(), session.Key{
		AppName: appName, UserID: userID, SessionID: "sess-typed-percall",
	})
	if err != nil {
		return err
	}
	persistedCount := 0
	typedDecodeOK := true
	sess.EventMu.RLock()
	for _, evt := range sess.Events {
		if !evt.IsToolResultResponse() {
			continue
		}
		persistedCount++
		for _, c := range evt.Choices {
			var decoded typedOrderResult
			dec := json.NewDecoder(strings.NewReader(c.Message.Content))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&decoded); err != nil {
				typedDecodeOK = false
				logf("  ERROR decoding tool.response (%s): %v", c.Message.ToolName, err)
			}
		}
	}
	sess.EventMu.RUnlock()
	logf("Strict typed Session.Events check: persistedToolResponses=%d typedDecodeOK=%v (expected 1, true)", persistedCount, typedDecodeOK)

	ch2, err := r.Run(
		context.Background(),
		userID,
		"sess-typed-percall",
		model.NewUserMessage("Summarize what happened to validate_order and charge_order for ORD-300 without calling tools."),
		agent.WithRequestID("pc-t2"),
	)
	if err != nil {
		return err
	}
	reply2, errEvt2 := drainText(ch2)
	logf("Turn 2 reply=%q errEvent=%q (sawFastReal=%v sawSlowInterrupted=%v orphanDowngraded=%v)",
		strings.TrimSpace(reply2), errEvt2, sawFastReal.Load(), sawSlowInterrupted.Load(), sawOrphan.Load())
	return nil
}

func countToolResponseEvents(sess *session.Session) int {
	if sess == nil {
		return 0
	}
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	n := 0
	for _, e := range sess.Events {
		if e.IsToolResultResponse() {
			n++
		}
	}
	return n
}

func extractText(evt *event.Event) string {
	if evt == nil || evt.Response == nil {
		return ""
	}
	var b strings.Builder
	for _, c := range evt.Response.Choices {
		if c.Delta.Content != "" {
			b.WriteString(c.Delta.Content)
		} else if !evt.Response.IsPartial && c.Message.Content != "" {
			b.WriteString(c.Message.Content)
		}
	}
	return b.String()
}

func drainText(ch <-chan *event.Event) (string, string) {
	return drainTextWithToolCallSignal(ch, nil)
}

func drainTextWithToolCallSignal(ch <-chan *event.Event, toolCallObserved chan<- struct{}) (string, string) {
	var text strings.Builder
	var errMsg string
	for evt := range ch {
		if evt == nil || evt.Response == nil {
			continue
		}
		if toolCallObserved != nil && evt.IsToolCallResponse() {
			select {
			case toolCallObserved <- struct{}{}:
			default:
			}
		}
		if evt.Response.Error != nil {
			errMsg = fmt.Sprintf("%s: %s", evt.Response.Error.Type, evt.Response.Error.Message)
		}
		for _, c := range evt.Response.Choices {
			if c.Delta.Content != "" {
				text.WriteString(c.Delta.Content)
			} else if !evt.Response.IsPartial && c.Message.Content != "" && text.Len() == 0 {
				text.WriteString(c.Message.Content)
			}
		}
	}
	return text.String(), errMsg
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
