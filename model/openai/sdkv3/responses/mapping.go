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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/packages/respjson"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	responseProvider = responseshistory.Protocol
	functionToolType = "function"

	incompleteReasonContentFilter = "content_filter"

	outputTypeMessage          = responseshistory.Message
	outputTypeFunctionCall     = responseshistory.FunctionCall
	outputTypeReasoning        = responseshistory.Reasoning
	outputTypeToolSearchCall   = responseshistory.ToolSearchCall
	outputTypeToolSearchOutput = responseshistory.ToolSearchOutput
	contentTypeOutputText      = responseshistory.OutputText
	contentTypeRefusal         = responseshistory.Refusal

	executionServer = "server"
	executionClient = "client"

	// extraFieldInclude is the only extra-field key consumed as an additive
	// include list. Nested and indexed paths keep the managed-field rejection.
	extraFieldInclude    = "include"
	extraFieldToolChoice = "tool_choice"
)

var officialReasoningEfforts = map[string]shared.ReasoningEffort{
	string(shared.ReasoningEffortNone):    shared.ReasoningEffortNone,
	string(shared.ReasoningEffortMinimal): shared.ReasoningEffortMinimal,
	string(shared.ReasoningEffortLow):     shared.ReasoningEffortLow,
	string(shared.ReasoningEffortMedium):  shared.ReasoningEffortMedium,
	string(shared.ReasoningEffortHigh):    shared.ReasoningEffortHigh,
	string(shared.ReasoningEffortXhigh):   shared.ReasoningEffortXhigh,
	string(shared.ReasoningEffortMax):     shared.ReasoningEffortMax,
}

type nativeItem = responseshistory.Item

func validateRequest(request *model.Request) error {
	if request == nil {
		return fmt.Errorf("openai/responses: request cannot be nil")
	}
	if len(request.Stop) > 0 {
		return fmt.Errorf("openai/responses: stop is not supported by the Responses API")
	}
	if request.PresencePenalty != nil {
		return fmt.Errorf("openai/responses: presence_penalty is not supported by the Responses API")
	}
	if request.FrequencyPenalty != nil {
		return fmt.Errorf("openai/responses: frequency_penalty is not supported by the Responses API")
	}
	if request.Logprobs != nil || request.TopLogprobs != nil {
		return fmt.Errorf("openai/responses: logprobs is not supported by this adapter")
	}
	if request.ReasoningEffort != nil && strings.TrimSpace(*request.ReasoningEffort) != "" {
		if _, ok := officialReasoningEfforts[*request.ReasoningEffort]; !ok {
			return fmt.Errorf("openai/responses: unsupported reasoning_effort %q", *request.ReasoningEffort)
		}
	}
	if err := validateExtraFields(request.ExtraFields); err != nil {
		return err
	}
	return nil
}

// buildParams converts request into API parameters. The returned tool plan
// maps function calls in the response back to request tools.
func (m *Model) buildParams(ctx context.Context, request *model.Request) (responses.ResponseNewParams, *toolPlan, error) {
	if strings.TrimSpace(m.name) == "" {
		return responses.ResponseNewParams{}, nil, fmt.Errorf("openai/responses: model name cannot be empty")
	}
	if m.hostedTools.err != nil {
		return responses.ResponseNewParams{}, nil, m.hostedTools.err
	}
	if err := validateExtraFields(m.extraFields); err != nil {
		return responses.ResponseNewParams{}, nil, err
	}
	calls := newCallTracker()
	items, err := m.convertInput(request.Messages, calls)
	if err != nil {
		return responses.ResponseNewParams{}, nil, err
	}
	// Finalization keeps the normal tool selection. A summary can explicitly
	// drop optional tools to fit its budget, including model-level tools.
	preserve, summary := modelrequest.SummaryToolsFromContext(ctx)
	keepTools := !summary || preserve
	var plan *toolPlan
	if keepTools {
		plan, err = m.planTools(ctx, request)
		if err != nil {
			return responses.ResponseNewParams{}, nil, err
		}
	} else {
		plan = &toolPlan{videos: &videoSources{}}
	}
	// A retained video reference always requires a matching declaration.
	if keepTools || calls.sources.execution != "" {
		if err := m.planVideo(ctx, plan, calls.sources); err != nil {
			return responses.ResponseNewParams{}, nil, err
		}
	}
	if keepTools {
		plan.params = append(plan.params, m.hostedTools.params...)
	}
	params, err := m.buildRequestParams(ctx, request, items, plan)
	if err != nil {
		return responses.ResponseNewParams{}, nil, err
	}
	return params, plan, nil
}

func (m *Model) buildRequestParams(
	ctx context.Context,
	request *model.Request,
	items responses.ResponseInputParam,
	plan *toolPlan,
) (responses.ResponseNewParams, error) {
	include, err := mergeIncludes(m.extraFields, request.ExtraFields)
	if err != nil {
		return responses.ResponseNewParams{}, err
	}
	params := responses.ResponseNewParams{
		Model:   shared.ResponsesModel(m.name),
		Store:   openai.Bool(m.store),
		Include: include,
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: items,
		},
	}
	if request.MaxTokens != nil {
		params.MaxOutputTokens = openai.Int(int64(*request.MaxTokens))
	}
	if request.Temperature != nil {
		params.Temperature = openai.Float(*request.Temperature)
	}
	if request.TopP != nil {
		params.TopP = openai.Float(*request.TopP)
	}
	if request.ReasoningEffort != nil && strings.TrimSpace(*request.ReasoningEffort) != "" {
		params.Reasoning.Effort = officialReasoningEfforts[*request.ReasoningEffort]
	}
	if request.StructuredOutput != nil {
		format, ok := convertStructuredOutput(request.StructuredOutput)
		if !ok {
			return responses.ResponseNewParams{}, fmt.Errorf("openai/responses: unsupported structured output type %q", request.StructuredOutput.Type)
		}
		params.Text.Format = format
	}
	if len(plan.params) > 0 {
		params.Tools = plan.params
	}
	// The final SDK options override any forced choice on a disabled call.
	if modelrequest.ToolsDisabled(ctx) {
		return params, nil
	}
	if err := applyToolChoice(&params, m.extraFields); err != nil {
		return responses.ResponseNewParams{}, err
	}
	if err := applyToolChoice(&params, request.ExtraFields); err != nil {
		return responses.ResponseNewParams{}, err
	}
	return params, nil
}

func validateExtraFields(fields map[string]any) error {
	for key := range fields {
		// The exact key is parsed into the typed include list. A trimmed,
		// nested, indexed, or escaped variant is not that key.
		if key == extraFieldInclude {
			continue
		}
		path := strings.TrimSpace(key)
		// sjson treats a leading colon as a path modifier and backslashes as
		// escape characters. Reject those forms instead of trying to infer the
		// root with ordinary string splitting; they can otherwise alias managed
		// fields such as "input".
		if strings.HasPrefix(path, ":") || strings.Contains(path, "\\") {
			return fmt.Errorf("openai/responses: extra field %q uses unsupported sjson path syntax", key)
		}
		root := path
		if i := strings.IndexAny(root, ".["); i >= 0 {
			root = root[:i]
		}
		switch root {
		case extraFieldToolChoice:
			if _, ok := fields[extraFieldToolChoice]; ok && key != extraFieldToolChoice {
				return fmt.Errorf("openai/responses: cannot combine tool_choice with %q in the same extra fields", key)
			}
		case "model", "input", "stream", "store", "include", "tools",
			"previous_response_id", "conversation", "background":
			return fmt.Errorf("openai/responses: extra field %q cannot override managed request state", key)
		}
	}
	return nil
}

// mergeIncludes returns the include list sent on the wire. The required
// encrypted-reasoning item is first, then model-level names, then
// request-level names. Duplicates keep the earliest occurrence. Nil and empty
// additions contribute nothing. Caller-owned maps and arrays are not modified.
func mergeIncludes(modelFields, requestFields map[string]any) ([]responses.ResponseIncludable, error) {
	names := []string{string(responses.ResponseIncludableReasoningEncryptedContent)}
	seen := map[string]struct{}{names[0]: {}}
	for _, fields := range []map[string]any{modelFields, requestFields} {
		extra, err := extraIncludeNames(fields)
		if err != nil {
			return nil, err
		}
		for _, name := range extra {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	include := make([]responses.ResponseIncludable, len(names))
	for i, name := range names {
		include[i] = responses.ResponseIncludable(name)
	}
	return include, nil
}

func extraIncludeNames(fields map[string]any) ([]string, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	raw, ok := fields[extraFieldInclude]
	if !ok || raw == nil {
		return nil, nil
	}
	return parseIncludeNames(raw)
}

// parseIncludeNames accepts a JSON string array represented as []string,
// []any containing strings, or any other slice or array whose elements are
// strings. It copies the names and does not retain or modify raw.
func parseIncludeNames(raw any) ([]string, error) {
	value := reflect.ValueOf(raw)
	if !value.IsValid() {
		return nil, nil
	}
	switch value.Kind() {
	case reflect.Slice, reflect.Array:
	default:
		return nil, fmt.Errorf("openai/responses: include must be an array of nonempty strings")
	}
	if value.Kind() == reflect.Slice && value.Type().Elem().Kind() == reflect.Uint8 {
		return nil, fmt.Errorf("openai/responses: include must be an array of nonempty strings")
	}
	names := make([]string, 0, value.Len())
	for i := 0; i < value.Len(); i++ {
		elem := value.Index(i)
		if elem.Kind() == reflect.Interface {
			if elem.IsNil() {
				return nil, fmt.Errorf("openai/responses: include[%d] must be a nonempty string", i)
			}
			elem = elem.Elem()
		}
		if !elem.IsValid() || elem.Kind() != reflect.String || elem.String() == "" {
			return nil, fmt.Errorf("openai/responses: include[%d] must be a nonempty string", i)
		}
		names = append(names, elem.String())
	}
	return names, nil
}

func applyToolChoice(params *responses.ResponseNewParams, fields map[string]any) error {
	if params == nil || fields == nil {
		return nil
	}
	raw, ok := fields[extraFieldToolChoice]
	if !ok {
		return nil
	}
	switch value := raw.(type) {
	case string:
		mode := responses.ToolChoiceOptions(strings.TrimSpace(value))
		if mode == "" {
			return fmt.Errorf("openai/responses: tool_choice cannot be empty")
		}
		params.ToolChoice = responses.ResponseNewParamsToolChoiceUnion{
			OfToolChoiceMode: openai.Opt(mode),
		}
	case map[string]any:
		typ, _ := value["type"].(string)
		if typ == "web_search" && len(value) == 1 {
			params.ToolChoice = responses.ResponseNewParamsToolChoiceUnion{
				OfHostedTool: &responses.ToolChoiceTypesParam{Type: "web_search"},
			}
			return nil
		}
		if typ == "allowed_tools" {
			allowed, err := allowedToolsParam(value)
			if err != nil {
				return err
			}
			params.ToolChoice = responses.ResponseNewParamsToolChoiceUnion{OfAllowedTools: allowed}
			return nil
		}
		name, _ := value["name"].(string)
		if (typ == "" || typ == functionToolType) && strings.TrimSpace(name) != "" {
			params.ToolChoice = responses.ResponseNewParamsToolChoiceUnion{
				OfFunctionTool: &responses.ToolChoiceFunctionParam{Name: name},
			}
			return nil
		}
		return fmt.Errorf("openai/responses: unsupported tool_choice object")
	default:
		return fmt.Errorf("openai/responses: unsupported tool_choice value %T", raw)
	}
	return nil
}

// allowedToolsParam accepts both Go object slices and the []any form produced
// by JSON request clones. References select tools without changing declarations.
func allowedToolsParam(choice map[string]any) (*responses.ToolChoiceAllowedParam, error) {
	rawMode, _ := choice["mode"].(string)
	mode := responses.ToolChoiceAllowedMode(rawMode)
	if mode != responses.ToolChoiceAllowedModeAuto && mode != responses.ToolChoiceAllowedModeRequired {
		return nil, fmt.Errorf("openai/responses: tool_choice.mode must be auto or required for allowed_tools")
	}
	var refs []map[string]any
	switch tools := choice["tools"].(type) {
	case []map[string]any:
		refs = tools
	case []any:
		refs = make([]map[string]any, len(tools))
		for i, item := range tools {
			refs[i], _ = item.(map[string]any)
		}
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("openai/responses: tool_choice.tools must be a nonempty array of objects")
	}
	for i, ref := range refs {
		if ref == nil {
			return nil, fmt.Errorf("openai/responses: tool_choice.tools[%d] must be an object", i)
		}
		typ, _ := ref["type"].(string)
		if strings.TrimSpace(typ) == "" {
			return nil, fmt.Errorf("openai/responses: tool_choice.tools[%d].type must be a nonempty string", i)
		}
		if typ == functionToolType {
			name, _ := ref["name"].(string)
			if strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("openai/responses: tool_choice.tools[%d].name must be a nonempty string for function tools", i)
			}
		}
	}
	return &responses.ToolChoiceAllowedParam{Mode: mode, Tools: refs}, nil
}

func (m *Model) convertInput(messages []model.Message, calls *callTracker) (responses.ResponseInputParam, error) {
	calls.sources = &videoSources{}
	items := make(responses.ResponseInputParam, 0, len(messages)*2)
	for messageIndex := 0; messageIndex < len(messages); {
		msg := messages[messageIndex]
		if msg.Role == model.RoleTool {
			end := messageIndex + 1
			for end < len(messages) && messages[end].Role == model.RoleTool {
				end++
			}
			batch, err := m.toolInputs(messages[messageIndex:end], messageIndex, calls)
			if err != nil {
				return nil, err
			}
			items = append(items, batch...)
			messageIndex = end
			continue
		}
		if msg.ProviderData != nil {
			converted, err := m.convertProviderDataMessage(msg, messageIndex, calls)
			if err != nil {
				return nil, err
			}
			items = append(items, converted...)
			messageIndex++
			continue
		}

		switch msg.Role {
		case model.RoleAssistant:
			converted, err := convertAssistantMessage(msg, calls)
			if err != nil {
				return nil, fmt.Errorf("openai/responses: assistant message %d: %w", messageIndex, err)
			}
			items = append(items, converted...)
		case model.RoleSystem, model.RoleUser:
			if err := calls.sources.collect(msg); err != nil {
				return nil, fmt.Errorf("openai/responses: message %d: %w", messageIndex, err)
			}
			item, _, err := calls.messageInputItem(msg)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		default:
			return nil, fmt.Errorf("openai/responses: unsupported message role %q at message %d", msg.Role, messageIndex)
		}
		messageIndex++
	}
	for callID := range calls.called {
		if _, ok := calls.completed[callID]; !ok {
			return nil, fmt.Errorf("openai/responses: function call %q has no tool result", callID)
		}
	}
	if err := calls.checkActionResults(true); err != nil {
		return nil, fmt.Errorf("openai/responses: %w", err)
	}
	if calls.sources.execution != "" && calls.inlineBytes >= maxInlineMediaBytes {
		return nil, fmt.Errorf("openai/responses: inline image and audio data must total less than %d bytes per video request (got %d)", maxInlineMediaBytes, calls.inlineBytes)
	}
	return items, nil
}

func (m *Model) convertProviderDataMessage(msg model.Message, messageIndex int, calls *callTracker) (responses.ResponseInputParam, error) {
	var items responses.ResponseInputParam
	info := model.Info{Name: msg.ProviderData.Model, ProviderDataProtocol: responseProvider}
	if err := providerdata.ValidateMessage(msg, info); err != nil {
		return nil, fmt.Errorf("openai/responses: invalid provider data at message %d: %w", messageIndex, err)
	}
	native, err := readOutputItems(msg.ProviderData.Payload)
	if err != nil {
		return nil, fmt.Errorf("openai/responses: invalid provider data items at message %d: %w", messageIndex, err)
	}
	omit := m.crossModelReasoningPolicy == CrossModelReasoningPolicyOmitEncryptedContent && msg.ProviderData.Model != m.name
	if msg.Role == model.RoleTool && !isClientActionResult(native, msg.ToolID) {
		return nil, fmt.Errorf("openai/responses: tool message %d may only record the client tool_search_output or video result for call_id %q", messageIndex, msg.ToolID)
	}
	for _, item := range native {
		if err := calls.track(item, msg.Role, msg.ProviderData.Model); err != nil {
			return nil, fmt.Errorf("openai/responses: message %d: %w", messageIndex, err)
		}
	}
	if err := calls.checkActionResults(false); err != nil {
		return nil, fmt.Errorf("openai/responses: message %d: %w", messageIndex, err)
	}
	// Decide whether to replay a hosted read only after matching all its
	// results. The original ProviderData remains intact in the session.
	for _, item := range native {
		rawItem := item.Raw
		if (item.IsVideoCall() || item.IsVideoOutput()) && calls.actions[item.CallID].omitReplay {
			continue
		}
		calls.inlineBytes += item.InlineMediaBytes
		if omit && item.Type == outputTypeReasoning {
			// Preserve unknown fields and numeric precision without changing history.
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(rawItem, &fields); err != nil {
				return nil, fmt.Errorf("openai/responses: decode reasoning item: %w", err)
			}
			delete(fields, "encrypted_content")
			rawItem, err = json.Marshal(fields)
			if err != nil {
				return nil, fmt.Errorf("openai/responses: encode reasoning item: %w", err)
			}
		}
		// Preserve provider fields and numeric precision without requiring the
		// input union in this SDK version to recognize the output type.
		items = append(items, param.Override[responses.ResponseInputItemUnionParam](rawItem))
	}
	return items, nil
}

func convertAssistantMessage(msg model.Message, calls *callTracker) (responses.ResponseInputParam, error) {
	var items responses.ResponseInputParam
	// Legacy reasoning has no native Responses representation.
	if len(msg.ContentParts) > 0 || msg.Content != "" {
		item, hasContent, err := calls.messageInputItem(msg)
		if err != nil {
			return nil, err
		}
		if hasContent || len(msg.ToolCalls) == 0 {
			items = append(items, item)
		}
	}
	for _, call := range msg.ToolCalls {
		// Chat history may omit arguments for a completed no-argument call.
		if len(bytes.TrimSpace(call.Function.Arguments)) == 0 {
			call.Function.Arguments = []byte("{}")
		}
		if err := validateLegacyToolCall(call); err != nil {
			return nil, err
		}
		if err := calls.track(nativeItem{Type: outputTypeFunctionCall, CallID: call.ID}, model.RoleAssistant, ""); err != nil {
			return nil, err
		}
		items = append(items, responses.ResponseInputItemParamOfFunctionCall(
			string(call.Function.Arguments), call.ID, call.Function.Name,
		))
	}
	return items, nil
}

func validateLegacyToolCall(call model.ToolCall) error {
	if strings.TrimSpace(call.ID) == "" {
		return fmt.Errorf("function call has an empty call_id")
	}
	if strings.TrimSpace(call.Function.Name) == "" {
		return fmt.Errorf("function call %q has an empty name", call.ID)
	}
	if !responseshistory.ValidArguments(call.Function.Arguments) {
		return fmt.Errorf("function call %q has invalid JSON arguments", call.ID)
	}
	return nil
}

// callTracker pairs calls with their results across replayed history and
// within one model output.
type callTracker struct {
	sources     *videoSources
	inlineBytes int64
	called      map[string]int
	completed   map[string]struct{}
	actions     map[string]*trackedAction
	actionOrder []string
}

func newCallTracker() *callTracker {
	return &callTracker{
		called:    make(map[string]int),
		completed: make(map[string]struct{}),
		actions:   make(map[string]*trackedAction),
	}
}

// track records item from a message with role. Model output records are
// assistant messages. Client action results are tool messages.
func (t *callTracker) track(item nativeItem, role model.Role, producer string) error {
	switch item.Type {
	case outputTypeFunctionCall:
		callID := item.CallID
		if strings.TrimSpace(callID) == "" {
			return fmt.Errorf("function call has an empty call_id")
		}
		if _, ok := t.called[callID]; ok || t.actions[callID] != nil {
			return fmt.Errorf("duplicate function call call_id %q", callID)
		}
		t.called[callID] = len(t.called) + len(t.actions)
	case "function_call_output":
		callID := item.CallID
		if strings.TrimSpace(callID) == "" {
			return fmt.Errorf("function_call_output has an empty call_id")
		}
		if _, ok := t.called[callID]; !ok {
			return fmt.Errorf("function_call_output %q has no preceding function call", callID)
		}
		if _, ok := t.completed[callID]; ok {
			return fmt.Errorf("duplicate function_call_output for call_id %q", callID)
		}
		t.completed[callID] = struct{}{}
	case outputTypeToolSearchCall, responseshistory.VideoMetadataCall, responseshistory.VideoReadCall:
		return t.trackAction(item, role, producer)
	case outputTypeToolSearchOutput, responseshistory.VideoMetadataOutput, responseshistory.VideoReadOutput:
		return t.trackResult(item, role, producer)
	}
	return nil
}

func roleToEasyInput(role model.Role) responses.EasyInputMessageRole {
	switch role {
	case model.RoleSystem:
		return responses.EasyInputMessageRoleSystem
	case model.RoleAssistant:
		return responses.EasyInputMessageRoleAssistant
	default:
		return responses.EasyInputMessageRoleUser
	}
}

func (t *callTracker) messageInputItem(msg model.Message) (responses.ResponseInputItemUnionParam, bool, error) {
	parts, err := t.convertContentParts(msg)
	if err != nil {
		return responses.ResponseInputItemUnionParam{}, false, err
	}
	item := responses.ResponseInputItemParamOfMessage(parts, roleToEasyInput(msg.Role))
	item.OfMessage.Type = responses.EasyInputMessageTypeMessage
	return item, len(parts) > 0, nil
}

func (t *callTracker) convertContentParts(msg model.Message) (responses.ResponseInputMessageContentListParam, error) {
	// Image and file parts are input-only. Keep their text siblings in the same input schema.
	outputText := msg.Role == model.RoleAssistant && !slices.ContainsFunc(msg.ContentParts, func(p model.ContentPart) bool {
		return p.Type == model.ContentTypeImage || p.Type == model.ContentTypeFile
	})
	parts := make(responses.ResponseInputMessageContentListParam, 0, len(msg.ContentParts)+1)
	if msg.Content != "" || len(msg.ContentParts) == 0 {
		parts = append(parts, messageTextPart(outputText, msg.Content))
	}
	for _, part := range msg.ContentParts {
		if (part.Type == model.ContentTypeAudio || part.Type == model.ContentTypeVideo) && msg.Role != model.RoleUser {
			return nil, fmt.Errorf("openai/responses: %s input is not supported for role %q", part.Type, msg.Role)
		}
		converted, err := t.convertContentPart(outputText, part)
		if err != nil {
			return nil, err
		}
		if converted != nil {
			parts = append(parts, *converted)
		}
	}
	return parts, nil
}

func messageTextPart(outputText bool, text string) responses.ResponseInputContentUnionParam {
	if outputText {
		// The SDK input-content union has no output_text variant. Replay generic
		// assistant text without inventing a provider message ID or status.
		return param.Override[responses.ResponseInputContentUnionParam](responses.ResponseOutputTextParam{
			Text:        text,
			Annotations: []responses.ResponseOutputTextAnnotationUnionParam{},
		})
	}
	return responses.ResponseInputContentParamOfInputText(text)
}

func (t *callTracker) convertContentPart(outputText bool, part model.ContentPart) (*responses.ResponseInputContentUnionParam, error) {
	switch part.Type {
	case model.ContentTypeText:
		if part.Text == nil {
			return nil, nil
		}
		p := messageTextPart(outputText, *part.Text)
		return &p, nil
	case model.ContentTypeImage:
		p, err := t.convertImagePart(part.Image)
		if err != nil {
			return nil, err
		}
		return &p, nil
	case model.ContentTypeFile:
		p, err := convertFilePart(part.File)
		if err != nil {
			return nil, err
		}
		return &p, nil
	case model.ContentTypeAudio:
		audio, err := audioPart(part.Audio)
		if err != nil {
			return nil, err
		}
		t.inlineBytes += int64(len(audio.AudioURL))
		p := param.Override[responses.ResponseInputContentUnionParam](audio)
		return &p, nil
	case model.ContentTypeVideo:
		ref, err := videoPart(part.Video)
		if err != nil {
			return nil, fmt.Errorf("openai/responses: %w", err)
		}
		p := param.Override[responses.ResponseInputContentUnionParam](ref)
		return &p, nil
	default:
		if part.Type == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("openai/responses: unsupported content part type %q", part.Type)
	}
}

func (t *callTracker) convertImagePart(image *model.Image) (responses.ResponseInputContentUnionParam, error) {
	if image == nil {
		return responses.ResponseInputContentUnionParam{}, fmt.Errorf("openai/responses: image content part is empty")
	}
	url := imageToURLOrBase64(image)
	if url == "" {
		return responses.ResponseInputContentUnionParam{}, fmt.Errorf("openai/responses: image content part has no url or data")
	}
	detail := responses.ResponseInputImageDetailAuto
	switch strings.ToLower(strings.TrimSpace(image.Detail)) {
	case "low":
		detail = responses.ResponseInputImageDetailLow
	case "high":
		detail = responses.ResponseInputImageDetailHigh
	case "original":
		detail = responses.ResponseInputImageDetailOriginal
	}
	p := responses.ResponseInputContentParamOfInputImage(detail)
	if len(url) >= 5 && strings.EqualFold(url[:5], "data:") {
		t.inlineBytes += int64(len(url))
	}
	p.OfInputImage.ImageURL = openai.String(url)
	return p, nil
}

func convertFilePart(file *model.File) (responses.ResponseInputContentUnionParam, error) {
	if file == nil {
		return responses.ResponseInputContentUnionParam{}, fmt.Errorf("openai/responses: file content part is empty")
	}
	p := responses.ResponseInputFileParam{}
	if strings.TrimSpace(file.FileID) != "" {
		p.FileID = openai.String(file.FileID)
	}
	if strings.TrimSpace(file.URL) != "" {
		p.FileURL = openai.String(file.URL)
	}
	if strings.TrimSpace(file.Name) != "" {
		p.Filename = openai.String(file.Name)
	}
	if len(file.Data) > 0 {
		mime := strings.TrimSpace(file.MimeType)
		if mime == "" {
			mime = "application/octet-stream"
		}
		p.FileData = openai.String("data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(file.Data))
	}
	if strings.TrimSpace(file.FileID) == "" && strings.TrimSpace(file.URL) == "" && len(file.Data) == 0 {
		return responses.ResponseInputContentUnionParam{}, fmt.Errorf("openai/responses: file content part has no file_id, url, or data")
	}
	return responses.ResponseInputContentUnionParam{OfInputFile: &p}, nil
}

func imageToURLOrBase64(image *model.Image) string {
	if image == nil {
		return ""
	}
	if strings.TrimSpace(image.URL) != "" {
		return image.URL
	}
	if len(image.Data) == 0 {
		return ""
	}
	format := strings.TrimSpace(image.Format)
	if format == "" {
		format = "png"
	}
	if strings.HasPrefix(format, "image/") {
		return "data:" + format + ";base64," + base64.StdEncoding.EncodeToString(image.Data)
	}
	return "data:image/" + format + ";base64," + base64.StdEncoding.EncodeToString(image.Data)
}

// convertToolOutput keeps text-only results as strings. Only typed media
// parts can attach content. Tool text, including JSON, is never parsed.
func (t *callTracker) convertToolOutput(
	msg model.Message, attachments *model.Message,
) (responses.ResponseInputItemFunctionCallOutputOutputUnionParam, error) {
	var output responses.ResponseInputItemFunctionCallOutputOutputUnionParam
	hasMedia := slices.ContainsFunc(msg.ContentParts, func(part model.ContentPart) bool {
		return part.Type == model.ContentTypeImage || part.Type == model.ContentTypeAudio || part.Type == model.ContentTypeVideo
	})
	if !hasMedia {
		text, err := messageText(msg)
		if err != nil {
			return output, err
		}
		output.OfString = openai.String(text)
		return output, nil
	}

	var videoIDs []string
	parts := make(responses.ResponseFunctionCallOutputItemListParam, 0, len(msg.ContentParts)+1)
	if msg.Content != "" {
		parts = append(parts, responses.ResponseFunctionCallOutputItemParamOfInputText(msg.Content))
	}
	for _, part := range msg.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text != nil {
				parts = append(parts, responses.ResponseFunctionCallOutputItemParamOfInputText(*part.Text))
			}
		case model.ContentTypeVideo:
			// References travel separately after the batch. Keep the IDs on
			// every producing call, even for assets already in the request.
			fresh, err := t.sources.add(part, model.RoleTool)
			if err != nil {
				return output, err
			}
			videoIDs = append(videoIDs, part.Video.AssetID)
			if fresh {
				attachments.ContentParts = append(attachments.ContentParts, part)
			}
		case model.ContentTypeAudio:
			audio, err := audioPart(part.Audio)
			if err != nil {
				return output, err
			}
			t.inlineBytes += int64(len(audio.AudioURL))
			parts = append(parts, param.Override[responses.ResponseFunctionCallOutputItemUnionParam](audio))
		case model.ContentTypeImage:
			image, err := t.convertImagePart(part.Image)
			if err != nil {
				return output, err
			}
			parts = append(parts, responses.ResponseFunctionCallOutputItemUnionParam{
				OfInputImage: &responses.ResponseInputImageContentParam{
					ImageURL: image.OfInputImage.ImageURL,
					Detail:   responses.ResponseInputImageContentDetail(image.OfInputImage.Detail),
				},
			})
		case "":
		default:
			return output, fmt.Errorf("tool messages only support text, image, audio and video content, got %s", part.Type)
		}
	}
	if len(videoIDs) > 0 {
		ids, _ := json.Marshal(map[string][]string{"video_ids": videoIDs})
		if len(parts) == 0 {
			output.OfString = openai.String(string(ids))
			return output, nil
		}
		parts = append(parts, responses.ResponseFunctionCallOutputItemParamOfInputText(string(ids)))
	}
	output.OfResponseFunctionCallOutputItemArray = parts
	return output, nil
}

func messageText(msg model.Message) (string, error) {
	var b strings.Builder
	b.WriteString(msg.Content)
	for _, part := range msg.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text != nil {
				b.WriteString(*part.Text)
			}
		case "":
		default:
			return "", fmt.Errorf("tool messages only support text content, got %s", part.Type)
		}
	}
	return b.String(), nil
}

func (p *toolPlan) addFunctions(tools map[string]tool.Tool) error {
	p.params = slices.Grow(p.params, len(tools))
	for _, key := range sortedToolKeys(tools) {
		decl := toolDeclaration(tools[key])
		if decl == nil {
			continue
		}
		fn, err := functionToolParam(decl)
		if err != nil {
			return err
		}
		p.addTool(responses.ToolUnionParam{OfFunction: &fn}, executionClient)
	}
	return nil
}

func toolDeclaration(t tool.Tool) *tool.Declaration {
	if isNilTool(t) {
		return nil
	}
	return t.Declaration()
}

func functionToolParam(decl *tool.Declaration) (responses.FunctionToolParam, error) {
	parameters, err := functionParameters(decl)
	if err != nil {
		return responses.FunctionToolParam{}, err
	}
	fn := responses.FunctionToolParam{
		Name:       decl.Name,
		Parameters: parameters,
		Strict:     openai.Bool(false),
	}
	if decl.Description != "" {
		fn.Description = openai.String(decl.Description)
	}
	return fn, nil
}

// functionParameters returns the JSON schema sent for a function tool.
func functionParameters(decl *tool.Declaration) (map[string]any, error) {
	parameters := map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}
	if decl.InputSchema == nil {
		return parameters, nil
	}
	schemaBytes, err := json.Marshal(decl.InputSchema)
	if err != nil {
		return nil, fmt.Errorf("openai/responses: marshal schema for tool %q: %w", decl.Name, err)
	}
	if err := json.Unmarshal(schemaBytes, &parameters); err != nil {
		return nil, fmt.Errorf("openai/responses: decode schema for tool %q: %w", decl.Name, err)
	}
	if typ, ok := parameters["type"].(string); ok && typ == "object" {
		if props, exists := parameters["properties"]; !exists || props == nil {
			parameters["properties"] = map[string]any{}
		}
	}
	return parameters, nil
}

func convertStructuredOutput(out *model.StructuredOutput) (responses.ResponseFormatTextConfigUnionParam, bool) {
	if out == nil || out.Type != model.StructuredOutputJSONSchema || out.JSONSchema == nil {
		return responses.ResponseFormatTextConfigUnionParam{}, false
	}
	js := out.JSONSchema
	format := &responses.ResponseFormatTextJSONSchemaConfigParam{
		Name:   js.Name,
		Schema: js.Schema,
		Strict: openai.Bool(js.Strict),
	}
	if js.Description != "" {
		format.Description = openai.String(js.Description)
	}
	if format.Name == "" {
		format.Name = "structured_output"
	}
	if format.Schema == nil {
		format.Schema = map[string]any{}
	}
	return responses.ResponseFormatTextConfigUnionParam{OfJSONSchema: format}, true
}

func projectResponse(resp *responses.Response, modelName string) (*model.Response, error) {
	return projectRequestResponse(resp, modelName, nil)
}

// projectRequestResponse projects a completed response to the request that
// tools describes. A response that delegates client actions is not
// Done: the caller completes them through CompleteProviderActions.
func projectRequestResponse(resp *responses.Response, modelName string, tools *toolPlan) (*model.Response, error) {
	if resp == nil {
		return nil, fmt.Errorf("openai/responses: response is nil")
	}
	if resp.Status != responses.ResponseStatusCompleted {
		return nil, fmt.Errorf("openai/responses: response status %q is not completed", resp.Status)
	}
	projected, payload, err := projectOutput(resp.Output, tools)
	if err != nil {
		return nil, err
	}
	message := model.Message{
		Role:             model.RoleAssistant,
		Content:          projected.text,
		ReasoningContent: projected.reasoning,
		ToolCalls:        projected.toolCalls,
	}
	if len(resp.Output) > 0 {
		message.ProviderData = &model.ProviderData{
			Protocol: responseProvider,
			Model:    modelName,
			Payload:  payload,
		}
	}
	done := !projected.pendingAction
	return &model.Response{
		ID:        resp.ID,
		Object:    model.ObjectTypeChatCompletion,
		Created:   createdUnix(resp),
		Model:     firstNonEmpty(modelName, string(resp.Model)),
		Timestamp: time.Now(),
		Done:      done,
		Choices: []model.Choice{{
			Index:        0,
			Message:      message,
			FinishReason: providerdata.ProjectedFinishReason(done, message.ToolCalls),
		}},
		Usage: mapUsage(resp),
	}, nil
}

type projectedOutput struct {
	text      string
	reasoning string
	toolCalls []model.ToolCall
	// pendingAction reports a client action that the caller must
	// answer before the next model step.
	pendingAction bool
}

// projectOutput projects native output items. tools maps namespaced function
// calls back to request tools; without it, such calls cannot be projected.
func projectOutput(output []responses.ResponseOutputItemUnion, tools *toolPlan) (projectedOutput, json.RawMessage, error) {
	var out projectedOutput
	items := make([]json.RawMessage, 0, len(output))
	var text strings.Builder
	var reasoning strings.Builder
	calls := newCallTracker()
	if tools != nil {
		calls.sources = tools.videos
	}
	for index, item := range output {
		raw := item.RawJSON()
		if raw == "" {
			encoded, err := json.Marshal(item)
			if err != nil {
				return out, nil, fmt.Errorf("openai/responses: marshal output item %d: %w", index, err)
			}
			raw = string(encoded)
		}
		encoded := json.RawMessage(raw)
		native, err := readOutputItem(encoded)
		if err != nil {
			return out, nil, fmt.Errorf("openai/responses: output item %d: %w", index, err)
		}
		if err := calls.track(native, model.RoleAssistant, ""); err != nil {
			return out, nil, fmt.Errorf("openai/responses: output item %d: %w", index, err)
		}
		// Keep the provider's output unchanged in the session. An omitted
		// video execution mode is filled in on the replay copy only.
		items = append(items, encoded)
		switch native.Type {
		case outputTypeMessage:
			for _, content := range native.Content {
				switch content.Type {
				case contentTypeOutputText:
					text.WriteString(content.Text)
				case contentTypeRefusal:
					text.WriteString(content.Refusal)
				}
			}
		case outputTypeFunctionCall:
			name, err := tools.functionName(native.Namespace, native.Name)
			if err != nil {
				return out, nil, fmt.Errorf("openai/responses: output item %d: %w", index, err)
			}
			arguments, _ := native.FunctionArguments()
			idx := len(out.toolCalls)
			call := model.ToolCall{
				Type:  functionToolType,
				ID:    native.CallID,
				Index: intPtr(idx),
				Function: model.FunctionDefinitionParam{
					Name:      name,
					Arguments: []byte(arguments),
				},
			}
			out.toolCalls = append(out.toolCalls, call)
		case outputTypeToolSearchCall, responseshistory.VideoMetadataCall, responseshistory.VideoReadCall:
			if native.Execution == executionClient {
				out.pendingAction = true
			}
		case outputTypeReasoning:
			for _, part := range native.Summary {
				reasoning.WriteString(part.Text)
			}
		}
	}
	if err := calls.checkActionResults(false); err != nil {
		return out, nil, fmt.Errorf("openai/responses: %w", err)
	}
	out.text = text.String()
	out.reasoning = reasoning.String()
	payload, err := json.Marshal(items)
	if err != nil {
		return out, nil, fmt.Errorf("openai/responses: marshal native output items: %w", err)
	}
	return out, payload, nil
}

const (
	extraFieldCacheReadTokens          = "cache_read_tokens"           // #nosec G101 - JSON field name, not a credential.
	extraFieldCacheCreationTokens      = "cache_creation_tokens"       // #nosec G101 - JSON field name, not a credential.
	extraFieldCacheWriteTokens         = "cache_write_tokens"          // #nosec G101 - JSON field name, not a credential.
	extraFieldCacheCreationInputTokens = "cache_creation_input_tokens" // #nosec G101 - JSON field name, not a credential.
)

// cacheWriteFieldPrecedence is the alias order used to resolve the prompt
// cache write count when the native InputTokensDetails.CacheWriteTokens field
// is absent. It matches model/openai Chat Completions and applies to both
// input_tokens_details and top-level usage.
var cacheWriteFieldPrecedence = []string{
	extraFieldCacheWriteTokens,
	extraFieldCacheCreationTokens,
	extraFieldCacheCreationInputTokens,
}

func mapUsage(resp *responses.Response) *model.Usage {
	if resp == nil {
		return nil
	}
	u := resp.Usage
	cacheRead, cacheCreation := responseUsageCacheTokens(u)
	if u.InputTokens == 0 &&
		u.OutputTokens == 0 &&
		u.TotalTokens == 0 &&
		u.InputTokensDetails.CachedTokens == 0 &&
		cacheRead == 0 &&
		cacheCreation == 0 &&
		u.OutputTokensDetails.ReasoningTokens == 0 {
		return nil
	}
	usage := &model.Usage{
		PromptTokens:     int(u.InputTokens),
		CompletionTokens: int(u.OutputTokens),
		TotalTokens:      int(u.TotalTokens),
		PromptTokensDetails: model.PromptTokensDetails{
			CachedTokens:        int(u.InputTokensDetails.CachedTokens),
			CacheCreationTokens: cacheCreation,
			CacheReadTokens:     cacheRead,
		},
		CompletionTokensDetails: model.CompletionTokensDetails{
			ReasoningTokens: int(u.OutputTokensDetails.ReasoningTokens),
		},
	}
	// Responses API input_tokens include cached and cache-write tokens.
	if usage.PromptTokensDetails != (model.PromptTokensDetails{}) {
		usage.PromptCacheAccounting = model.PromptCacheAccountingInclusive
	}
	return usage
}

func responseUsageCacheTokens(u responses.ResponseUsage) (cacheRead, cacheCreation int) {
	detailFields := u.InputTokensDetails.JSON.ExtraFields
	usageFields := u.JSON.ExtraFields
	cacheRead = extraTokenCount(detailFields[extraFieldCacheReadTokens])
	if u.InputTokensDetails.CacheWriteTokens > 0 {
		cacheCreation = int(u.InputTokensDetails.CacheWriteTokens)
		return cacheRead, cacheCreation
	}
	cacheCreation = firstPositiveExtraTokenCount(detailFields, cacheWriteFieldPrecedence...)
	if cacheCreation == 0 && len(usageFields) > 0 {
		cacheCreation = firstPositiveExtraTokenCount(usageFields, cacheWriteFieldPrecedence...)
	}
	return cacheRead, cacheCreation
}

func firstPositiveExtraTokenCount(fields map[string]respjson.Field, keys ...string) int {
	if len(fields) == 0 {
		return 0
	}
	for _, key := range keys {
		if count := extraTokenCount(fields[key]); count > 0 {
			return count
		}
	}
	return 0
}

func extraTokenCount(field respjson.Field) int {
	raw := field.Raw()
	if raw == "" {
		return 0
	}
	count, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || count < 0 {
		return 0
	}
	return count
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func intPtr(i int) *int { return &i }

func createdUnix(resp *responses.Response) int64 {
	if resp == nil {
		return time.Now().Unix()
	}
	return int64(resp.CreatedAt)
}
