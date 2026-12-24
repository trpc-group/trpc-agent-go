//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package responses adapts OpenAI Responses to model.Model using client-managed
// history and local function tools. Complete native output items are retained
// as an indivisible Message.ProviderData record; text and tool calls are projections.
// Tool messages with image content parts use native function output arrays;
// text-only tool messages retain their string output format.
// In streaming mode, the adapter collects native items from response.output_item.done
// in arrival order and commits them only on a valid response.completed event.
// It ignores the terminal output array, including any encrypted reasoning
// found only there. A stream with only previews can complete with no output.
// Additional include names are accepted through the existing extra-field maps
// and are unioned with required encrypted reasoning.
// WithHostedToolSearch and WithClientToolSearch opt in to tool search for the
// tools that the agent defers. A client search handler returns ToolSearchEntry
// values to select candidates, substitute executable tools, or load tools from
// an external catalog, even without deferred candidates. The responses/toolsearch package
// supplies a local keyword handler for the request's deferred candidates.
// Each Run borrows returned tool objects. The application owns their
// resources and any bindings it needs to recover across Runs.
// WithHostedTools(WebSearch{}) offers provider-executed web search. Web search
// calls and citations remain in the completed message's native output.
// The adapter stores unrecognized top-level output items in ProviderData
// and replays them without invoking local tools or granting approval.
// It preserves existing acknowledgments without verifying who made them.
// Replay assumes the application trusts the provider and the receiving endpoint.
// Other protocols apply their own conversion rules.
// Other hosted tools, background execution, and server-managed continuation
// require additional runtime capabilities and are outside this adapter's contract.
package responses
