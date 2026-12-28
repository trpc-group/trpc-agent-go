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
		if event.Type == eventError {
			normalizeStreamError(&event)
		}
		if event.Type == "" || needsNestedStreamError(&event) {
			emit(streamEnvelopeError(data, event.Type))
			return
		}
		terminal, keepGoing := handleStreamEvent(ctx, m.name, acc, &event, emit)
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

const streamErrorFallback = "responses stream did not complete"

// The SDK coerces non-string values into strings, including raw objects.
// Check the original JSON before using a field or letting it mask a nested error.
func normalizeStreamError(event *responses.ResponseStreamEventUnion) {
	if !strings.HasPrefix(event.Response.JSON.Status.Raw(), `"`) {
		event.Response.Status = ""
	}
	if !strings.HasPrefix(event.JSON.Message.Raw(), `"`) {
		event.Message = ""
	}
	if !strings.HasPrefix(event.JSON.Param.Raw(), `"`) {
		event.Param = ""
	}
	raw := event.JSON.Code.Raw()
	if len(raw) > 0 && (raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		event.Code = raw
	} else if !strings.HasPrefix(raw, `"`) {
		event.Code = ""
	}
}

// Never mix a gateway's normalized diagnostics with its raw details.
func needsNestedStreamError(event *responses.ResponseStreamEventUnion) bool {
	return event.Type == eventError && event.Response.Status == "" &&
		event.Message == "" && event.Code == "" && event.Param == ""
}

// Some endpoints send the HTTP error envelope as a stream frame, with or
// without type "error". Bound both decoding work and exposed provider text.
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
	message, _ := detail["message"].(string)
	kind, _ := detail["type"].(string)
	param, _ := detail["param"].(string)
	code, _ := detail["code"].(string)
	if n, ok := detail["code"].(json.Number); ok {
		code = n.String()
	}
	if message == "" && kind == "" && code == "" {
		return apiErrorResponse(fallback)
	}
	result := apiErrorResponse(errors.New(firstNonEmpty(message, streamErrorFallback)))
	result.Error.Code = strPtr(code)
	result.Error.Param = strPtr(param)
	if kind != "" {
		result.Error.Type = kind
	}
	return result
}

var (
	errNilStreamBody          = errors.New("openai/responses: empty stream body")
	errMissingStreamEventType = errors.New("openai/responses: stream event has no type")
)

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
	ctx context.Context,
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
		return handleTerminalStreamEvent(ctx, modelName, acc, event, emit)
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
	ctx context.Context,
	modelName string,
	acc *streamAccumulator,
	event *responses.ResponseStreamEventUnion,
	emit func(*model.Response) bool,
) (bool, bool) {
	switch event.Type {
	case eventResponseCompleted:
		return true, emit(projectCompletedStreamEvent(ctx, modelName, acc, event.Response))
	case eventResponseIncomplete, eventResponseFailed, eventResponseCancelled, eventError:
		if event.Response.Status != "" {
			return true, emit(responseStatusError(&event.Response))
		}
		message := event.Message
		if message == "" {
			message = streamErrorFallback
		}
		result := apiErrorResponse(errors.New(message))
		result.Error.Code = strPtr(event.Code)
		result.Error.Param = strPtr(event.Param)
		return true, emit(result)
	default:
		return false, true
	}
}

func projectCompletedStreamEvent(ctx context.Context, modelName string, acc *streamAccumulator, resp responses.Response) *model.Response {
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

	output := resp.Output
	if len(output) == 0 {
		var err error
		if output, err = acc.staged.completed(); err != nil {
			return apiErrorResponse(err)
		}
	} else {
		staged := acc.staged.preferredCompletedCalls(output, acc.tools)
		acc.selectReplayReasoning(output)
		if staged != nil {
			output = staged
			// Indexed batches omit only observed slots that never received done.
			if skipped := len(acc.staged.indexed) - len(staged); skipped > 0 {
				log.DebugfContext(ctx, "openai/responses: selected=done reason=missing_done skipped_slots=%d", skipped)
			}
		} else if acc.staged.doneCalls > 0 && acc.staged.ambiguousPositions() {
			log.DebugfContext(ctx, "openai/responses: selected=terminal reason=ambiguous_positions")
		}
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

func (s *stagedOutput) ambiguousPositions() bool {
	return s.ambiguous || (len(s.indexed) != 0 && len(s.ordered) != 0)
}

func (s *stagedOutput) completed() ([]responses.ResponseOutputItemUnion, error) {
	const problem = "openai/responses: response.completed output is empty after streamed output"
	if s.ambiguousPositions() {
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

// preferredCompletedCalls selects an independent ordered batch, not a union
// with terminal calls. Malformed staged items cannot replace valid terminal
// output. The terminal's non-call items must be accounted for, so a
// protocol ambiguity never discards visible text or provider replay state.
func (s *stagedOutput) preferredCompletedCalls(output []responses.ResponseOutputItemUnion, tools *toolPlan) []responses.ResponseOutputItemUnion {
	if s.doneCalls == 0 || s.ambiguousPositions() {
		return nil
	}
	items := append([]responses.ResponseOutputItemUnion(nil), s.ordered...)
	for _, index := range slices.Sorted(maps.Keys(s.indexed)) {
		if item := s.indexed[index]; item != nil {
			items = append(items, *item)
		}
	}
	for i := range items {
		if items[i].Type == outputTypeMessage && completeDoneMessage(&items[i]) != nil {
			return nil
		}
	}
	if !containsOrderedNonCalls(items, output) {
		return nil
	}
	// Projection validates native items and call IDs. An unknown function is
	// still a call: keep its identity so the tool executor can report it missing.
	if _, _, err := projectOutput(items, tools); err != nil {
		return nil
	}
	return items
}

// Every non-call terminal item must match a staged item in order. Use raw
// typed values so provider-specific metadata and large numbers aren't dropped.
func containsOrderedNonCalls(staged, terminal []responses.ResponseOutputItemUnion) bool {
	stagedReasoning, terminalReasoning := reasoningIDCounts(staged), reasoningIDCounts(terminal)
	next := 0
	for i := range terminal {
		item := &terminal[i]
		if item.Type == outputTypeFunctionCall {
			continue
		}
		uniqueReason := item.ID != "" && stagedReasoning[item.ID] == 1 && terminalReasoning[item.ID] == 1
		for next < len(staged) && !sameStagedNonCall(&staged[next], item, uniqueReason) {
			next++
		}
		if next == len(staged) {
			return false
		}
		next++
	}
	return true
}

func reasoningIDCounts(items []responses.ResponseOutputItemUnion) map[string]int {
	counts := make(map[string]int)
	for _, item := range items {
		if item.Type == outputTypeReasoning {
			counts[item.ID]++
		}
	}
	return counts
}

func sameStagedNonCall(done, terminal *responses.ResponseOutputItemUnion, uniqueReason bool) bool {
	if done.Type != terminal.Type {
		return false
	}
	if done.Type == outputTypeMessage && done.Role == string(model.RoleAssistant) &&
		done.Status == string(responses.ResponseOutputMessageStatusCompleted) &&
		terminal.JSON.Status.Raw() == respjson.Omitted {
		// completeDoneMessage has checked the staged content and supplied
		// any missing status. Compare the terminal copy without changing it.
		return equalRawOutputItems(done, terminal, "status")
	}
	if done.Type == outputTypeReasoning && uniqueReason {
		// A staged reasoning item can supply ciphertext, but must not erase
		// ciphertext from its matching terminal item.
		return (done.EncryptedContent != "" || terminal.EncryptedContent == "") &&
			sameReasoningExceptCiphertext(done, terminal)
	}
	return equalRawOutputItems(done, terminal, "")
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
	return equalRawOutputItems(a, b, "encrypted_content")
}

func equalRawOutputItems(a, b *responses.ResponseOutputItemUnion, ignoreField string) bool {
	fields := func(item *responses.ResponseOutputItemUnion) map[string]any {
		var values map[string]any
		decoder := json.NewDecoder(strings.NewReader(item.RawJSON()))
		decoder.UseNumber()
		if err := decoder.Decode(&values); err != nil {
			return nil
		}
		delete(values, ignoreField)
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
