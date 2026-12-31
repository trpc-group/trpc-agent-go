//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/respjson"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	eventResponseCreated               = "response.created"
	eventResponseInProgress            = "response.in_progress"
	eventResponseCompleted             = "response.completed"
	eventResponseIncomplete            = "response.incomplete"
	eventResponseFailed                = "response.failed"
	eventResponseCancelled             = "response.cancelled"
	eventResponseOutputTextDelta       = "response.output_text.delta"
	eventResponseRefusalDelta          = "response.refusal.delta"
	eventResponseOutputItemAdded       = "response.output_item.added"
	eventResponseFunctionArgsDelta     = "response.function_call_arguments.delta"
	eventResponseOutputItemDone        = "response.output_item.done"
	eventResponseReasoningSummaryDelta = "response.reasoning_summary_text.delta"
	eventResponseReasoningTextDelta    = "response.reasoning_text.delta"
	eventError                         = "error"
)

func (m *Model) handleStreaming(
	ctx context.Context,
	params responses.ResponseNewParams,
	tools *toolPlan,
	opts []option.RequestOption,
	emit func(*model.Response) bool,
) {
	var raw *http.Response
	streamOpts := append(append([]option.RequestOption{}, opts...), option.WithJSONSet("stream", true))
	if err := m.client.Execute(ctx, http.MethodPost, "responses", params, &raw, streamOpts...); err != nil {
		if ctx.Err() == nil {
			emit(apiErrorResponse(err))
		}
		return
	}
	if raw == nil || raw.Body == nil {
		emit(apiErrorResponse(errNilStreamBody))
		return
	}
	defer raw.Body.Close()

	acc := &streamAccumulator{tools: tools}
	if m.showToolCallDelta {
		acc.previews = newToolCallPreviews()
	}
	decoder := ssestream.NewDecoder(raw)
	for decoder.Next() {
		if ctx.Err() != nil {
			return
		}
		data := bytes.TrimSpace(decoder.Event().Data)
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		var event responses.ResponseStreamEventUnion
		if err := json.Unmarshal(data, &event); err != nil {
			// Skip this frame without relaxing terminal validation.
			log.DebugfContext(ctx, "openai/responses: skipped stream event reason=json_decode_failed payload_bytes=%d", len(data))
			continue
		}
		if event.Type == eventError {
			normalizeStreamError(&event)
		}
		if event.Type == "" || needsNestedStreamError(&event) {
			emit(streamEnvelopeError(data, event.Type))
			return
		}
		if !handleStreamEvent(m.name, acc, &event, emit) {
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	if err := decoder.Err(); err != nil && !errors.Is(err, io.EOF) {
		emit(apiErrorResponse(fmt.Errorf("openai/responses: read stream: %w", err)))
		return
	}
	emit(apiErrorResponse(errors.New("openai/responses: stream ended before a terminal response event")))
}

const streamErrorFallback = "responses stream did not complete"

func normalizeStreamError(event *responses.ResponseStreamEventUnion) {
	resp := &event.Response
	resp.Status = errorString(resp.JSON.Status, resp.Status)
	if resp.Status != "" {
		detail := &resp.Error
		detail.Message = errorString(detail.JSON.Message, detail.Message)
		detail.Code = errorCode(detail.JSON.Code, detail.Code)
		return
	}
	event.Message = errorString(event.JSON.Message, event.Message)
	event.Code = errorCode(event.JSON.Code, event.Code)
	event.Param = errorString(event.JSON.Param, event.Param)
}

// The SDK coerces non-string values into strings, including raw objects.
func errorString[T ~string](field respjson.Field, value T) T {
	if !strings.HasPrefix(field.Raw(), `"`) || strings.TrimSpace(string(value)) == "" {
		return ""
	}
	return value
}

func errorCode[T ~string](field respjson.Field, value T) T {
	raw := field.Raw()
	if len(raw) > 0 && (raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		return T(raw)
	}
	return errorString(field, value)
}

// Never mix a gateway's normalized diagnostics with its raw details.
func needsNestedStreamError(event *responses.ResponseStreamEventUnion) bool {
	return event.Type == eventError && event.Response.Status == "" &&
		event.Message == "" && event.Code == "" && event.Param == ""
}

// Some endpoints send HTTP error envelopes with or without type "error".
// The SDK has already decoded the full event. The 16 KiB limit only bounds
// the second decode and the nested error details exposed to callers.
func streamEnvelopeError(data []byte, eventType string) *model.Response {
	const maxEnvelopeBytes = 16 << 10
	fallback := errMissingStreamEventType
	if eventType == eventError {
		fallback = errors.New(streamErrorFallback)
	}
	var envelope map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber() // Preserve the exact text of numeric error codes.
	if len(data) > maxEnvelopeBytes || decoder.Decode(&envelope) != nil {
		return apiErrorResponse(fallback)
	}
	// Only an absent discriminator or an exact type "error" is supported.
	for k := range envelope {
		if strings.EqualFold(k, "type") && (eventType == "" || k != "type" || envelope[k] != eventError) {
			return apiErrorResponse(fallback)
		}
	}
	// Read exact field names independently so a malformed field cannot hide the others.
	detail, _ := envelope["error"].(map[string]any)
	text := func(key string) string {
		s, _ := detail[key].(string)
		if strings.TrimSpace(s) == "" {
			return ""
		}
		return s
	}
	message, kind := text("message"), text("type")
	code := text("code")
	if n, ok := detail["code"].(json.Number); ok {
		code = n.String()
	}
	if message == "" && kind == "" && code == "" {
		return apiErrorResponse(fallback)
	}
	result := apiErrorResponse(errors.New(firstNonEmpty(message, streamErrorFallback)))
	result.Error.Type = providerErrorType(kind)
	result.Error.Code = strPtr(code)
	result.Error.Param = strPtr(text("param"))
	return result
}

var (
	errNilStreamBody          = errors.New("openai/responses: empty stream body")
	errMissingStreamEventType = errors.New("openai/responses: stream event has no type")
)

type streamAccumulator struct {
	id       string
	created  int64
	done     []responses.ResponseOutputItemUnion
	previews *toolCallPreviews
	// tools resolves the same names for previews and completed calls.
	tools *toolPlan
}

// handleStreamEvent reports whether the decoder should read another event.
func handleStreamEvent(
	modelName string,
	acc *streamAccumulator,
	event *responses.ResponseStreamEventUnion,
	emit func(*model.Response) bool,
) bool {
	switch event.Type {
	case eventResponseCreated, eventResponseInProgress:
		if event.Response.ID != "" {
			acc.id = event.Response.ID
			acc.created = createdUnix(&event.Response)
		}
	case eventResponseOutputTextDelta, eventResponseRefusalDelta:
		return event.Delta == "" || emit(projectPartial(modelName, acc, event.Delta, ""))
	case eventResponseReasoningSummaryDelta, eventResponseReasoningTextDelta:
		return event.Delta == "" || emit(projectPartial(modelName, acc, "", event.Delta))
	case eventResponseOutputItemAdded:
		acc.previews.add(event, acc.tools)
	case eventResponseFunctionArgsDelta:
		if event.Delta == "" || !strings.HasPrefix(event.JSON.Delta.Raw(), `"`) {
			return true
		}
		if call := acc.previews.lookup(event, event.ItemID); call != nil {
			partial := projectPartial(modelName, acc, "", "")
			partial.Choices[0].Delta.ToolCalls = []model.ToolCall{call.fragment(event.Delta)}
			return emit(partial)
		}
	case eventResponseOutputItemDone:
		if call := acc.previews.lookup(event, event.Item.ID); call != nil {
			call.closed = true
		}
		if keepDoneItem(&event.Item) {
			acc.done = append(acc.done, event.Item)
		}
	case eventResponseCompleted:
		emit(projectCompletedStreamEvent(modelName, acc, event.Response))
		return false
	case eventResponseIncomplete, eventResponseFailed, eventResponseCancelled, eventError:
		if event.Response.Status != "" {
			emit(responseStatusError(&event.Response))
			return false
		}
		message := event.Message
		if message == "" {
			message = streamErrorFallback
		}
		result := apiErrorResponse(errors.New(message))
		result.Error.Code = strPtr(event.Code)
		result.Error.Param = strPtr(event.Param)
		emit(result)
		return false
	}
	return true
}

func projectCompletedStreamEvent(modelName string, acc *streamAccumulator, resp responses.Response) *model.Response {
	if resp.Status != responses.ResponseStatusCompleted {
		// The completed event can establish an omitted status, independently
		// of which output is usable. An explicit status always takes precedence.
		id := resp.JSON.ID
		if resp.JSON.Status.Raw() != respjson.Omitted || !id.Valid() ||
			!strings.HasPrefix(id.Raw(), `"`) || strings.TrimSpace(resp.ID) == "" {
			return responseStatusError(&resp)
		}
		resp.Status = responses.ResponseStatusCompleted
	}
	if !absentOrNull(resp.JSON.Error) || !absentOrNull(resp.JSON.IncompleteDetails) {
		return apiErrorResponse(errors.New("openai/responses: response.completed contains error or incomplete details"))
	}

	// Streaming output comes exclusively from item completions in arrival order.
	for i := range acc.done {
		if acc.done[i].Type != outputTypeMessage {
			continue
		}
		if err := completeDoneMessage(&acc.done[i]); err != nil {
			return apiErrorResponse(fmt.Errorf("openai/responses: output_item.done at position %d: %w", i, err))
		}
	}
	resp.Output = acc.done
	final, err := projectRequestResponse(&resp, modelName, acc.tools)
	if err != nil {
		return apiErrorResponse(err)
	}
	return final
}

func absentOrNull(f respjson.Field) bool {
	return f.Raw() == respjson.Omitted || f.Raw() == respjson.Null
}

func completeDoneMessage(item *responses.ResponseOutputItemUnion) error {
	if !item.JSON.Content.Valid() {
		return errors.New("message has no content array")
	}
	for _, part := range item.Content {
		if (part.Type == contentTypeOutputText && !part.JSON.Text.Valid()) ||
			(part.Type == contentTypeRefusal && !part.JSON.Refusal.Valid()) {
			return fmt.Errorf("incomplete message content part %q", part.Type)
		}
	}
	if item.JSON.Status.Raw() != respjson.Omitted {
		return nil // projectOutput validates explicit values.
	}
	// A map would silently merge duplicate type fields before projection.
	original := json.RawMessage(item.RawJSON())
	if _, err := outputItemType(original); err != nil {
		return err
	}
	// The two completion events establish status. Persist only that implied
	// field so native replay can validate this otherwise unchanged message.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(original, &fields); err != nil {
		return err
	}
	fields["status"] = json.RawMessage(`"completed"`)
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, item)
}

func keepDoneItem(item *responses.ResponseOutputItemUnion) bool {
	if item.Type == outputTypeFunctionCall {
		// The SDK can coerce non-string IDs to strings. Check the wire type
		// here and leave explicit blank IDs to normal call validation.
		return strings.HasPrefix(item.JSON.CallID.Raw(), `"`)
	}
	return item.Type != "" || item.ID != "" || item.CallID != "" || item.Name != ""
}

func projectPartial(modelName string, acc *streamAccumulator, delta, reasoningDelta string) *model.Response {
	return &model.Response{
		ID:        acc.id,
		Object:    model.ObjectTypeChatCompletionChunk,
		Created:   acc.created,
		Model:     modelName,
		Timestamp: time.Now(),
		IsPartial: true,
		Choices: []model.Choice{{
			Index: 0,
			Delta: model.Message{
				Role:             model.RoleAssistant,
				Content:          delta,
				ReasoningContent: reasoningDelta,
			},
		}},
	}
}
