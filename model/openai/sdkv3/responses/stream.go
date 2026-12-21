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
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/respjson"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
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
		if event.Type == "" {
			emit(apiErrorResponse(errors.New("openai/responses: stream event has no type")))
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

var errNilStreamBody = errors.New("openai/responses: empty stream body")

type streamAccumulator struct {
	id        string
	created   int64
	reasoning map[string]*reasoningCandidates
	done      []responses.ResponseOutputItemUnion
	// tools maps namespaced function calls in the completed response back to
	// request tools.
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
	case eventResponseOutputItemDone:
		if outputItemObserved(event.Item) {
			acc.done = append(acc.done, event.Item)
			acc.recordReasoning(event)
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
			message = "responses stream did not complete"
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
	if raw := resp.JSON.Output.Raw(); raw != respjson.Omitted &&
		(!resp.JSON.Output.Valid() || !strings.HasPrefix(raw, "[")) {
		return apiErrorResponse(errors.New("openai/responses: invalid response.completed output"))
	}

	output, err := acc.completedOutput(resp.Output)
	if err != nil {
		return apiErrorResponse(err)
	}
	resp.Output = output
	final, err := projectRequestResponse(&resp, modelName, acc.tools)
	if err != nil {
		return apiErrorResponse(err)
	}
	return final
}

func absentOrNull(f respjson.Field) bool {
	return f.Raw() == respjson.Omitted || f.Raw() == respjson.Null
}

// Messages and tool calls come only from done events in arrival order.
// Only reasoning may supply additional replay state at completion.
func (acc *streamAccumulator) completedOutput(terminal []responses.ResponseOutputItemUnion) ([]responses.ResponseOutputItemUnion, error) {
	for i := range acc.done {
		if acc.done[i].Type != outputTypeMessage {
			continue
		}
		if err := completeDoneMessage(&acc.done[i]); err != nil {
			return nil, fmt.Errorf("openai/responses: output_item.done at position %d: %w", i, err)
		}
	}
	positions, err := terminalReasoningPositions(terminal)
	if err != nil || len(positions) == 0 {
		return acc.done, err
	}
	acc.selectReplayReasoning(terminal, positions)
	done := slices.DeleteFunc(acc.done, func(item responses.ResponseOutputItemUnion) bool {
		return item.Type == outputTypeReasoning && len(positions[item.ID]) != 0
	})
	// Preserve the terminal reasoning positions, filling the other positions
	// from done events even when the two output lists differ in length.
	out := terminal[:0]
	for i := range terminal {
		if terminal[i].Type == outputTypeReasoning {
			out = append(out, terminal[i])
		} else if len(done) != 0 {
			out = append(out, done[0])
			done = done[1:]
		}
	}
	return append(out, done...), nil
}

// Check for unsupported output types even though terminal copies of
// messages and calls never supply their contents or arguments.
func terminalReasoningPositions(output []responses.ResponseOutputItemUnion) (map[string][]int, error) {
	positions := make(map[string][]int)
	for i := range output {
		item := &output[i]
		switch item.Type {
		case outputTypeReasoning:
			positions[item.ID] = append(positions[item.ID], i)
		case outputTypeFunctionCall, outputTypeToolSearchCall, outputTypeToolSearchOutput:
			continue
		case outputTypeMessage:
			for _, part := range item.Content {
				if part.Type != contentTypeOutputText && part.Type != contentTypeRefusal {
					return nil, fmt.Errorf("openai/responses: message item %q has unsupported content type %q", item.ID, part.Type)
				}
			}
		default:
			return nil, fmt.Errorf("openai/responses: unsupported native item type %q", item.Type)
		}
	}
	return positions, nil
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
	// The two completion events establish status. Persist only that implied
	// field so native replay can validate this otherwise unchanged message.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(item.RawJSON()), &fields); err != nil {
		return err
	}
	fields["status"] = json.RawMessage(`"completed"`)
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, item)
}

// unique is set for a single candidate. A missing or repeated index disables
// positional matching for the entire ID by clearing byIndex.
type reasoningCandidates struct {
	unique  *responses.ResponseOutputItemUnion
	byIndex map[int64]*responses.ResponseOutputItemUnion
}

func validCompletedItem(item *responses.ResponseOutputItemUnion) bool {
	_, err := responseshistory.ReadCompletedItem([]byte(item.RawJSON()))
	return err == nil
}

func (acc *streamAccumulator) recordReasoning(event *responses.ResponseStreamEventUnion) {
	if event.Item.Type != outputTypeReasoning || event.Item.EncryptedContent == "" ||
		!event.Item.JSON.EncryptedContent.Valid() || !validCompletedItem(&event.Item) {
		return
	}
	if acc.reasoning == nil {
		acc.reasoning = make(map[string]*reasoningCandidates)
	}
	item := event.Item
	candidates := acc.reasoning[item.ID]
	if candidates == nil {
		candidates = &reasoningCandidates{unique: &item, byIndex: make(map[int64]*responses.ResponseOutputItemUnion)}
		acc.reasoning[item.ID] = candidates
	} else {
		candidates.unique = nil
	}
	if candidates.byIndex == nil {
		return
	}
	index := event.OutputIndex
	_, duplicate := candidates.byIndex[index]
	if !event.JSON.OutputIndex.Valid() || index < 0 || duplicate {
		candidates.byIndex = nil
		return
	}
	candidates.byIndex[index] = &item
}

// selectReplayReasoning keeps the terminal order and replaces only complete,
// identifiable reasoning items with the provider's replayable done items.
func (acc *streamAccumulator) selectReplayReasoning(output []responses.ResponseOutputItemUnion, positions map[string][]int) {
	for id, indices := range positions {
		candidates := acc.reasoning[id]
		if candidates == nil {
			continue
		}
		if len(indices) == 1 && candidates.unique != nil {
			final := &output[indices[0]]
			if validCompletedItem(final) {
				*final = *candidates.unique
			}
			continue
		}
		if !candidates.covers(indices) {
			continue
		}
		for _, i := range indices {
			done := candidates.byIndex[int64(i)]
			if validCompletedItem(&output[i]) && sameReasoningExceptCiphertext(done, &output[i]) {
				output[i] = *done
			}
		}
	}
}

// An overlapping subset of positions cannot identify items with a repeated ID.
func (c *reasoningCandidates) covers(indices []int) bool {
	if len(indices) != len(c.byIndex) {
		return false
	}
	for _, i := range indices {
		if c.byIndex[int64(i)] == nil {
			return false
		}
	}
	return true
}

func sameReasoningExceptCiphertext(a, b *responses.ResponseOutputItemUnion) bool {
	fields := func(item *responses.ResponseOutputItemUnion) map[string]any {
		var values map[string]any
		decoder := json.NewDecoder(strings.NewReader(item.RawJSON()))
		decoder.UseNumber()
		if err := decoder.Decode(&values); err != nil {
			return nil
		}
		delete(values, "encrypted_content")
		return values
	}
	left, right := fields(a), fields(b)
	return left != nil && right != nil && reflect.DeepEqual(left, right)
}

func outputItemObserved(item responses.ResponseOutputItemUnion) bool {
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
