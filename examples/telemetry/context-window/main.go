//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates context window observability using an in-memory
// OpenTelemetry pipeline. It uses a deterministic fake model so no API key or
// external collector is required. Run it with:
//
//	go run ./telemetry/context-window
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	ametric "trpc.group/trpc-go/trpc-agent-go/telemetry/metric"
	semconvmetrics "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/metrics"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
	atrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	appName   = "context-window-demo"
	agentName = "context-window-agent"
	userID    = "demo-user"
	sessionID = "demo-session"
	// contextWindow is small on purpose so ratios are easy to read.
	contextWindow = 4000
)

// demoModel is a deterministic fake model that reports plausible prompt usage
// based on the request size. It never calls a real provider.
type demoModel struct{}

func (demoModel) Info() model.Info {
	return model.Info{Name: "demo-model", ContextWindow: contextWindow}
}

func (demoModel) GenerateContent(
	_ context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	promptTokens := 420 // Simulated protocol and tokenizer overhead.
	for _, msg := range req.Messages {
		promptTokens += len([]rune(msg.Content)) / 4
	}
	completionTokens := 36
	resp := &model.Response{
		ID:    "demo-response",
		Model: "demo-model",
		Done:  true,
		Usage: &model.Usage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		},
		Choices: []model.Choice{{
			Index:   0,
			Message: model.NewAssistantMessage("收到，这是离线演示模型生成的回复。"),
		}},
	}
	ch := make(chan *model.Response, 1)
	ch <- resp
	close(ch)
	return ch, nil
}

type searchArgs struct {
	Query string `json:"query" description:"Keywords to search for in the knowledge base."`
}

type createTicketArgs struct {
	Title    string `json:"title" description:"Short ticket title."`
	Priority string `json:"priority" description:"Ticket priority: low, medium or high."`
}

// demoTools builds a few tools with different origins so the tools segment can
// be split into function, MCP, and sub-agent contributions.
func demoTools() []tool.Tool {
	search := function.NewFunctionTool(
		func(context.Context, searchArgs) (string, error) { return "demo result", nil },
		function.WithName("knowledge_search"),
		function.WithDescription("Search the internal knowledge base and return ranked snippets "+
			"that help answer product, billing, and account questions. Prefer this tool "+
			"before answering factual questions about internal documentation."),
	)
	mcpSearch := function.NewFunctionTool(
		func(context.Context, searchArgs) (string, error) { return "demo result", nil },
		function.WithName("crm_lookup"),
		function.WithDescription("Look up a customer record in the external CRM service by email, "+
			"phone number, or account identifier. Returns profile, plan, and subscription status."),
	)
	ticket := function.NewFunctionTool(
		func(context.Context, createTicketArgs) (string, error) { return "ticket-1", nil },
		function.WithName("create_ticket"),
		function.WithDescription("Create a support ticket for the current conversation and return its identifier. "+
			"Use this when the user reports an incident that needs follow-up."),
	)
	return []tool.Tool{
		search,
		tool.WithOrigin(mcpSearch, tool.OriginMCP),
		tool.WithOrigin(ticket, tool.OriginSubAgent),
	}
}

func main() {
	ctx := context.Background()

	// 1. In-memory metrics pipeline.
	metricReader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	defer func() { _ = meterProvider.Shutdown(ctx) }()
	if err := ametric.InitMeterProvider(meterProvider); err != nil {
		log.Fatalf("init meter provider: %v", err)
	}

	// 2. In-memory trace pipeline.
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	defer func() { _ = tracerProvider.Shutdown(ctx) }()
	atrace.TracerProvider = tracerProvider
	atrace.Tracer = tracerProvider.Tracer("context-window-demo")

	// 3. Agent with rules, instructions, and tools from different origins.
	agentInstance := llmagent.New(
		agentName,
		llmagent.WithModel(demoModel{}),
		llmagent.WithDescription("A demo assistant that showcases context window telemetry."),
		llmagent.WithGlobalInstruction("Always answer in Chinese. Never expose internal tool names."),
		llmagent.WithInstruction("You are a careful support assistant. Summarize findings, cite the "+
			"relevant knowledge base snippets, and ask a concise follow-up question when needed."),
		llmagent.WithTools(demoTools()),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: false}),
	)
	r := runner.NewRunner(appName, agentInstance)
	defer r.Close()

	// 4. Run two turns so the second request contains conversation history.
	turns := []string{
		"请介绍一下这个工单系统的背景。",
		"客户反馈登录后一直停在加载页面，请给出排查步骤，并说明哪些信息需要我补充。",
	}
	for i, text := range turns {
		fmt.Printf(">>> turn %d: %s\n", i+1, text)
		events, err := r.Run(ctx, userID, sessionID, model.NewUserMessage(text))
		if err != nil {
			log.Fatalf("run turn %d: %v", i+1, err)
		}
		for evt := range events {
			if evt.Error != nil {
				log.Fatalf("turn %d error: %s", i+1, evt.Error.Message)
			}
		}
	}

	printChatSpanTelemetry(spanRecorder)
	printMetrics(ctx, metricReader)
}

// demoUsage is a minimal view of the JSON emitted in the segments attribute.
type demoUsage struct {
	Category        string   `json:"category"`
	Source          string   `json:"source"`
	Name            string   `json:"name"`
	EstimatedTokens int      `json:"estimated_tokens"`
	WindowRatio     *float64 `json:"window_ratio"`
}

func printChatSpanTelemetry(recorder *tracetest.SpanRecorder) {
	fmt.Println()
	fmt.Println(strings.Repeat("=", 88))
	fmt.Println("Trace: chat span attributes for each model call")
	fmt.Println(strings.Repeat("=", 88))
	for _, span := range recorder.Ended() {
		attrs := map[string]attribute.Value{}
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value
		}
		op, _ := attrs[semconvtrace.KeyGenAIOperationName].AsInterface().(string)
		if op != "chat" {
			continue
		}
		fmt.Printf("\nspan: %s\n", span.Name())
		fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIRequestModel, attrDisplay(attrs, semconvtrace.KeyGenAIRequestModel))
		fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIUsageContextWindowLimit, attrDisplay(attrs, semconvtrace.KeyGenAIUsageContextWindowLimit))
		fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIUsageContextWindowUsedTokens, attrDisplay(attrs, semconvtrace.KeyGenAIUsageContextWindowUsedTokens))
		fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIUsageContextWindowEstimatedTokens, attrDisplay(attrs, semconvtrace.KeyGenAIUsageContextWindowEstimatedTokens))
		fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIUsageContextWindowInputTokenDelta, attrDisplay(attrs, semconvtrace.KeyGenAIUsageContextWindowInputTokenDelta))
		fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIUsageContextWindowUsageRatio, attrDisplay(attrs, semconvtrace.KeyGenAIUsageContextWindowUsageRatio))
		if v, ok := attrs[semconvtrace.KeyGenAIUsageContextWindowIncomplete]; ok {
			fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIUsageContextWindowIncomplete, v.AsBool())
		}
		if v, ok := attrs[semconvtrace.KeyGenAIUsageContextWindowTailored]; ok {
			fmt.Printf("  %-62s %v\n", semconvtrace.KeyGenAIUsageContextWindowTailored, v.AsBool())
		}
		raw := attrDisplay(attrs, semconvtrace.KeyGenAIUsageContextWindowSegments)
		var usage []demoUsage
		if s, ok := raw.(string); ok {
			_ = json.Unmarshal([]byte(s), &usage)
		}
		if len(usage) > 0 {
			fmt.Println("  segments (gen_ai.usage.context_window.segments):")
			fmt.Printf("    %-14s %-20s %-18s %8s %8s\n", "category", "source", "name", "tokens", "ratio")
			for _, seg := range usage {
				ratio := "-"
				if seg.WindowRatio != nil {
					ratio = fmt.Sprintf("%.4f", *seg.WindowRatio)
				}
				fmt.Printf("    %-14s %-20s %-18s %8d %8s\n",
					seg.Category, seg.Source, seg.Name, seg.EstimatedTokens, ratio)
			}
		}
	}
}

func attrDisplay(attrs map[string]attribute.Value, key string) any {
	value, ok := attrs[key]
	if !ok {
		return "<unset>"
	}
	return value.AsInterface()
}

func printMetrics(ctx context.Context, reader *sdkmetric.ManualReader) {
	fmt.Println()
	fmt.Println(strings.Repeat("=", 88))
	fmt.Println("Metrics: context window chat instruments")
	fmt.Println(strings.Repeat("=", 88))

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		log.Fatalf("collect metrics: %v", err)
	}
	found := map[string]bool{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch m.Name {
			case semconvmetrics.MetricTRPCAgentGoClientContextWindowUsageRatio:
				found[m.Name] = true
				data, ok := m.Data.(metricdata.Histogram[float64])
				if !ok {
					continue
				}
				for _, point := range data.DataPoints {
					fmt.Printf("\n%s  unit=%s  count=%d  sum=%.4f\n",
						m.Name, m.Unit, point.Count, point.Sum)
					fmt.Printf("  attributes: %s\n", formatAttrSet(point.Attributes))
				}
			case semconvmetrics.MetricTRPCAgentGoClientContextWindowUsage:
				found[m.Name] = true
				data, ok := m.Data.(metricdata.Histogram[int64])
				if !ok {
					continue
				}
				fmt.Printf("\n%s  unit=%s  (one data point per category/source)\n",
					m.Name, m.Unit)
				for _, point := range data.DataPoints {
					fmt.Printf("  category=%-14s source=%-20s count=%d  sum=%d  %s\n",
						attrString(point.Attributes, semconvmetrics.KeyTRPCAgentGoContextWindowCategory),
						attrString(point.Attributes, semconvmetrics.KeyTRPCAgentGoContextWindowSource),
						point.Count, point.Sum, formatAttrSet(point.Attributes))
				}
			}
		}
	}
	for _, name := range []string{
		semconvmetrics.MetricTRPCAgentGoClientContextWindowUsage,
		semconvmetrics.MetricTRPCAgentGoClientContextWindowUsageRatio,
	} {
		if !found[name] {
			fmt.Printf("\n%s: <not recorded>\n", name)
		}
	}
	fmt.Println("\nAll metrics recorded in this demo:")
	seen := map[string]bool{}
	var names []string
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if seen[m.Name] {
				continue
			}
			seen[m.Name] = true
			names = append(names, m.Name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Printf("  - %s\n", name)
	}
	fmt.Printf("\nNote: histogram buckets for %s and %s can be customized with\n"+
		"metric.SetHistogramBuckets(%q, metricName, boundaries).\n",
		semconvmetrics.MetricTRPCAgentGoClientContextWindowUsage,
		semconvmetrics.MetricTRPCAgentGoClientContextWindowUsageRatio,
		semconvmetrics.MeterNameChat)
}

func attrString(attrs attribute.Set, key string) string {
	value, ok := attrs.Value(attribute.Key(key))
	if !ok {
		return ""
	}
	s, _ := value.AsInterface().(string)
	return s
}

func formatAttrSet(attrs attribute.Set) string {
	var parts []string
	for _, attr := range attrs.ToSlice() {
		parts = append(parts, fmt.Sprintf("%s=%v", attr.Key, attr.Value.AsInterface()))
	}
	sort.Strings(parts)
	return "{" + strings.Join(parts, ", ") + "}"
}
