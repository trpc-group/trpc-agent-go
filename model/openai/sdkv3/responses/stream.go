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
	"maps"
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
	eventResponseFunctionCallArgsDelta = "response.function_call_arguments.delta"
	eventResponseFunctionCallArgsDone  = "response.function_call_arguments.done"
	eventResponseOutputItemAdded       = "response.output_item.added"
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
			emit(apiErrorResponse(fmt.Errorf("openai/responses: decode stream event: %w", err)))
			return
		}
		if event.Type == "" {
			emit(apiErrorResponse(errors.New("openai/responses: stream event has no type")))
			return
		}
		terminal, keepGoing := handleStreamEvent(m.name, acc, &event, emit)
		if !keepGoing || terminal {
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
	staged    stagedOutput
	// tools maps namespaced function calls in the completed response back to
	// request tools.
	tools *toolPlan
}

func handleStreamEvent(
	modelName string,
	acc *streamAccumulator,
	event *responses.ResponseStreamEventUnion,
	emit func(*model.Response) bool,
) (bool, bool) {
	switch event.Type {
	case eventResponseCreated, eventResponseInProgress:
		if event.Response.ID != "" {
			acc.id = event.Response.ID
			acc.created = createdUnix(&event.Response)
		}
		return false, true
	case eventResponseOutputTextDelta, eventResponseRefusalDelta:
		if event.Delta == "" {
			return false, true
		}
		acc.staged.observe(event)
		return false, emit(projectPartial(modelName, acc, event.Delta, ""))
	case eventResponseReasoningSummaryDelta, eventResponseReasoningTextDelta:
		if event.Delta == "" {
			return false, true
		}
		acc.staged.observe(event)
		return false, emit(projectPartial(modelName, acc, "", event.Delta))
	case eventResponseOutputItemDone:
		if outputItemObserved(event.Item) {
			acc.staged.observe(event)
		}
		acc.recordReasoning(event)
		return false, true
	case eventResponseCompleted, eventResponseIncomplete, eventResponseFailed, eventResponseCancelled, eventError:
		return handleTerminalStreamEvent(modelName, acc, event, emit)
	case eventResponseOutputItemAdded:
		// The item stays private until response.completed. Its presence still
		// shows that native output was produced.
		if outputItemObserved(event.Item) {
			acc.staged.observe(event)
		}
		return false, true
	case eventResponseFunctionCallArgsDelta:
		if event.Delta != "" {
			acc.staged.observe(event)
		}
		return false, true
	case eventResponseFunctionCallArgsDone:
		// Arguments stay private until a successful terminal event.
		// A call name, argument payload, or item ID still shows that a
		// function call was produced.
		var legacy struct {
			Name string `json:"name"`
		}
		// New SDK versions no longer declare name on this event. Preserve
		// detection of output from compatible services that still send it.
		_ = json.Unmarshal([]byte(event.RawJSON()), &legacy)
		if legacy.Name != "" || event.Arguments != "" || event.ItemID != "" {
			acc.staged.observe(event)
		}
		return false, true
	default:
		// A known item-scoped event (e.g. content_part.added) can reveal a
		// missing sibling even though it does not produce a visible preview.
		// Vendor extensions and keepalives cannot claim an output slot.
		if (event.JSON.OutputIndex.Raw() != "" || event.ItemID != "") && event.AsAny() != nil {
			acc.staged.observe(event)
		}
		return false, true
	}
}

// handleTerminalStreamEvent projects a terminal stream event. A response is
// committed only for a valid completed snapshot.
func handleTerminalStreamEvent(
	modelName string,
	acc *streamAccumulator,
	event *responses.ResponseStreamEventUnion,
	emit func(*model.Response) bool,
) (bool, bool) {
	switch event.Type {
	case eventResponseCompleted:
		resp := event.Response
		output := resp.Output
		if len(output) != 0 {
			acc.selectReplayReasoning(output)
			output = acc.staged.restoreMissingCalls(output)
		}
		missing := len(resp.Output) == 0 || len(output) > len(resp.Output)
		// Only complete staged items may supply both output and an omitted status.
		minimal := missing && resp.JSON.Status.Raw() == respjson.Omitted && resp.JSON.ID.Valid() && resp.ID != ""
		if resp.Status != responses.ResponseStatusCompleted && !minimal {
			return true, emit(responseStatusError(&resp))
		}
		if missing && (!absentOrNull(resp.JSON.Error) || !absentOrNull(resp.JSON.IncompleteDetails)) {
			return true, emit(apiErrorResponse(errors.New("openai/responses: response.completed contains error or incomplete details")))
		}
		if len(resp.Output) == 0 {
			if !resp.JSON.Output.Valid() && resp.JSON.Output.Raw() != "" {
				return true, emit(apiErrorResponse(errors.New("openai/responses: invalid response.completed output")))
			}
			var err error
			if output, err = acc.staged.completed(); err != nil {
				return true, emit(apiErrorResponse(err))
			}
		}
		if minimal {
			if len(output) == 0 {
				return true, emit(responseStatusError(&resp))
			}
			resp.Status = responses.ResponseStatusCompleted
		}
		resp.Output = output
		final, err := projectRequestResponse(&resp, modelName, acc.tools)
		if err != nil {
			return true, emit(apiErrorResponse(err))
		}
		return true, emit(final)
	case eventResponseIncomplete, eventResponseFailed, eventResponseCancelled, eventError:
		if event.Response.Status != "" {
			return true, emit(responseStatusError(&event.Response))
		}
		message := event.Message
		if message == "" {
			message = "responses stream did not complete"
		}
		result := apiErrorResponse(errors.New(message))
		result.Error.Code = strPtr(event.Code)
		result.Error.Param = strPtr(event.Param)
		return true, emit(result)
	default:
		return false, true
	}
}

func absentOrNull(f respjson.Field) bool {
	return f.Raw() == respjson.Omitted || f.Raw() == respjson.Null
}

// stagedOutput records items in case response.completed omits some or all of them.
// A nil indexed slot is an observed item for which no full done event arrived.
type stagedOutput struct {
	indexed    map[int64]*responses.ResponseOutputItemUnion
	ordered    []responses.ResponseOutputItemUnion
	previewIDs map[string]struct{}
	ambiguous  bool
	doneCalls  int
}

func (s *stagedOutput) observe(e *responses.ResponseStreamEventUnion) {
	if s.ambiguous {
		return
	}
	done := e.Type == eventResponseOutputItemDone
	if done && e.Item.Type == outputTypeFunctionCall {
		s.doneCalls++
	}
	if e.JSON.OutputIndex.Raw() == "" {
		if done {
			s.ordered = append(s.ordered, e.Item)
			return
		}
		id := firstNonEmpty(e.ItemID, e.Item.ID)
		if id == "" {
			s.ambiguous = true
			return
		}
		if s.previewIDs == nil {
			s.previewIDs = make(map[string]struct{})
		}
		s.previewIDs[id] = struct{}{}
		return
	}
	if !e.JSON.OutputIndex.Valid() || e.OutputIndex < 0 {
		s.ambiguous = true
		return
	}
	if s.indexed == nil {
		s.indexed = make(map[int64]*responses.ResponseOutputItemUnion)
	}
	prior, seen := s.indexed[e.OutputIndex]
	switch {
	case done && prior != nil:
		s.ambiguous = true
	case done:
		s.indexed[e.OutputIndex] = &e.Item
	case !seen:
		s.indexed[e.OutputIndex] = nil
	}
}

func (s *stagedOutput) completed() ([]responses.ResponseOutputItemUnion, error) {
	const problem = "openai/responses: response.completed output is empty after streamed output"
	if s.ambiguous || (len(s.indexed) != 0 && len(s.ordered) != 0) {
		return nil, errors.New(problem + ": ambiguous output item positions")
	}
	items := s.ordered
	if len(s.indexed) != 0 {
		// Bound allocation by the observed item count, not a wire-provided index.
		items = make([]responses.ResponseOutputItemUnion, len(s.indexed))
		for i := range items {
			item := s.indexed[int64(i)]
			if item == nil {
				return nil, fmt.Errorf("%s: missing output_item.done at index %d", problem, i)
			}
			items[i] = *item
		}
	}
	for i := range items {
		delete(s.previewIDs, items[i].ID)
	}
	if len(s.previewIDs) != 0 {
		return nil, errors.New(problem + ": preview without a matching output_item.done")
	}
	for i := range items {
		if items[i].Type == outputTypeMessage {
			if err := completeDoneMessage(&items[i]); err != nil {
				return nil, fmt.Errorf("openai/responses: output_item.done at index %d: %w", i, err)
			}
		}
	}
	return items, nil
}

// restoreMissingCalls only fills an ordered, strict subset of completed
// function calls. A complete or contradictory snapshot keeps its original
// interpretation. Never join names or argument fragments from different items.
func (s *stagedOutput) restoreMissingCalls(output []responses.ResponseOutputItemUnion) []responses.ResponseOutputItemUnion {
	if s.doneCalls == 0 || s.ambiguous || (len(s.indexed) != 0 && len(s.ordered) != 0) {
		return output
	}
	var repeated int
	for _, item := range output {
		if item.Type == outputTypeFunctionCall {
			repeated++
		}
	}
	if repeated >= s.doneCalls {
		return output // Includes the usual full snapshot; terminal arguments win.
	}
	// The nonempty terminal already supplies output. A missing index or a
	// preview of an unrelated item cannot invalidate a complete call, and
	// cannot contribute one either. Never size a slice by a wire-provided index.
	items := s.ordered
	for _, index := range slices.Sorted(maps.Keys(s.indexed)) {
		if item := s.indexed[index]; item != nil && item.Type == outputTypeFunctionCall {
			items = append(items, *item)
		}
	}
	calls := make([]responses.ResponseOutputItemUnion, 0, s.doneCalls)
	positions := make(map[string]int, s.doneCalls)
	for _, item := range items {
		if item.Type != outputTypeFunctionCall {
			continue
		}
		if _, exists := positions[item.CallID]; exists || !validCompletedItem(&item) {
			return output
		}
		positions[item.CallID] = len(calls)
		calls = append(calls, item)
	}
	// Each repeated call anchors its missing predecessors without disturbing
	// the terminal's other items. Remaining done calls follow in their own order.
	merged := make([]responses.ResponseOutputItemUnion, 0, len(output)+len(calls)-repeated)
	next := 0
	for _, item := range output {
		if item.Type != outputTypeFunctionCall {
			merged = append(merged, item)
			continue
		}
		pos, ok := positions[item.CallID]
		if !ok || pos < next || !validCompletedItem(&item) {
			return output // Not an ordered subset; never mask a malformed terminal call.
		}
		merged = append(merged, calls[next:pos+1]...)
		next = pos + 1
	}
	return append(merged, calls[next:]...)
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
		return nil // projectOutput validates explicit values; never override them.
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
func (acc *streamAccumulator) selectReplayReasoning(output []responses.ResponseOutputItemUnion) {
	if len(acc.reasoning) == 0 {
		return
	}
	positions := make(map[string][]int)
	for i := range output {
		id := output[i].ID
		if output[i].Type == outputTypeReasoning && acc.reasoning[id] != nil {
			positions[id] = append(positions[id], i)
		}
	}
	for id, indices := range positions {
		candidates := acc.reasoning[id]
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
