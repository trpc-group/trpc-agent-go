//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package toolcall provides utilities for sanitizing tool call messages.
package toolcall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/internal/util/message"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	invalidToolCallTag   = "[invalid_tool_call]"
	invalidToolResultTag = "[invalid_tool_result]"
	orphanToolCallTag    = "[orphan_tool_call]"
	orphanToolResultTag  = "[orphan_tool_result]"

	// maxJSONNumberTokenLen caps json.Number / schema bound tokens before
	// big.Rat.SetString so hostile exponent strings cannot exhaust memory
	// (CVE-2022-23772). Ordinary tool JSON numbers stay far below this.
	maxJSONNumberTokenLen = 1024
)

var (
	errArgumentsNotValidJSON = errors.New("arguments are not valid JSON")
	errFunctionNameEmpty     = errors.New("function name is empty")
)

// SanitizeMessagesWithTools downgrades invalid tool calls and tool results into user messages.
//
// Some model providers require tool call function names to be non-empty and arguments to be
// valid JSON, often a JSON object. When a model produces an invalid tool call (for example, an
// empty function name, malformed JSON, or a value that does not match the tool input schema),
// the tool call can poison the conversation history and cause future model requests to fail
// (e.g., HTTP 400 Bad Request). This function removes such tool calls from assistant messages
// and emits equivalent user messages that preserve the original payload for context.
//
// This function also downgrades orphan tool calls that are not associated with a kept
// tool result message, and orphan tool result messages that are not associated with a
// kept tool call message, to avoid invalid tool message sequences in strict chat APIs.
// Native assistant records and their following tool results are retained unchanged;
// their consumer validates native bindings and call/result completeness.
// The context is used to attach request-scoped metadata to downgrade warnings.
func SanitizeMessagesWithTools(ctx context.Context, messages []model.Message, tools map[string]tool.Tool) []model.Message {
	return SanitizeMessagesWithToolsResult(ctx, messages, tools).Messages
}

// SanitizeResult contains sanitized messages and their input provenance.
// When non-nil, SourceIndexes has one entry per message and identifies the
// corresponding index in the input message slice. A nil slice represents an
// identity mapping: output message i came from input message i.
type SanitizeResult struct {
	Messages      []model.Message
	SourceIndexes []int
}

// SanitizeMessagesWithToolsResult sanitizes messages and preserves the input
// index from which every output message was derived.
func SanitizeMessagesWithToolsResult(
	ctx context.Context,
	messages []model.Message,
	tools map[string]tool.Tool,
) SanitizeResult {
	if len(messages) == 0 {
		return SanitizeResult{Messages: messages}
	}
	if !containsToolMessages(messages) {
		out := make([]model.Message, len(messages))
		for i, msg := range messages {
			out[i] = providerdata.CloneMessage(msg)
		}
		return SanitizeResult{Messages: out}
	}
	builder := sanitizeResultBuilder{
		messages: make([]model.Message, 0, len(messages)),
	}
	for i := 0; i < len(messages); {
		msg := messages[i]
		if msg.Role == model.RoleAssistant && msg.ProviderData != nil {
			// Native projections cannot be normalized or split, including when
			// results are missing. Keep the round for native history validation.
			builder.append(indexedMessage{message: providerdata.CloneMessage(msg), sourceIndex: i})
			i++
			for i < len(messages) && messages[i].Role == model.RoleTool {
				builder.append(indexedMessage{message: messages[i], sourceIndex: i})
				i++
			}
			continue
		}
		if msg.Role == model.RoleAssistant && len(msg.ToolCalls) > 0 {
			next := i + 1
			for next < len(messages) && messages[next].Role == model.RoleTool {
				next++
			}
			builder.appendAll(sanitizeToolRound(
				ctx,
				indexedMessage{message: msg, sourceIndex: i},
				messages[i+1:next],
				i+1,
				tools,
			))
			i = next
			continue
		}
		if msg.Role == model.RoleTool {
			builder.append(indexedMessage{
				message:     downgradeOrphanToolResult(ctx, msg),
				sourceIndex: i,
			})
			i++
			continue
		}
		builder.append(indexedMessage{message: msg, sourceIndex: i})
		i++
	}
	return SanitizeResult{
		Messages:      builder.messages,
		SourceIndexes: builder.sourceIndexes,
	}
}

func containsToolMessages(messages []model.Message) bool {
	for i := range messages {
		if messages[i].Role == model.RoleTool ||
			(messages[i].Role == model.RoleAssistant &&
				len(messages[i].ToolCalls) > 0) {
			return true
		}
	}
	return false
}

type indexedMessage struct {
	message     model.Message
	sourceIndex int
}

type sanitizeResultBuilder struct {
	messages      []model.Message
	sourceIndexes []int
}

func (b *sanitizeResultBuilder) append(message indexedMessage) {
	outputIndex := len(b.messages)
	b.messages = append(b.messages, message.message)
	if b.sourceIndexes != nil {
		b.sourceIndexes = append(b.sourceIndexes, message.sourceIndex)
		return
	}
	if message.sourceIndex == outputIndex {
		return
	}
	b.sourceIndexes = make([]int, outputIndex, cap(b.messages))
	for i := range b.sourceIndexes {
		b.sourceIndexes[i] = i
	}
	b.sourceIndexes = append(b.sourceIndexes, message.sourceIndex)
}

func (b *sanitizeResultBuilder) appendAll(messages []indexedMessage) {
	for _, message := range messages {
		b.append(message)
	}
}

type toolCallValidation struct {
	validToolCalls   []model.ToolCall
	invalidToolCalls []invalidToolCall
	validIDs         map[string]struct{}
	invalidIDs       map[string]struct{}
}

type invalidToolCall struct {
	call   model.ToolCall
	reason string
}

type toolResultSplit struct {
	kept        []indexedMessage
	invalidByID map[string][]indexedMessage
	orphan      []indexedMessage
}

type toolCallSplit struct {
	kept   []model.ToolCall
	orphan []model.ToolCall
}

// sanitizeToolRound sanitizes a single assistant tool-call round with its following tool results.
func sanitizeToolRound(
	ctx context.Context,
	assistant indexedMessage,
	toolResults []model.Message,
	firstToolResultSourceIndex int,
	tools map[string]tool.Tool,
) []indexedMessage {
	validation := validateToolCalls(assistant.message.ToolCalls, tools)
	split := splitToolResults(
		toolResults,
		firstToolResultSourceIndex,
		validation.validIDs,
		validation.invalidIDs,
	)
	toolCallSplit := splitToolCalls(validation.validToolCalls, split.kept)
	filteredAssistant := assistant.message
	filteredAssistant.ToolCalls = toolCallSplit.kept
	if len(filteredAssistant.ToolCalls) == 0 {
		filteredAssistant.ToolCalls = nil
	}
	out := make(
		[]indexedMessage,
		0,
		1+len(toolResults)+len(validation.invalidToolCalls)+len(toolCallSplit.orphan)+len(split.orphan),
	)
	if !message.IsEmptyAssistantMessage(filteredAssistant) {
		out = append(out, indexedMessage{
			message:     filteredAssistant,
			sourceIndex: assistant.sourceIndex,
		})
		out = append(out, split.kept...)
	}
	for _, orphanCall := range toolCallSplit.orphan {
		out = append(out, indexedMessage{
			message:     downgradeOrphanToolCall(ctx, orphanCall),
			sourceIndex: assistant.sourceIndex,
		})
	}
	for _, invalid := range validation.invalidToolCalls {
		out = append(out, indexedMessage{
			message: downgradeInvalidToolCall(
				ctx,
				invalid.call,
				invalid.reason,
			),
			sourceIndex: assistant.sourceIndex,
		})
		for _, tr := range split.invalidByID[invalid.call.ID] {
			out = append(out, indexedMessage{
				message:     downgradeInvalidToolResult(ctx, tr.message),
				sourceIndex: tr.sourceIndex,
			})
		}
	}
	for _, orphan := range split.orphan {
		out = append(out, indexedMessage{
			message:     downgradeOrphanToolResult(ctx, orphan.message),
			sourceIndex: orphan.sourceIndex,
		})
	}
	return out
}

func splitToolCalls(toolCalls []model.ToolCall, toolResults []indexedMessage) toolCallSplit {
	out := toolCallSplit{
		kept: make([]model.ToolCall, 0, len(toolCalls)),
	}
	respondedIDs := make(map[string]struct{}, len(toolResults))
	for _, tr := range toolResults {
		if tr.message.ToolID == "" {
			continue
		}
		respondedIDs[tr.message.ToolID] = struct{}{}
	}
	for _, tc := range toolCalls {
		if tc.ID != "" {
			if _, ok := respondedIDs[tc.ID]; ok {
				out.kept = append(out.kept, tc)
				continue
			}
		}
		out.orphan = append(out.orphan, tc)
	}
	return out
}

// validateToolCalls validates tool call arguments and groups tool calls by validity.
func validateToolCalls(toolCalls []model.ToolCall, tools map[string]tool.Tool) toolCallValidation {
	out := toolCallValidation{
		validToolCalls: make([]model.ToolCall, 0, len(toolCalls)),
		validIDs:       make(map[string]struct{}),
		invalidIDs:     make(map[string]struct{}),
	}
	for _, tc := range toolCalls {
		validated, ok, reason := validateToolCall(tc, tools)
		if ok {
			out.validToolCalls = append(out.validToolCalls, validated)
			out.validIDs[validated.ID] = struct{}{}
			continue
		}
		out.invalidToolCalls = append(out.invalidToolCalls, invalidToolCall{call: tc, reason: reason})
		out.invalidIDs[tc.ID] = struct{}{}
	}
	return out
}

// validateToolCall validates and normalizes a single tool call.
func validateToolCall(tc model.ToolCall, tools map[string]tool.Tool) (model.ToolCall, bool, string) {
	if strings.TrimSpace(tc.Function.Name) == "" {
		return tc, false, errFunctionNameEmpty.Error()
	}
	normalizedArgs, decoded, err := normalizeAndDecodeArguments(tc.Function.Arguments)
	if err != nil {
		return tc, false, err.Error()
	}
	if ok, reason := validateToolCallArguments(tc.Function.Name, decoded, tools); !ok {
		return tc, false, reason
	}
	tc.Function.Arguments = normalizedArgs
	return tc, true, ""
}

// normalizeAndDecodeArguments trims, normalizes, and decodes tool call arguments as a JSON value.
func normalizeAndDecodeArguments(args []byte) ([]byte, any, error) {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if !json.Valid(trimmed) {
		return nil, nil, errArgumentsNotValidJSON
	}
	var decoded any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return nil, nil, errArgumentsNotValidJSON
	}
	return trimmed, decoded, nil
}

// validateToolCallArguments validates decoded tool arguments against the tool input schema when available.
func validateToolCallArguments(toolName string, args any, tools map[string]tool.Tool) (bool, string) {
	if tools == nil {
		return true, ""
	}
	tl := tools[toolName]
	if tl == nil {
		return true, ""
	}
	decl := tl.Declaration()
	if decl == nil || decl.InputSchema == nil {
		return true, ""
	}
	return validateArgumentsAgainstSchema(args, decl.InputSchema)
}

// validateArgumentsAgainstSchema validates a decoded JSON value against a JSON schema and returns a reason on mismatch.
func validateArgumentsAgainstSchema(args any, schema *tool.Schema) (bool, string) {
	if schema == nil {
		return true, ""
	}
	if args == nil {
		defs := schema.Defs
		resolved := schema
		for resolved != nil && resolved.Ref != "" {
			next := resolveSchemaRef(resolved.Ref, defs)
			if next == nil {
				resolved = nil
				break
			}
			resolved = next
		}
		if resolved == nil {
			return true, ""
		}
		schemaType := resolved.Type
		if schemaType == "" {
			if len(resolved.Properties) > 0 {
				schemaType = "object"
			} else if resolved.Items != nil {
				schemaType = "array"
			}
		}
		switch schemaType {
		case "object":
			return false, "expected object at $"
		case "array":
			return false, "expected array at $"
		case "string":
			return false, "expected string at $"
		case "boolean":
			return false, "expected boolean at $"
		case "integer":
			return false, "expected integer at $"
		case "number":
			return false, "expected number at $"
		default:
			return true, ""
		}
	}
	ok, reason := validateValueAgainstSchema(args, schema, schema.Defs, "$")
	if ok {
		return true, ""
	}
	return false, reason
}

func inferSchemaType(schema *tool.Schema) string {
	if schema == nil {
		return ""
	}
	if schema.Type != "" {
		return schema.Type
	}
	if len(schema.Properties) > 0 {
		return "object"
	}
	if schema.Items != nil {
		return "array"
	}
	return ""
}

// validateValueAgainstSchema validates a value against a subset of JSON Schema and skips unknown schema types.
func validateValueAgainstSchema(value any, schema *tool.Schema, defs map[string]*tool.Schema, path string) (bool, string) {
	if schema == nil || value == nil {
		return true, ""
	}
	if schema.Ref != "" {
		resolved := resolveSchemaRef(schema.Ref, defs)
		if resolved == nil {
			return true, ""
		}
		return validateValueAgainstSchema(value, resolved, defs, path)
	}
	switch inferSchemaType(schema) {
	case "object":
		return validateObjectValueAgainstSchema(value, schema, defs, path)
	case "array":
		return validateArrayValueAgainstSchema(value, schema, defs, path)
	case "string":
		return validateStringValueAgainstSchema(value, schema, path)
	case "boolean":
		return validateBooleanValueAgainstSchema(value, path)
	case "integer":
		return validateIntegerValueAgainstSchema(value, schema, path)
	case "number":
		return validateNumberValueAgainstSchema(value, schema, path)
	default:
		if num, ok := value.(json.Number); ok {
			if _, ok := parseJSONNumber(num); ok {
				return validateNumericBounds(num, schema, path)
			}
		}
		return true, ""
	}
}

func validateObjectValueAgainstSchema(value any, schema *tool.Schema, defs map[string]*tool.Schema, path string) (bool, string) {
	asMap, ok := value.(map[string]any)
	if !ok {
		return false, fmt.Sprintf("expected object at %s", path)
	}
	for key, propSchema := range schema.Properties {
		propValue, exists := asMap[key]
		if !exists {
			continue
		}
		ok2, reason := validateValueAgainstSchema(propValue, propSchema, defs, path+"."+key)
		if !ok2 {
			return false, reason
		}
	}
	return true, ""
}

func validateArrayValueAgainstSchema(value any, schema *tool.Schema, defs map[string]*tool.Schema, path string) (bool, string) {
	asSlice, ok := value.([]any)
	if !ok {
		return false, fmt.Sprintf("expected array at %s", path)
	}
	if schema.Items == nil {
		return true, ""
	}
	for i, item := range asSlice {
		ok2, reason := validateValueAgainstSchema(item, schema.Items, defs, fmt.Sprintf("%s[%d]", path, i))
		if !ok2 {
			return false, reason
		}
	}
	return true, ""
}

func validateStringValueAgainstSchema(value any, schema *tool.Schema, path string) (bool, string) {
	str, ok := value.(string)
	if !ok {
		return false, fmt.Sprintf("expected string at %s", path)
	}
	if schema == nil || schema.Pattern == "" {
		return true, ""
	}
	re, err := regexp.Compile(schema.Pattern)
	if err != nil {
		// JSON Schema patterns use ECMA-262 syntax; Go regexp supports a subset.
		return true, ""
	}
	if re.MatchString(str) {
		return true, ""
	}
	return false, fmt.Sprintf("string at %s does not match pattern", path)
}

func validateBooleanValueAgainstSchema(value any, path string) (bool, string) {
	if _, ok := value.(bool); ok {
		return true, ""
	}
	return false, fmt.Sprintf("expected boolean at %s", path)
}

func validateIntegerValueAgainstSchema(value any, schema *tool.Schema, path string) (bool, string) {
	num, ok := value.(json.Number)
	if !ok {
		return false, fmt.Sprintf("expected integer at %s", path)
	}
	rat, ok := parseJSONNumber(num)
	if !ok || !rat.IsInt() {
		return false, fmt.Sprintf("expected integer at %s", path)
	}
	return validateNumericBounds(num, schema, path)
}

func validateNumberValueAgainstSchema(value any, schema *tool.Schema, path string) (bool, string) {
	num, ok := value.(json.Number)
	if !ok {
		return false, fmt.Sprintf("expected number at %s", path)
	}
	if _, ok := parseJSONNumber(num); !ok {
		return false, fmt.Sprintf("expected number at %s", path)
	}
	return validateNumericBounds(num, schema, path)
}

// parseJSONNumber converts a json.Number into a big.Rat without a float64 round trip.
// This exists so inclusive and exclusive schema bounds stay exact above 2^53.
// Without this, encoding/json float64 parsing would round large integer tokens.
//
// Token length is capped before Rat.SetString so hostile exponent strings cannot
// trigger unbounded allocation (CVE-2022-23772 / gosec G113).
func parseJSONNumber(num json.Number) (*big.Rat, bool) {
	if num == "" {
		return nil, false
	}
	if len(num) > maxJSONNumberTokenLen {
		return nil, false
	}
	rat, ok := new(big.Rat).SetString(string(num)) //nolint:gosec // G113: length capped by maxJSONNumberTokenLen above
	if !ok {
		return nil, false
	}
	return rat, true
}

// compareJSONNumbers compares two JSON number tokens using exact rational math.
func compareJSONNumbers(a, b json.Number) (int, bool) {
	ra, ok := parseJSONNumber(a)
	if !ok {
		return 0, false
	}
	rb, ok := parseJSONNumber(b)
	if !ok {
		return 0, false
	}
	return ra.Cmp(rb), true
}

// validateNumericBounds enforces minimum, maximum, exclusiveMinimum, and
// exclusiveMaximum from the schema against a decoded json.Number value.
// An unparsable bound is skipped so the remaining bounds still apply.
func validateNumericBounds(num json.Number, schema *tool.Schema, path string) (bool, string) {
	if schema == nil {
		return true, ""
	}
	if schema.Minimum != "" {
		if cmp, ok := compareJSONNumbers(num, schema.Minimum); ok && cmp < 0 {
			return false, fmt.Sprintf("number at %s is below minimum", path)
		}
	}
	if schema.Maximum != "" {
		if cmp, ok := compareJSONNumbers(num, schema.Maximum); ok && cmp > 0 {
			return false, fmt.Sprintf("number at %s is above maximum", path)
		}
	}
	if schema.ExclusiveMinimum != "" {
		if cmp, ok := compareJSONNumbers(num, schema.ExclusiveMinimum); ok && cmp <= 0 {
			return false, fmt.Sprintf("number at %s is not above exclusiveMinimum", path)
		}
	}
	if schema.ExclusiveMaximum != "" {
		if cmp, ok := compareJSONNumbers(num, schema.ExclusiveMaximum); ok && cmp >= 0 {
			return false, fmt.Sprintf("number at %s is not below exclusiveMaximum", path)
		}
	}
	return true, ""
}

// splitToolResults groups tool result messages by tool_call_id based on tool call validity.
func splitToolResults(
	toolResults []model.Message,
	firstSourceIndex int,
	validIDs map[string]struct{},
	invalidIDs map[string]struct{},
) toolResultSplit {
	out := toolResultSplit{
		kept:        make([]indexedMessage, 0, len(toolResults)),
		invalidByID: make(map[string][]indexedMessage),
	}
	respondedValidIDs := make(map[string]struct{}, len(validIDs))
	for i, message := range toolResults {
		tr := indexedMessage{
			message:     message,
			sourceIndex: firstSourceIndex + i,
		}
		if message.ToolID == "" {
			out.orphan = append(out.orphan, tr)
			continue
		}
		if _, ok := validIDs[message.ToolID]; ok {
			if _, responded := respondedValidIDs[message.ToolID]; responded {
				out.orphan = append(out.orphan, tr)
				continue
			}
			respondedValidIDs[message.ToolID] = struct{}{}
			out.kept = append(out.kept, tr)
			continue
		}
		if _, ok := invalidIDs[message.ToolID]; ok {
			out.invalidByID[message.ToolID] = append(
				out.invalidByID[message.ToolID],
				tr,
			)
			continue
		}
		out.orphan = append(out.orphan, tr)
	}
	return out
}

// downgradeInvalidToolCall converts an invalid tool call into a user message that preserves its payload.
func downgradeInvalidToolCall(ctx context.Context, call model.ToolCall, reason string) model.Message {
	log.WarnfContext(ctx,
		"toolcall: downgraded invalid tool call to user message: name=%q id=%q reason=%q",
		call.Function.Name,
		call.ID,
		reason,
	)
	content := fmt.Sprintf(
		"%s Tool call arguments were downgraded to a user message (%s).\nname: %s\nid: %s\narguments:\n```text\n%s\n```",
		invalidToolCallTag,
		reason,
		call.Function.Name,
		call.ID,
		string(call.Function.Arguments),
	)
	return model.Message{
		Role:    model.RoleUser,
		Content: content,
	}
}

// downgradeOrphanToolCall converts a tool call without a matching tool result into a user message.
func downgradeOrphanToolCall(ctx context.Context, call model.ToolCall) model.Message {
	log.WarnfContext(ctx,
		"toolcall: downgraded orphan tool call to user message: name=%q id=%q",
		call.Function.Name,
		call.ID,
	)
	content := fmt.Sprintf(
		"%s Tool call was downgraded to a user message because no matching tool result exists.\nname: %s\nid: %s\narguments:\n```text\n%s\n```",
		orphanToolCallTag,
		call.Function.Name,
		call.ID,
		string(call.Function.Arguments),
	)
	return model.Message{
		Role:    model.RoleUser,
		Content: content,
	}
}

// downgradeInvalidToolResult converts a tool result associated with an invalid tool call into a user message.
func downgradeInvalidToolResult(ctx context.Context, msg model.Message) model.Message {
	log.WarnfContext(ctx,
		"toolcall: downgraded invalid tool result to user message: tool_name=%q tool_call_id=%q",
		msg.ToolName,
		msg.ToolID,
	)
	content := fmt.Sprintf(
		"%s Tool result was downgraded to a user message.\ntool_call_id: %s\ntool_name: %s\ncontent:\n```text\n%s\n```",
		invalidToolResultTag,
		msg.ToolID,
		msg.ToolName,
		msg.Content,
	)
	return model.Message{
		Role:    model.RoleUser,
		Content: content,
	}
}

// downgradeOrphanToolResult converts an orphaned tool result into a user message.
func downgradeOrphanToolResult(ctx context.Context, msg model.Message) model.Message {
	log.WarnfContext(ctx,
		"toolcall: downgraded orphan tool result to user message: tool_name=%q tool_call_id=%q",
		msg.ToolName,
		msg.ToolID,
	)
	content := fmt.Sprintf(
		"%s Tool result was downgraded to a user message because it is orphaned.\ntool_call_id: %s\ntool_name: %s\ncontent:\n```text\n%s\n```",
		orphanToolResultTag,
		msg.ToolID,
		msg.ToolName,
		msg.Content,
	)
	return model.Message{
		Role:    model.RoleUser,
		Content: content,
	}
}

// resolveSchemaRef resolves a local JSON schema #/$defs reference.
func resolveSchemaRef(ref string, defs map[string]*tool.Schema) *tool.Schema {
	if defs == nil {
		return nil
	}
	const prefix = "#/$defs/"
	if !strings.HasPrefix(ref, prefix) {
		return nil
	}
	name := strings.TrimPrefix(ref, prefix)
	if name == "" {
		return nil
	}
	return defs[name]
}
