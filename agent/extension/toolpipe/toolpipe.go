//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package toolpipe provides an agent-scoped extension that augments
// selected tools with a shell-like result filtering capability.
//
// Models can write familiar shell pipeline syntax (e.g. "grep ERROR | head 20")
// in an injected result_filter parameter. The extension intercepts the tool
// call, strips the filter, executes the original tool, and returns only the
// filtered projection to the model — reducing context pollution without
// opening a real CLI environment.
//
// This is a callback-only MVP that does NOT modify the framework's core chain.
// It uses BeforeModel + BeforeTool + AfterTool to achieve tool schema
// augmentation, argument stripping, and result filtering.
//
// Usage:
//
//	agent := llmagent.New("researcher",
//	    llmagent.WithTools([]tool.Tool{webFetchTool, queryLogsTool}),
//	    llmagent.WithExtensions(
//	        toolpipe.New(
//	            toolpipe.WithToolNames("web_fetch", "query_logs"),
//	            toolpipe.WithAllowedOps(toolpipe.OpGrep, toolpipe.OpHead, toolpipe.OpTail, toolpipe.OpJQ),
//	        ),
//	    ),
//	)
package toolpipe

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/extension"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Context keys for passing state between callbacks.
type (
	filterContextKey struct{} // BeforeTool → AfterTool: filterState
	toolModesCtxKey  struct{} // BeforeModel → BeforeTool and AfterTool
)

// Only selected tools have a mode. Both modes limit oversized results.
type toolMode uint8

const (
	limitOnly toolMode = iota + 1
	filterEnabled
)

// ToolPipe is an agent-scoped extension that wraps selected tools
// with a result filter capability. It implements extension.Extension.
//
// It registers three callbacks:
//   - BeforeModel: adds result_filter to eligible non-strict tools
//   - BeforeTool: extracts result_filter only from augmented tools
//   - AfterTool: filters results or limits unfiltered output, including strict tools
type ToolPipe struct {
	cfg    *config
	engine *Engine
}

// New creates a new ToolPipe extension with the given options.
// At least one of WithToolNames or WithToolScope must be
// provided; otherwise the extension wraps nothing.
func New(opts ...Option) *ToolPipe {
	cfg := defaultConfig()
	for _, o := range opts {
		o(cfg)
	}
	return &ToolPipe{
		cfg:    cfg,
		engine: NewEngine(cfg),
	}
}

// Name implements extension.Extension.
func (p *ToolPipe) Name() string {
	return "toolpipe"
}

// Register implements extension.Extension.
func (p *ToolPipe) Register(r *extension.Registry) {
	r.BeforeModel(p.beforeModel)
	r.BeforeTool(p.beforeTool)
	r.AfterTool(p.afterTool)
}

// beforeModel records per-request tool modes and advertises only tools
// whose input schema was augmented.
func (p *ToolPipe) beforeModel(
	ctx context.Context,
	args *model.BeforeModelArgs,
) (*model.BeforeModelResult, error) {
	if args == nil || args.Request == nil {
		return nil, nil
	}

	modes, augmented := p.prepareTools(args.Request)
	if len(modes) == 0 {
		return nil, nil
	}
	if len(augmented) > 0 && !p.promptInjected(args.Request) {
		prompt := p.resolvePrompt(augmented)
		if prompt != "" {
			p.injectSystemPrompt(args.Request, prompt)
		}
	}

	ctx = context.WithValue(ctx, toolModesCtxKey{}, modes)
	return &model.BeforeModelResult{Context: ctx}, nil
}

// toolpipeMarker is a private marker embedded in the injected prompt
// to detect duplicate injection. It is a zero-width space followed by
// an HTML-style comment; functionally it consumes minimal tokens.
const toolpipeMarker = "\u200B<!-- toolpipe -->"

// promptInjected checks whether toolpipe's prompt has already been
// injected, preventing duplicate injection in multi-turn conversations.
func (p *ToolPipe) promptInjected(req *model.Request) bool {
	for _, msg := range req.Messages {
		if msg.Role == model.RoleSystem && strings.Contains(msg.Content, toolpipeMarker) {
			return true
		}
	}
	return false
}

// prepareTools returns each selected tool's mode and the names that accept filters.
func (p *ToolPipe) prepareTools(req *model.Request) (map[string]toolMode, []string) {
	if len(req.Tools) == 0 {
		return nil, nil
	}
	modes := make(map[string]toolMode)
	var augmented []string
	for name, t := range req.Tools {
		if !p.shouldWrap(t) {
			continue
		}
		callable, ok := t.(tool.CallableTool)
		if !ok {
			continue
		}
		// Skip framework/orchestration tools (AgentTool, etc.) — their output
		// is framework-semantic, not user-data suitable for grep/jq.
		if isFrameworkTool(t) {
			continue
		}
		decl := t.Declaration()
		if !canAugmentSchema(decl) || toolHasField(decl, p.cfg.filterField) {
			continue
		}
		if decl.Strict != nil && *decl.Strict {
			// An optional filter would change the strict input contract.
			modes[name] = limitOnly
			if decl.OutputSchema != nil {
				// Windowing may replace the original result with a ToolResult.
				view := *decl
				view.OutputSchema = nil
				req.Tools[name] = newDeclaredCallableTool(callable, &view)
			}
			continue
		}
		req.Tools[name] = newDeclaredCallableTool(
			callable,
			augmentDeclaration(decl, p.cfg.filterField, p.cfg.allowedOps),
		)
		modes[name] = filterEnabled
		augmented = append(augmented, name)
	}
	return modes, augmented
}

// toolHasField checks whether a tool's input schema already defines
// a property with the given name.
func toolHasField(decl *tool.Declaration, field string) bool {
	if decl.InputSchema == nil {
		return false
	}
	_, exists := decl.InputSchema.Properties[field]
	return exists
}

// injectSystemPrompt appends a guidance fragment to the system message.
func (p *ToolPipe) injectSystemPrompt(req *model.Request, prompt string) {
	// Embed the marker so we can detect re-injection in multi-turn.
	tagged := prompt + toolpipeMarker

	// Find existing system message and append; or prepend a new one.
	for i, msg := range req.Messages {
		if msg.Role == model.RoleSystem {
			req.Messages[i].Content += "\n\n" + tagged
			return
		}
	}
	// No system message found — prepend one.
	req.Messages = append(
		[]model.Message{model.NewSystemMessage(tagged)},
		req.Messages...,
	)
}

// resolvePrompt determines the prompt to inject based on user config.
// Returns empty string when injection should be skipped.
func (p *ToolPipe) resolvePrompt(toolNames []string) string {
	if p.cfg.customPrompt != nil {
		return *p.cfg.customPrompt // may be "" to disable
	}
	return p.defaultSystemPrompt(toolNames)
}

// Prompt returns the default prompt that toolpipe would inject for
// the configured tools and ops. Useful for users who want to
// reference or embed this text in their own WithInstruction.
//
// Note: When using WithToolScope, the actual prompt injected at
// runtime may include additional tool names discovered dynamically.
// This method only shows tools from WithToolNames.
func (p *ToolPipe) Prompt() string {
	// No ops = no augmentation at runtime, so no prompt either.
	if len(p.cfg.allowedOps) == 0 {
		return ""
	}
	// No tools configured = nothing will be wrapped at runtime.
	if len(p.cfg.allowedNames) == 0 && p.cfg.predicate == nil {
		return ""
	}
	names := make([]string, 0, len(p.cfg.allowedNames))
	for n := range p.cfg.allowedNames {
		names = append(names, n)
	}
	if len(names) == 0 && p.cfg.predicate != nil {
		names = append(names, "<tools matching scope>")
	}
	sort.Strings(names)
	return p.defaultSystemPrompt(names)
}

// defaultSystemPrompt generates the built-in guidance based on augmented tools and allowed ops.
// Design principle: describe capability and output format only. Do NOT prescribe
// usage strategy — that belongs in the user's instruction, not the framework.
func (p *ToolPipe) defaultSystemPrompt(toolNames []string) string {
	ops := make([]string, 0, len(p.cfg.allowedOps))
	for op := range p.cfg.allowedOps {
		ops = append(ops, string(op))
	}
	sort.Strings(ops)
	sort.Strings(toolNames)

	field := p.cfg.filterField
	r := strings.NewReplacer(
		"{field}", field,
		"{tools}", strings.Join(toolNames, ", "),
		"{ops}", strings.Join(ops, ", "),
	)

	// Build the structured data hint only if jq is enabled.
	structuredHint := "Structured results are serialized as pretty JSON for line-based filtering."
	if p.cfg.allowedOps[OpJQ] {
		// Only mention ops that are actually enabled alongside jq.
		var companions []string
		if p.cfg.allowedOps[OpGrep] {
			companions = append(companions, "grep")
		}
		if p.cfg.allowedOps[OpHead] || p.cfg.allowedOps[OpTail] {
			companions = append(companions, "head/tail")
		}
		if len(companions) > 0 {
			structuredHint = fmt.Sprintf("Structured results are filtered as pretty JSON; use jq -r to extract fields before %s. Text results can be filtered directly.", strings.Join(companions, "/"))
		} else {
			structuredHint = "Structured results are filtered as pretty JSON; use jq -r to extract fields. Text results can be filtered directly."
		}
	}

	return r.Replace(`[toolpipe] Tools with {field}: {tools}
Accepts shell-like pipeline syntax. Ops: {ops}. Combine with pipes.
` + structuredHint + `
Large output is automatically windowed (head+tail with middle omitted, total_bytes shown).
Response format when {field} is used: {"filter":"<the expr you wrote>", "content":"<filtered output>", "truncated":bool, "total_bytes":N}
Response format without {field} (large output): {"content":"<head>...omitted...<tail>", "truncated":true, "total_bytes":N}
Without {field} (small output): original tool response unchanged.
If input_truncated is true, the filter ran on partial data — refine the filter or use narrower tool parameters.
{field} applies a targeted projection to large or structured results.`)
}

// beforeTool extracts the result_filter from arguments, parses it,
// stores the compiled pipeline in context, and returns cleaned args.
func (p *ToolPipe) beforeTool(
	ctx context.Context,
	args *tool.BeforeToolArgs,
) (*tool.BeforeToolResult, error) {
	if args == nil {
		return nil, nil
	}
	modes, _ := ctx.Value(toolModesCtxKey{}).(map[string]toolMode)
	if modes[args.ToolName] != filterEnabled {
		return nil, nil
	}

	cleanArgs, filterExpr, present, err := extractFilterEx(args.Arguments, p.cfg.filterField)
	if err != nil {
		// Extraction error — still strip the field to be safe.
		return &tool.BeforeToolResult{
			ModifiedArguments: cleanArgs,
		}, nil
	}
	if !present {
		// Field not in args at all — nothing to do.
		return nil, nil
	}
	if filterExpr == "" {
		// Field present but empty — strip it so strict-schema tools don't reject.
		return &tool.BeforeToolResult{
			ModifiedArguments: cleanArgs,
		}, nil
	}

	// Parse and validate the filter expression.
	pipeline, err := p.engine.parse(filterExpr)
	if err != nil {
		// Parse failed — still strip the filter field so it doesn't reach
		// the original tool, but store error state for AfterTool to report.
		newCtx := context.WithValue(ctx, filterContextKey{}, &filterState{
			filterExpr: filterExpr,
			parseError: err.Error(),
		})
		return &tool.BeforeToolResult{
			Context:           newCtx,
			ModifiedArguments: cleanArgs,
		}, nil
	}

	// Store pipeline in context for AfterTool to pick up.
	newCtx := context.WithValue(ctx, filterContextKey{}, &filterState{
		pipeline:   pipeline,
		filterExpr: filterExpr,
	})

	return &tool.BeforeToolResult{
		Context:           newCtx,
		ModifiedArguments: cleanArgs,
	}, nil
}

// afterTool filters the result or limits unfiltered output for selected tools.
func (p *ToolPipe) afterTool(
	ctx context.Context,
	args *tool.AfterToolArgs,
) (*tool.AfterToolResult, error) {
	if args == nil {
		return nil, nil
	}

	// If the tool itself failed, skip entirely.
	if args.Error != nil {
		return nil, nil
	}

	modes, _ := ctx.Value(toolModesCtxKey{}).(map[string]toolMode)
	mode, selected := modes[args.ToolName]
	state, _ := ctx.Value(filterContextKey{}).(*filterState)

	// Case 1: Strict tools and calls without a filter use the same output window.
	if mode == limitOnly || state == nil {
		if !selected {
			return nil, nil
		}
		return p.truncateUnfilteredResult(args.Result)
	}

	// Case 2: Filter parse error — return error annotation with preview.
	if state.parseError != "" {
		raw := resultToString(args.Result)
		return &tool.AfterToolResult{
			CustomResult: &ToolResult{
				Filter:          state.filterExpr,
				Error:           "parse error: " + state.parseError,
				Content:         truncateForPreview(raw, 2048),
				OriginalPreview: truncateForPreview(raw, 1024),
			},
		}, nil
	}

	// Case 3: Normal filter — apply pipeline.
	filtered, err := p.engine.applyPipeline(ctx, args.Result, state.pipeline)
	if err != nil {
		raw := resultToString(args.Result)
		errResult := &ToolResult{
			Filter:          state.filterExpr,
			Error:           err.Error(),
			Content:         truncateForPreview(raw, 2048),
			OriginalPreview: truncateForPreview(raw, 1024),
		}
		// If input would have been truncated, include that context —
		// it may be the root cause of the error (e.g., jq invalid JSON).
		if p.cfg.maxInput > 0 && int64(len(raw)) > p.cfg.maxInput {
			errResult.InputTruncated = true
			errResult.InputTotalBytes = len(raw)
		}
		return &tool.AfterToolResult{
			CustomResult: errResult,
		}, nil
	}

	// If filter produced empty content but original had data.
	if filtered.Content == "" {
		original := resultToString(args.Result)
		if len(original) > 0 {
			filtered.OriginalPreview = truncateForPreview(original, 1024)
			filtered.EmptyReason = "filter produced no output from non-empty result"
		}
	}

	return &tool.AfterToolResult{
		CustomResult: filtered,
	}, nil
}

// truncateUnfilteredResult enforces output size protection using head+tail
// strategy. The model sees the beginning and end of the output
// with a middle-truncation marker, giving it structural overview without
// flooding context. This discourages "multi-round reconstruction" behavior.
func (p *ToolPipe) truncateUnfilteredResult(result any) (*tool.AfterToolResult, error) {
	maxBytes := int(p.cfg.maxOutput)

	// Fast path: for string/[]byte results, check length without extra allocation.
	switch v := result.(type) {
	case string:
		if len(v) <= maxBytes {
			return nil, nil
		}
	case []byte:
		if len(v) <= maxBytes {
			return nil, nil
		}
	}

	content := resultToString(result)

	// If output fits within limit, don't wrap — return unchanged.
	if len(content) <= maxBytes {
		return nil, nil
	}

	// Head+tail strategy using shared helper (marker budget accounted for).
	windowed := windowOutput(content, maxBytes)

	return &tool.AfterToolResult{
		CustomResult: &ToolResult{
			Content:    windowed,
			Truncated:  true,
			TotalBytes: len(content),
		},
	}, nil
}

// shouldWrap checks whether a tool matches the configured allowlist or predicate.
func (p *ToolPipe) shouldWrap(t tool.Tool) bool {
	if t == nil || t.Declaration() == nil {
		return false
	}
	// No ops configured — nothing useful can be filtered.
	if len(p.cfg.allowedOps) == 0 {
		return false
	}
	name := t.Declaration().Name
	if p.cfg.allowedNames[name] {
		return true
	}
	if p.cfg.predicate != nil && p.cfg.predicate(t) {
		return true
	}
	return false
}

// filterState holds the parsed pipeline between BeforeTool and AfterTool.
type filterState struct {
	pipeline   *Pipeline
	filterExpr string
	parseError string // non-empty if filter parsing failed
}

// Compile-time interface check.
var _ extension.Extension = (*ToolPipe)(nil)
