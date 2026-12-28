//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package model

import (
	"reflect"
	"time"
)

// Error type constants for ResponseError.Type field.
const (
	ErrorTypeStreamError = "stream_error"
	ErrorTypeAPIError    = "api_error"
	ErrorTypeFlowError   = "flow_error"
	ErrorTypeRunError    = "run_error"
	// ErrorTypeCancelled indicates an error resulting from the caller actively canceling the operation or from a timeout.
	ErrorTypeCancelled = "cancelled"
)

// Object type constants for Response.Object field.
const (
	ObjectTypeError = "error"
	// ObjectTypeToolResponse is the object type for tool response events.
	ObjectTypeToolResponse = "tool.response"
	// ObjectTypePreprocessingBasic is the object type for basic preprocessing events.
	ObjectTypePreprocessingBasic = "preprocessing.basic"
	// ObjectTypePreprocessingContent is the object type for content preprocessing events.
	ObjectTypePreprocessingContent = "preprocessing.content"
	// ObjectTypePreprocessingIdentity is the object type for identity preprocessing events.
	ObjectTypePreprocessingIdentity = "preprocessing.identity"
	// ObjectTypePreprocessingInstruction is the object type for instruction preprocessing events.
	ObjectTypePreprocessingInstruction = "preprocessing.instruction"
	// ObjectTypePreprocessingPlanning is the object type for planning preprocessing events.
	ObjectTypePreprocessingPlanning = "preprocessing.planning"
	// ObjectTypePreprocessingStatus is the object type for diagnostic preprocessing status events.
	ObjectTypePreprocessingStatus = "preprocessing.status"
	// ObjectTypePostprocessingPlanning is the object type for planning postprocessing events.
	ObjectTypePostprocessingPlanning = "postprocessing.planning"
	// ObjectTypePostprocessingCodeExecution is the object type for code execution postprocessing events.
	ObjectTypePostprocessingCodeExecution = "postprocessing.code_execution"
	// ObjectTypeTransfer is the object type for agent transfer events.
	ObjectTypeTransfer = "agent.transfer"
	// ObjectTypeRunnerCompletion is the object type for runner completion events.
	ObjectTypeRunnerCompletion = "runner.completion"
	// ObjectTypeModelInterrupted marks a model generation interrupted by queued
	// user input. The event is non-final (Done=false), has no choices or error,
	// and its response ID identifies the interrupted response when available.
	// No further deltas for that response follow it; the enclosing run may continue.
	ObjectTypeModelInterrupted = "model.interrupted"
	// ObjectTypeStateUpdate is the object type for state update events.
	ObjectTypeStateUpdate = "state.update"

	// ObjectTypeChatCompletionChunk is the object type for chat completion chunk events.
	ObjectTypeChatCompletionChunk = "chat.completion.chunk"
	// ObjectTypeChatCompletion is the object type for chat completion events.
	ObjectTypeChatCompletion = "chat.completion"
)

// Choice represents a single completion choice.
type Choice struct {
	// Index is the index of the choice.
	Index int `json:"index"`
	// Message is the message content.
	Message Message `json:"message,omitempty"`
	// Delta is the delta message content.
	Delta Message `json:"delta,omitempty"`
	// FinishReason is the reason the choice was finished.
	// "stop", "length", "content_filter", etc.
	FinishReason *string `json:"finish_reason,omitempty"`
	// Logprobs contains token-level log probability data when the provider returns it.
	Logprobs *Logprobs `json:"logprobs,omitempty"`
}

// Logprobs represents token-level log probability information.
type Logprobs struct {
	// Content contains log probability data for generated content tokens.
	Content []TokenLogprob `json:"content,omitempty"`
}

// TokenLogprob represents the log probability data for one generated token.
type TokenLogprob struct {
	// Token is the generated token text.
	Token string `json:"token"`
	// Logprob is the natural-log probability for Token.
	Logprob float64 `json:"logprob"`
	// Bytes contains the UTF-8 bytes of Token when the provider returns them.
	Bytes []int `json:"bytes,omitempty"`
	// TopLogprobs contains alternative tokens and their log probabilities.
	TopLogprobs []TopLogprob `json:"top_logprobs,omitempty"`
}

// TopLogprob represents one alternative token and its log probability.
type TopLogprob struct {
	// Token is the alternative token text.
	Token string `json:"token"`
	// Logprob is the natural-log probability for Token.
	Logprob float64 `json:"logprob"`
	// Bytes contains the UTF-8 bytes of Token when the provider returns them.
	Bytes []int `json:"bytes,omitempty"`
}

// TimingInfo represents timing information for token generation.
// It accumulates durations across multiple LLM calls within a flow.
type TimingInfo struct {

	// FirstTokenDuration is the accumulated duration from request start to the first meaningful token.
	// A "meaningful token" is defined as the first chunk containing reasoning content, regular content, or tool calls.
	// Empty chunks are skipped. For multiple LLM calls (e.g., tool calls), this accumulates the duration of each call.
	FirstTokenDuration time.Duration `json:"time_to_first_token,omitempty"`

	// ReasoningDuration is the accumulated duration of reasoning phases (streaming mode only).
	// Measured from the first reasoning chunk to the last reasoning chunk in each LLM call.
	// For non-streaming requests, this field will remain 0 as reasoning duration cannot be measured precisely.
	ReasoningDuration time.Duration `json:"reasoning_duration,omitempty"`
}

// PromptCacheAccounting describes whether prompt token counts include cache tokens.
type PromptCacheAccounting string

const (
	// PromptCacheAccountingUnspecified means the producer has not declared whether
	// prompt tokens include cache reads and writes. Its value is the empty string;
	// it does not imply either inclusive or exclusive accounting.
	PromptCacheAccountingUnspecified PromptCacheAccounting = ""
	// PromptCacheAccountingInclusive means prompt tokens include cache reads and writes.
	PromptCacheAccountingInclusive PromptCacheAccounting = "inclusive"
	// PromptCacheAccountingExclusive means prompt tokens exclude cache reads and writes.
	PromptCacheAccountingExclusive PromptCacheAccounting = "exclusive"
)

// Usage represents token usage information.
type Usage struct {
	// PromptTokens is the number of tokens in the prompt.
	PromptTokens int `json:"prompt_tokens"`

	// CompletionTokens is the number of tokens in the completion.
	CompletionTokens int `json:"completion_tokens"`

	// TotalTokens is the total number of tokens in the response.
	TotalTokens int `json:"total_tokens"`

	// PromptTokensDetails is the details of the prompt tokens.
	PromptTokensDetails PromptTokensDetails `json:"prompt_tokens_details"`

	// CompletionTokensDetails is the details of the completion tokens.
	CompletionTokensDetails CompletionTokensDetails `json:"completion_tokens_details"`

	// TimingInfo contains detailed timing information for token generation.
	TimingInfo *TimingInfo `json:"timing_info,omitempty"`

	// PromptCacheAccounting declares whether PromptTokens includes the cache
	// read and creation counts in PromptTokensDetails.
	// An empty string means the producer has not provided this information;
	// it does not imply either inclusive or exclusive accounting. Consumers
	// should retain their existing fallback for empty or unrecognized values.
	// The declaration is irrelevant when there are no prompt cache counts.
	// It is excluded from JSON: decoding into an existing Usage preserves it.
	// For a full replacement, decode into a fresh Usage or explicitly reset it
	// to PromptCacheAccountingUnspecified before decoding.
	PromptCacheAccounting PromptCacheAccounting `json:"-"`
}

// PromptTokensDetails is the details of the prompt tokens.
type PromptTokensDetails struct {
	// CachedTokens is the number of cached tokens read from prompt cache
	// (OpenAI-compatible cached_tokens, Gemini cachedContentTokenCount, and a
	// compatibility alias for Anthropic/Bedrock cache reads).
	CachedTokens int `json:"cached_tokens"`
	// CacheCreationTokens is the number of prompt tokens written to cache
	// (e.g., OpenAI/compatible cache_write_tokens or cache_creation_tokens,
	// Anthropic cache_creation_input_tokens, Bedrock cacheWriteInputTokens).
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
	// CacheReadTokens is the number of prompt tokens read from an explicit
	// provider cache (e.g., Anthropic cache_read_input_tokens, Bedrock
	// cacheReadInputTokens, or gateway cache_read_tokens).
	CacheReadTokens int `json:"cache_read_tokens,omitempty"`
}

// CompletionTokensDetails is the details of the completion tokens.
// It intentionally exposes reasoning tokens first; other OpenAI SDK completion
// detail fields such as audio tokens and prediction token counters are deferred
// until the model package has provider-agnostic semantics for them.
type CompletionTokensDetails struct {
	// ReasoningTokens is the number of tokens generated for reasoning.
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

// Response is the response from the model.
//
// Error Handling Note:
// The Error field in this struct represents API-level errors that occur
// after successful communication with the model service. This is different
// from function-level errors returned by GenerateContent(), which indicate
// system-level failures that prevent communication entirely.
//
// Examples of Response.Error:
// - API rate limit exceeded
// - Content filtered by safety systems
// - Model-specific processing errors
// - Streaming connection errors
//
// Examples of function-level errors:
// - Invalid request parameters
// - Network connectivity issues
// - Authentication failures
type Response struct {
	// ID is the unique identifier for this response.
	ID string `json:"id"`

	// Object describes the type of object returned (e.g., "chat.completion").
	Object string `json:"object"`

	// Created is the Unix timestamp when the response was created.
	Created int64 `json:"created"`

	// Model is the model used to generate the response.
	Model string `json:"model"`

	// Choices contains the completion choices.
	Choices []Choice `json:"choices"`

	// Usage contains token usage information (may be nil for streaming responses).
	Usage *Usage `json:"usage,omitempty"`

	// SystemFingerprint is a unique identifier for the backend configuration.
	SystemFingerprint *string `json:"system_fingerprint,omitempty"`

	// Error contains API-level error information if the request failed.
	// This is nil for successful responses.
	// Note: This is different from function-level errors returned by GenerateContent().
	Error *ResponseError `json:"error,omitempty"`

	// Timestamp when this response chunk was received (for streaming).
	Timestamp time.Time `json:"timestamp"`

	// Done indicates if the llm flow should stop.
	Done bool `json:"done"`

	// IsPartial indicates if this is a partial response.
	IsPartial bool `json:"is_partial"`
}

// Clone creates a deep copy of the response.
//
// For ToolCall.ExtraFields, Clone deep-copies JSON-compatible values (booleans,
// numbers, strings, []any, map[string]any), []byte, []string, time.Time,
// *time.Time, typed slices/arrays/maps, and structs or pointers whose fields
// are all exported (preserving original Go dynamic types and cyclic container
// references). Opaque structs (and pointers to structs) that contain unexported
// fields or synchronization primitives (such as sync.Mutex) are preserved as-is
// rather than shallow-copied.
func (rsp *Response) Clone() *Response {
	if rsp == nil {
		return nil
	}
	clone := *rsp
	clone.Choices = make([]Choice, len(rsp.Choices))
	for i, choice := range rsp.Choices {
		clone.Choices[i] = cloneChoice(choice)
	}
	if rsp.Usage != nil {
		// Copy the whole value, including prompt cache accounting, then deep copy pointers.
		usage := *rsp.Usage
		usage.TimingInfo = nil
		clone.Usage = &usage
		// Deep copy TimingInfo if present
		if rsp.Usage.TimingInfo != nil {
			clone.Usage.TimingInfo = &TimingInfo{
				FirstTokenDuration: rsp.Usage.TimingInfo.FirstTokenDuration,
				ReasoningDuration:  rsp.Usage.TimingInfo.ReasoningDuration,
			}
		}
	}
	// Deep copy Error if present.
	if rsp.Error != nil {
		clone.Error = &ResponseError{
			Message: rsp.Error.Message,
			Type:    rsp.Error.Type,
			Param:   cloneStringPtr(rsp.Error.Param),
			Code:    cloneStringPtr(rsp.Error.Code),
		}
	}
	// Deep copy SystemFingerprint if present.
	clone.SystemFingerprint = cloneStringPtr(rsp.SystemFingerprint)
	return &clone
}

func cloneChoice(choice Choice) Choice {
	cloned := choice
	cloned.Message = cloneMessage(choice.Message)
	cloned.Delta = cloneMessage(choice.Delta)
	cloned.FinishReason = cloneStringPtr(choice.FinishReason)
	cloned.Logprobs = cloneLogprobs(choice.Logprobs)
	return cloned
}

func cloneMessage(msg Message) Message {
	cloned := msg
	cloned.ContentParts = cloneContentParts(msg.ContentParts)
	cloned.ToolCalls = cloneToolCalls(msg.ToolCalls)
	cloned.ProviderData = msg.ProviderData.clone()
	return cloned
}

func cloneContentParts(parts []ContentPart) []ContentPart {
	if parts == nil {
		return nil
	}
	cloned := make([]ContentPart, len(parts))
	for i, part := range parts {
		cloned[i] = cloneContentPart(part)
	}
	return cloned
}

func cloneContentPart(part ContentPart) ContentPart {
	cp := part
	cp.Text = cloneStringPtr(part.Text)
	if part.Image != nil {
		img := *part.Image
		img.Data = cloneBytes(part.Image.Data)
		cp.Image = &img
	}
	if part.Audio != nil {
		aud := *part.Audio
		aud.Data = cloneBytes(part.Audio.Data)
		cp.Audio = &aud
	}
	if part.Video != nil {
		vid := *part.Video
		vid.Data = cloneBytes(part.Video.Data)
		cp.Video = &vid
	}
	if part.File != nil {
		file := *part.File
		file.Data = cloneBytes(part.File.Data)
		cp.File = &file
	}
	if part.ContentRef != nil {
		ref := *part.ContentRef
		cp.ContentRef = &ref
	}
	return cp
}

func cloneToolCalls(toolCalls []ToolCall) []ToolCall {
	if toolCalls == nil {
		return nil
	}
	cloned := make([]ToolCall, len(toolCalls))
	for i, tc := range toolCalls {
		tcCopy := tc
		tcCopy.Function.Arguments = cloneBytes(tc.Function.Arguments)
		if tc.Index != nil {
			idx := *tc.Index
			tcCopy.Index = &idx
		}
		tcCopy.ExtraFields = cloneExtraFields(tc.ExtraFields)
		cloned[i] = tcCopy
	}
	return cloned
}

type extraFieldVisitKey struct {
	ptr    uintptr
	typ    reflect.Type
	length int
}

var timeType = reflect.TypeOf(time.Time{})

// cloneExtraFields deep-copies a ToolCall.ExtraFields map while preserving
// existing Go dynamic types (such as float64, []byte, []string, and typed
// nested containers) so default-mode plugins and clients observe identical
// types after Response.Clone(). Structs containing unexported fields or
// synchronization primitives (except immutable time.Time) are returned as-is
// instead of shallow-copied.
func cloneExtraFields(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	return cloneExtraFieldsMap(src, nil)
}

func cloneExtraFieldsMap(
	src map[string]any,
	seen map[extraFieldVisitKey]reflect.Value,
) map[string]any {
	if src == nil {
		return nil
	}
	rv := reflect.ValueOf(src)
	key := extraFieldVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
	if seen != nil {
		if existing, ok := seen[key]; ok {
			return existing.Interface().(map[string]any)
		}
	}
	cloned := make(map[string]any, len(src))
	if seen == nil {
		seen = map[extraFieldVisitKey]reflect.Value{key: reflect.ValueOf(cloned)}
	} else {
		seen[key] = reflect.ValueOf(cloned)
	}
	for k, v := range src {
		cloned[k] = cloneExtraFieldValue(v, seen)
	}
	return cloned
}

func cloneExtraFieldValue(
	v any,
	seen map[extraFieldVisitKey]reflect.Value,
) any {
	if v == nil {
		return nil
	}
	switch typed := v.(type) {
	case bool, string,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64, complex64, complex128:
		return typed
	case []byte:
		return cloneBytes(typed)
	case []string:
		if typed == nil {
			return typed
		}
		return append([]string{}, typed...)
	case time.Time:
		return typed
	case *time.Time:
		if typed == nil {
			return typed
		}
		cp := *typed
		return &cp
	case map[string]any:
		return cloneExtraFieldsMap(typed, seen)
	case []any:
		return cloneAnySlice(typed, seen)
	default:
		return cloneReflectValue(reflect.ValueOf(v), seen).Interface()
	}
}

func cloneAnySlice(
	src []any,
	seen map[extraFieldVisitKey]reflect.Value,
) []any {
	if src == nil {
		return nil
	}
	if len(src) == 0 {
		return []any{}
	}
	rv := reflect.ValueOf(src)
	key := extraFieldVisitKey{ptr: rv.Pointer(), typ: rv.Type(), length: len(src)}
	if seen != nil {
		if existing, ok := seen[key]; ok {
			return existing.Interface().([]any)
		}
	}
	cloned := make([]any, len(src))
	if seen == nil {
		seen = map[extraFieldVisitKey]reflect.Value{key: reflect.ValueOf(cloned)}
	} else {
		seen[key] = reflect.ValueOf(cloned)
	}
	for i, item := range src {
		cloned[i] = cloneExtraFieldValue(item, seen)
	}
	return cloned
}

func cloneReflectValue(
	v reflect.Value,
	seen map[extraFieldVisitKey]reflect.Value,
) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.Slice:
		return cloneReflectSlice(v, seen)
	case reflect.Array:
		if !isDeepCloneableValueType(v.Type()) {
			return v
		}
		dst := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			dst.Index(i).Set(cloneReflectValue(v.Index(i), seen))
		}
		return dst
	case reflect.Map:
		return cloneReflectMap(v, seen)
	case reflect.Pointer:
		return cloneReflectPointer(v, seen)
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		return cloneReflectValue(v.Elem(), seen)
	case reflect.Struct:
		if v.Type() == timeType || !isDeepCloneableStructType(v.Type()) {
			return v
		}
		dst := reflect.New(v.Type()).Elem()
		for i := 0; i < v.NumField(); i++ {
			dst.Field(i).Set(cloneReflectValue(v.Field(i), seen))
		}
		return dst
	default:
		return v
	}
}

func isDeepCloneableStructType(t reflect.Type) bool {
	if t == timeType {
		return true
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() || !isDeepCloneableValueType(f.Type) {
			return false
		}
	}
	return true
}

func isDeepCloneableValueType(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Struct:
		return isDeepCloneableStructType(t)
	case reflect.Array:
		return isDeepCloneableValueType(t.Elem())
	default:
		return true
	}
}

func cloneReflectSlice(
	v reflect.Value,
	seen map[extraFieldVisitKey]reflect.Value,
) reflect.Value {
	if v.IsNil() {
		return v
	}
	if v.Len() == 0 {
		return reflect.MakeSlice(v.Type(), 0, 0)
	}
	key := extraFieldVisitKey{ptr: v.Pointer(), typ: v.Type(), length: v.Len()}
	if seen != nil {
		if existing, ok := seen[key]; ok {
			return existing
		}
	}
	dst := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
	if seen == nil {
		seen = map[extraFieldVisitKey]reflect.Value{key: dst}
	} else {
		seen[key] = dst
	}
	for i := 0; i < v.Len(); i++ {
		dst.Index(i).Set(cloneReflectValue(v.Index(i), seen))
	}
	return dst
}

func cloneReflectMap(
	v reflect.Value,
	seen map[extraFieldVisitKey]reflect.Value,
) reflect.Value {
	if v.IsNil() {
		return v
	}
	key := extraFieldVisitKey{ptr: v.Pointer(), typ: v.Type()}
	if seen != nil {
		if existing, ok := seen[key]; ok {
			return existing
		}
	}
	dst := reflect.MakeMapWithSize(v.Type(), v.Len())
	if seen == nil {
		seen = map[extraFieldVisitKey]reflect.Value{key: dst}
	} else {
		seen[key] = dst
	}
	iter := v.MapRange()
	for iter.Next() {
		dst.SetMapIndex(
			cloneReflectValue(iter.Key(), seen),
			cloneReflectValue(iter.Value(), seen),
		)
	}
	return dst
}

func cloneReflectPointer(
	v reflect.Value,
	seen map[extraFieldVisitKey]reflect.Value,
) reflect.Value {
	if v.IsNil() {
		return v
	}
	if !isDeepCloneableValueType(v.Type().Elem()) {
		return v
	}
	key := extraFieldVisitKey{ptr: v.Pointer(), typ: v.Type()}
	if seen != nil {
		if existing, ok := seen[key]; ok {
			return existing
		}
	}
	dst := reflect.New(v.Type().Elem())
	if seen == nil {
		seen = map[extraFieldVisitKey]reflect.Value{key: dst}
	} else {
		seen[key] = dst
	}
	dst.Elem().Set(cloneReflectValue(v.Elem(), seen))
	return dst
}

func cloneStringPtr(s *string) *string {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte{}, b...)
}

func cloneLogprobs(logprobs *Logprobs) *Logprobs {
	if logprobs == nil {
		return nil
	}
	cloned := &Logprobs{}
	if logprobs.Content != nil {
		cloned.Content = make([]TokenLogprob, len(logprobs.Content))
		for i, token := range logprobs.Content {
			cloned.Content[i] = TokenLogprob{
				Token:   token.Token,
				Logprob: token.Logprob,
				Bytes:   append([]int(nil), token.Bytes...),
			}
			if token.TopLogprobs != nil {
				cloned.Content[i].TopLogprobs = make([]TopLogprob, len(token.TopLogprobs))
				for j, top := range token.TopLogprobs {
					cloned.Content[i].TopLogprobs[j] = TopLogprob{
						Token:   top.Token,
						Logprob: top.Logprob,
						Bytes:   append([]int(nil), top.Bytes...),
					}
				}
			}
		}
	}
	return cloned
}

// IsValidContent checks if the response has valid content for message generation.
func (rsp *Response) IsValidContent() bool {
	if rsp == nil {
		return false
	}

	if rsp.IsToolCallResponse() || rsp.IsToolResultResponse() {
		return true
	}
	// Check if event has choices with meaningful payload.
	for _, choice := range rsp.Choices {
		if HasPayload(choice.Message) || HasPayload(choice.Delta) {
			return true
		}
	}
	return false
}

// IsUserMessage checks if the response is a user message.
func (rsp *Response) IsUserMessage() bool {
	if rsp == nil || len(rsp.Choices) == 0 {
		return false
	}
	for _, choice := range rsp.Choices {
		if choice.Message.Role == RoleUser || choice.Delta.Role == RoleUser {
			return true
		}
	}
	return false
}

// IsToolResultResponse  checks if the response is a tool call result response.
func (rsp *Response) IsToolResultResponse() bool {
	return rsp != nil && len(rsp.Choices) > 0 && (rsp.Choices[0].Message.ToolID != "" || rsp.Choices[0].Delta.ToolID != "")
}

// IsToolCallResponse checks if the response is related to tool calls.
func (rsp *Response) IsToolCallResponse() bool {
	return rsp != nil && len(rsp.Choices) > 0 && (len(rsp.Choices[0].Message.ToolCalls) > 0 || len(rsp.Choices[0].Delta.ToolCalls) > 0)
}

// GetToolCallIDs gets the IDs of tool calls from the response.
func (rsp *Response) GetToolCallIDs() []string {
	ids := make([]string, 0)
	if rsp == nil || len(rsp.Choices) <= 0 {
		return ids
	}
	for _, choice := range rsp.Choices {
		for _, toolCall := range choice.Message.ToolCalls {
			ids = append(ids, toolCall.ID)
		}
		for _, toolCall := range choice.Delta.ToolCalls {
			ids = append(ids, toolCall.ID)
		}
	}
	return ids
}

// GetToolResultIDs gets the IDs of tool results from the response.
func (rsp *Response) GetToolResultIDs() []string {
	ids := make([]string, 0)
	if rsp == nil || len(rsp.Choices) <= 0 {
		return ids
	}
	for _, choice := range rsp.Choices {
		if choice.Message.ToolID != "" {
			ids = append(ids, choice.Message.ToolID)
		}
		if choice.Delta.ToolID != "" {
			ids = append(ids, choice.Delta.ToolID)
		}
	}
	return ids
}

// IsFinalResponse checks if the Response is a final response.
func (rsp *Response) IsFinalResponse() bool {
	if rsp == nil {
		return true
	}

	if rsp.IsPartial || rsp.IsToolCallResponse() {
		return false
	}

	// Consider response final if it's marked as done and has content or error.
	return rsp.Done && (len(rsp.Choices) > 0 || rsp.Error != nil)
}

// ResponseError represents an error response from the API.
type ResponseError struct {
	// Message is the error message.
	Message string `json:"message"`

	// Type is the type of error.
	Type string `json:"type"`

	// Param is the parameter that caused the error.
	Param *string `json:"param,omitempty"`

	// Code is the error code.
	Code *string `json:"code,omitempty"`
}

// Error implements the error interface.
func (e *ResponseError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}
