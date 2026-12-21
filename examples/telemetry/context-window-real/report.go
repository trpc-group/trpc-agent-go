//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	semconvmetrics "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/metrics"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
)

// RunData is the JSON exported for dashboards.
type RunData struct {
	GeneratedAt string         `json:"generated_at"`
	Config      RunConfig      `json:"config"`
	Scenarios   []string       `json:"scenarios"`
	ChatSpans   []ChatSpanData `json:"chat_spans"`
	Histograms  Histograms     `json:"histograms"`
}

// RunConfig captures the configuration of the demo run.
type RunConfig struct {
	Model                         string   `json:"model"`
	Variant                       string   `json:"variant"`
	ContextWindow                 int      `json:"context_window"`
	TailoringMaxInputTokens       int      `json:"tailoring_max_input_tokens"`
	CompactionEnabled             bool     `json:"compaction_enabled"`
	CompactionHistoricalMaxTokens int      `json:"compaction_historical_tool_result_max_tokens"`
	CompactionOversizedMaxTokens  int      `json:"compaction_oversized_tool_result_max_tokens"`
	Skills                        []string `json:"skills"`
	FillerPairs                   int      `json:"filler_pairs"`
}

// ChatSpanData is one model call with its context window snapshot.
type ChatSpanData struct {
	Name                 string                 `json:"name"`
	SpanID               string                 `json:"span_id"`
	ParentSpanID         string                 `json:"parent_span_id"`
	Scenario             string                 `json:"scenario"`
	AgentName            string                 `json:"agent_name"`
	InvocationID         string                 `json:"invocation_id"`
	StartTime            string                 `json:"start_time"`
	EndTime              string                 `json:"end_time"`
	DurationMs           float64                `json:"duration_ms"`
	Limit                int                    `json:"limit"`
	UsedTokens           *int                   `json:"used_tokens"`
	EstimatedTokens      *int                   `json:"estimated_tokens"`
	InputTokenDelta      *int                   `json:"input_token_delta"`
	UsageRatio           *float64               `json:"usage_ratio"`
	Incomplete           bool                   `json:"incomplete"`
	Tailored             bool                   `json:"tailored"`
	ProviderInputTokens  *int                   `json:"provider_input_tokens"`
	ProviderOutputTokens *int                   `json:"provider_output_tokens"`
	ProviderCachedTokens *int                   `json:"provider_cached_tokens"`
	InputMessageCount    int                    `json:"input_message_count"`
	DeclaredTools        []string               `json:"declared_tools"`
	Attributes           map[string]any         `json:"attributes"`
	Segments             []agent.ContextSegment `json:"segments"`
	GroupedSegments      []GroupedSegment       `json:"grouped_segments"`
}

// GroupedSegment merges segments with the same category and source.
type GroupedSegment struct {
	Category string   `json:"category"`
	Source   string   `json:"source"`
	Tokens   int      `json:"tokens"`
	Ratio    *float64 `json:"ratio"`
	Count    int      `json:"count"`
}

// Histograms holds the two context window metric histograms.
type Histograms struct {
	Usage      []HistogramPoint `json:"usage"`
	UsageRatio []HistogramPoint `json:"usage_ratio"`
	AllNames   []string         `json:"all_names"`
}

// HistogramPoint is one exported histogram data point.
type HistogramPoint struct {
	Attributes   map[string]any `json:"attributes"`
	Count        uint64         `json:"count"`
	Sum          float64        `json:"sum"`
	Bounds       []float64      `json:"bounds"`
	BucketCounts []uint64       `json:"bucket_counts"`
}

func collectRunData(
	ctx context.Context,
	cfg config,
	recorder *tracetest.SpanRecorder,
	reader *sdkmetric.ManualReader,
	skills []string,
	scenarios []string,
	tracker *runTracker,
) (*RunData, error) {
	data := &RunData{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Config: RunConfig{
			Model:                         cfg.modelName,
			Variant:                       "deepseek",
			ContextWindow:                 cfg.contextWindow,
			TailoringMaxInputTokens:       cfg.maxInputTokens,
			CompactionEnabled:             true,
			CompactionHistoricalMaxTokens: compactionHistMax,
			CompactionOversizedMaxTokens:  compactionOversizeMax,
			Skills:                        skills,
			FillerPairs:                   fillerPairs,
		},
		Scenarios: scenarios,
		ChatSpans: []ChatSpanData{},
	}
	for _, span := range recorder.Ended() {
		attrs := make(map[string]attribute.Value, len(span.Attributes()))
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value
		}
		if attrString(attrs, semconvtrace.KeyGenAIOperationName) != "chat" {
			continue
		}
		data.ChatSpans = append(data.ChatSpans, buildChatSpan(span, attrs, tracker))
	}
	sort.SliceStable(data.ChatSpans, func(i, j int) bool {
		return data.ChatSpans[i].StartTime < data.ChatSpans[j].StartTime
	})
	histograms, err := collectMetrics(ctx, reader)
	if err != nil {
		return nil, err
	}
	data.Histograms = histograms
	return data, nil
}

// bulkySpanAttributes carry whole prompts, responses or tool schemas. They are
// dropped from the export so dashboards stay small.
var bulkySpanAttributes = map[string]bool{
	semconvtrace.KeyGenAIInputMessages:              true,
	semconvtrace.KeyGenAIInputMessagesOTel:          true,
	semconvtrace.KeyGenAIOutputMessages:             true,
	semconvtrace.KeyGenAIOutputMessagesOTel:         true,
	"gen_ai.request.tool.definitions":               true,
	"trpc.go.agent.llm_request":                     true,
	"trpc.go.agent.llm_response":                    true,
	semconvtrace.KeyGenAIUsageContextWindowSegments: true,
}

func buildChatSpan(
	span sdktrace.ReadOnlySpan,
	attrs map[string]attribute.Value,
	tracker *runTracker,
) ChatSpanData {
	rawAttrs := make(map[string]any, len(attrs))
	for k, v := range attrs {
		if bulkySpanAttributes[k] {
			continue
		}
		rawAttrs[k] = v.AsInterface()
	}
	parentID := ""
	if span.Parent().IsValid() {
		parentID = span.Parent().SpanID().String()
	}
	cs := ChatSpanData{
		Name:                 span.Name(),
		SpanID:               span.SpanContext().SpanID().String(),
		ParentSpanID:         parentID,
		AgentName:            attrString(attrs, semconvtrace.KeyGenAIAgentName),
		InvocationID:         attrString(attrs, semconvtrace.KeyInvocationID),
		StartTime:            span.StartTime().UTC().Format(time.RFC3339Nano),
		EndTime:              span.EndTime().UTC().Format(time.RFC3339Nano),
		DurationMs:           float64(span.EndTime().Sub(span.StartTime())) / float64(time.Millisecond),
		Limit:                attrIntValue(attrs, semconvtrace.KeyGenAIUsageContextWindowLimit),
		UsedTokens:           attrInt(attrs, semconvtrace.KeyGenAIUsageContextWindowUsedTokens),
		EstimatedTokens:      attrInt(attrs, semconvtrace.KeyGenAIUsageContextWindowEstimatedTokens),
		InputTokenDelta:      attrInt(attrs, semconvtrace.KeyGenAIUsageContextWindowInputTokenDelta),
		UsageRatio:           attrFloat(attrs, semconvtrace.KeyGenAIUsageContextWindowUsageRatio),
		Incomplete:           attrBool(attrs, semconvtrace.KeyGenAIUsageContextWindowIncomplete),
		Tailored:             attrBool(attrs, semconvtrace.KeyGenAIUsageContextWindowTailored),
		ProviderInputTokens:  attrInt(attrs, semconvtrace.KeyGenAIUsageInputTokens),
		ProviderOutputTokens: attrInt(attrs, semconvtrace.KeyGenAIUsageOutputTokens),
		ProviderCachedTokens: attrInt(attrs, semconvtrace.KeyGenAIUsageInputTokensCached),
		Attributes:           rawAttrs,
		Segments:             []agent.ContextSegment{},
	}
	if cs.AgentName == "" && tracker != nil {
		cs.AgentName = tracker.agent(cs.InvocationID)
	}
	if tracker != nil {
		cs.Scenario = tracker.scenario(cs.InvocationID)
	}
	cs.InputMessageCount = jsonArrayLen(attrString(attrs, semconvtrace.KeyGenAIInputMessages))
	cs.DeclaredTools = declaredToolNames(attrString(attrs, "gen_ai.request.tool.definitions"))
	if raw := attrString(attrs, semconvtrace.KeyGenAIUsageContextWindowSegments); raw != "" {
		_ = json.Unmarshal([]byte(raw), &cs.Segments)
	}
	if cs.Segments == nil {
		cs.Segments = []agent.ContextSegment{}
	}
	cs.GroupedSegments = groupSegments(cs.Segments)
	return cs
}

func jsonArrayLen(raw string) int {
	if raw == "" {
		return 0
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return 0
	}
	return len(items)
}

func declaredToolNames(raw string) []string {
	if raw == "" {
		return []string{}
	}
	var tools []struct {
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal([]byte(raw), &tools); err != nil {
		return []string{}
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		name := t.Name
		if name == "" && t.Function != nil {
			name = t.Function.Name
		}
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func groupSegments(segments []agent.ContextSegment) []GroupedSegment {
	type segKey struct{ category, source string }
	order := make([]segKey, 0)
	agg := make(map[segKey]*GroupedSegment, len(segments))
	for _, s := range segments {
		k := segKey{category: s.Category, source: s.Source}
		g, ok := agg[k]
		if !ok {
			g = &GroupedSegment{Category: s.Category, Source: s.Source}
			agg[k] = g
			order = append(order, k)
		}
		g.Tokens += s.EstimatedTokens
		g.Count++
		if s.WindowRatio != nil {
			if g.Ratio == nil {
				v := 0.0
				g.Ratio = &v
			}
			*g.Ratio += *s.WindowRatio
		}
	}
	out := make([]GroupedSegment, 0, len(order))
	for _, k := range order {
		out = append(out, *agg[k])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Source < out[j].Source
	})
	return out
}

func collectMetrics(ctx context.Context, reader *sdkmetric.ManualReader) (Histograms, error) {
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		return Histograms{}, fmt.Errorf("collect metrics: %w", err)
	}
	out := Histograms{Usage: []HistogramPoint{}, UsageRatio: []HistogramPoint{}, AllNames: []string{}}
	seen := map[string]bool{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if !seen[m.Name] {
				seen[m.Name] = true
				out.AllNames = append(out.AllNames, m.Name)
			}
			switch m.Name {
			case semconvmetrics.MetricTRPCAgentGoClientContextWindowUsage:
				data, ok := m.Data.(metricdata.Histogram[int64])
				if !ok {
					continue
				}
				for _, p := range data.DataPoints {
					out.Usage = append(out.Usage, HistogramPoint{
						Attributes:   attrSetToMap(p.Attributes),
						Count:        p.Count,
						Sum:          float64(p.Sum),
						Bounds:       append([]float64(nil), p.Bounds...),
						BucketCounts: append([]uint64(nil), p.BucketCounts...),
					})
				}
			case semconvmetrics.MetricTRPCAgentGoClientContextWindowUsageRatio:
				data, ok := m.Data.(metricdata.Histogram[float64])
				if !ok {
					continue
				}
				for _, p := range data.DataPoints {
					out.UsageRatio = append(out.UsageRatio, HistogramPoint{
						Attributes:   attrSetToMap(p.Attributes),
						Count:        p.Count,
						Sum:          p.Sum,
						Bounds:       append([]float64(nil), p.Bounds...),
						BucketCounts: append([]uint64(nil), p.BucketCounts...),
					})
				}
			}
		}
	}
	sort.Strings(out.AllNames)
	return out, nil
}

func attrSetToMap(attrs attribute.Set) map[string]any {
	out := map[string]any{}
	for _, a := range attrs.ToSlice() {
		out[string(a.Key)] = a.Value.AsInterface()
	}
	return out
}

func attrString(attrs map[string]attribute.Value, key string) string {
	v, ok := attrs[key]
	if !ok {
		return ""
	}
	s, _ := v.AsInterface().(string)
	return s
}

func attrIntValue(attrs map[string]attribute.Value, key string) int {
	if v := attrInt(attrs, key); v != nil {
		return *v
	}
	return 0
}

func attrInt(attrs map[string]attribute.Value, key string) *int {
	v, ok := attrs[key]
	if !ok {
		return nil
	}
	switch v.Type() {
	case attribute.INT64:
		n := int(v.AsInt64())
		return &n
	case attribute.FLOAT64:
		n := int(v.AsFloat64())
		return &n
	}
	return nil
}

func attrFloat(attrs map[string]attribute.Value, key string) *float64 {
	v, ok := attrs[key]
	if !ok {
		return nil
	}
	switch v.Type() {
	case attribute.FLOAT64:
		f := v.AsFloat64()
		return &f
	case attribute.INT64:
		f := float64(v.AsInt64())
		return &f
	}
	return nil
}

func attrBool(attrs map[string]attribute.Value, key string) bool {
	v, ok := attrs[key]
	if !ok {
		return false
	}
	return v.AsBool()
}

func printSummary(data *RunData) {
	fmt.Println()
	fmt.Println(strings.Repeat("=", 100))
	fmt.Println("Chat spans: gen_ai.usage.context_window.* snapshot per model call")
	fmt.Println(strings.Repeat("=", 100))
	for i, s := range data.ChatSpans {
		used := "-"
		if s.UsedTokens != nil {
			used = fmt.Sprintf("%d", *s.UsedTokens)
		}
		ratio := "-"
		if s.UsageRatio != nil {
			ratio = fmt.Sprintf("%.4f", *s.UsageRatio)
		}
		est := "-"
		if s.EstimatedTokens != nil {
			est = fmt.Sprintf("%d", *s.EstimatedTokens)
		}
		delta := "-"
		if s.InputTokenDelta != nil {
			delta = fmt.Sprintf("%+d", *s.InputTokenDelta)
		}
		fmt.Printf("[%02d] %-18s limit=%d used=%-6s ratio=%-7s est=%-6s delta=%-7s tailored=%-5t incomplete=%-5t msgs=%-3d tools=%-3d segments=%d\n",
			i+1, s.AgentName, s.Limit, used, ratio, est, delta, s.Tailored, s.Incomplete,
			s.InputMessageCount, len(s.DeclaredTools), len(s.Segments))
	}
	categoryTotals := map[string]int{}
	for _, s := range data.ChatSpans {
		for _, seg := range s.Segments {
			categoryTotals[seg.Category] += seg.EstimatedTokens
		}
	}
	categories := make([]string, 0, len(categoryTotals))
	for c := range categoryTotals {
		categories = append(categories, c)
	}
	sort.Slice(categories, func(i, j int) bool {
		if categoryTotals[categories[i]] != categoryTotals[categories[j]] {
			return categoryTotals[categories[i]] > categoryTotals[categories[j]]
		}
		return categories[i] < categories[j]
	})
	fmt.Println("\nEstimated tokens per category (summed across spans):")
	for _, c := range categories {
		fmt.Printf("  %-16s %d\n", c, categoryTotals[c])
	}
	fmt.Printf("\nMetrics: usage points=%d usage_ratio points=%d (names=%d)\n",
		len(data.Histograms.Usage), len(data.Histograms.UsageRatio), len(data.Histograms.AllNames))
}
