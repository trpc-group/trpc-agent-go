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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
)

type builtinTools = modelrequest.RequestTools

// Model implements model.Model using the official OpenAI Responses API.
// It supports concurrent requests.
type Model struct {
	builtinTools
	client                    openai.Client
	name                      string
	store                     bool
	crossModelReasoningPolicy CrossModelReasoningPolicy
	channelBufferSize         int
	extraFields               map[string]any
	hostedTools               hostedTools
	toolSearch                toolSearchConfig
	videoReader               video.Reader
}

// New creates a Responses API adapter with client-managed history and
// store=false by default. It reads OPENAI_API_KEY when WithAPIKey is omitted.
func New(name string, opts ...Option) *Model {
	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}
	var clientOpts []option.RequestOption
	if o.apiKey != "" {
		clientOpts = append(clientOpts, option.WithAPIKey(o.apiKey))
	}
	if o.baseURL != "" {
		clientOpts = append(clientOpts, option.WithBaseURL(o.baseURL))
	}
	clientOpts = append(clientOpts, option.WithHTTPClient(
		model.DefaultNewHTTPClient(o.httpClientOptions...),
	))
	clientOpts = append(clientOpts, o.openaiOptions...)
	return &Model{
		builtinTools:              o.builtinTools(),
		client:                    openai.NewClient(clientOpts...),
		name:                      name,
		store:                     o.store,
		crossModelReasoningPolicy: o.crossModelReasoningPolicy,
		channelBufferSize:         o.channelBufferSize,
		extraFields:               o.extraFields,
		hostedTools:               o.hostedTools,
		toolSearch:                o.toolSearch,
		videoReader:               o.videoReader,
	}
}

// Info implements model.Model.
func (m *Model) Info() model.Info {
	return model.Info{Name: m.name, ProviderDataProtocol: responseProvider}
}

// PreservesToolsWhenDisabled tells the flow to keep tool declarations during
// call-limit finalization. The adapter disables calls with tool_choice=none.
func (m *Model) PreservesToolsWhenDisabled() bool {
	return true
}

// SupportsProviderHistory reports whether the adapter can replay native
// history produced using protocol. The target service determines whether it
// can use the replayed data.
func (m *Model) SupportsProviderHistory(protocol string) bool {
	return protocol == responseProvider
}

// ProjectProviderData rebuilds display fields and tool calls from a completed
// native output array. It implements model.ProviderDataProjector without
// modifying the payload or making an API request. A function call inside a
// tool namespace returns an error because mapping it to a request tool needs
// the request that produced it.
func (m *Model) ProjectProviderData(data *model.ProviderData) (model.Message, error) {
	return m.ProjectProviderDataWithRequest(nil, data)
}

// ProjectProviderDataWithRequest implements model.ProviderDataRequestProjector.
// It rebuilds display fields and resolves namespaced functions against request
// tools. A nil request cannot resolve namespaced calls. History recovery may
// call this before request messages are assembled, so projection alone does
// not validate video references or authorize media access.
func (m *Model) ProjectProviderDataWithRequest(request *model.Request, data *model.ProviderData) (model.Message, error) {
	message := model.Message{Role: model.RoleAssistant, ProviderData: data}
	if data == nil {
		return message, errors.New("openai/responses: provider data is nil")
	}
	if err := providerdata.ValidateMessage(message, m.Info()); err != nil {
		return model.Message{}, err
	}
	var items []responses.ResponseOutputItemUnion
	if err := json.Unmarshal(data.Payload, &items); err != nil {
		return model.Message{}, fmt.Errorf("openai/responses: decode provider data output: %w", err)
	}
	if items == nil {
		return model.Message{}, errors.New("openai/responses: provider data payload must be an item array")
	}
	projected, _, err := projectOutput(items, projectionToolPlan(request))
	if err != nil {
		return model.Message{}, err
	}
	message.Content = projected.text
	message.ReasoningContent = projected.reasoning
	message.ToolCalls = projected.toolCalls
	return message, nil
}

// GenerateContent implements model.Model.
// The caller must keep draining the channel or cancel ctx, and must not mutate
// request until the channel closes. Only completed responses contain tool calls.
func (m *Model) GenerateContent(
	ctx context.Context,
	request *model.Request,
) (<-chan *model.Response, error) {
	switch m.crossModelReasoningPolicy {
	case CrossModelReasoningPolicyReplay, CrossModelReasoningPolicyOmitEncryptedContent:
	default:
		return nil, fmt.Errorf("openai/responses: invalid cross-model reasoning policy %d", m.crossModelReasoningPolicy)
	}
	if err := validateRequest(request); err != nil {
		return nil, err
	}
	// Summary requests cannot call tools, even when keeping a parent prefix.
	if _, summary := modelrequest.SummaryToolsFromContext(ctx); summary {
		ctx = modelrequest.WithToolsDisabled(ctx)
	}
	params, tools, err := m.buildParams(ctx, request)
	if err != nil {
		return nil, err
	}
	reqOpts := m.requestOptions(request, params.Tools, modelrequest.ToolsDisabled(ctx))
	paramsToEncode := params
	// History is already validated by buildParams. Keep synchronous encoding
	// errors for the remaining fields without serializing that history again.
	paramsToEncode.Input = responses.ResponseNewParamsInputUnion{}
	if _, err := json.Marshal(paramsToEncode); err != nil {
		return nil, fmt.Errorf("openai/responses: snapshot request parameters: %w", err)
	}
	responseChan := make(chan *model.Response, m.channelBufferSize)
	go func() {
		defer close(responseChan)
		emit := func(resp *model.Response) bool {
			if resp == nil {
				return true
			}
			select {
			case responseChan <- resp:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if request.Stream {
			m.handleStreaming(ctx, params, tools, reqOpts, emit)
			return
		}
		m.handleNonStreaming(ctx, params, tools, reqOpts, emit)
	}()
	return responseChan, nil
}

func (m *Model) handleNonStreaming(
	ctx context.Context,
	params responses.ResponseNewParams,
	tools *toolPlan,
	opts []option.RequestOption,
	emit func(*model.Response) bool,
) {
	resp, err := m.client.Responses.New(ctx, params, opts...)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		emit(apiErrorResponse(err))
		return
	}
	if resp == nil {
		emit(apiErrorResponse(errors.New("openai/responses: empty response body")))
		return
	}
	if errResp := responseAPIError(resp); errResp != nil {
		emit(errResp)
		return
	}
	if resp.Status != responses.ResponseStatusCompleted {
		emit(responseStatusError(resp))
		return
	}
	projected, err := projectRequestResponse(resp, m.name, tools)
	if err != nil {
		emit(apiErrorResponse(err))
		return
	}
	emit(projected)
}

func (m *Model) requestOptions(request *model.Request, tools []responses.ToolUnionParam, disabled bool) []option.RequestOption {
	var opts []option.RequestOption
	// A complete request choice is already in the typed parameters. Do not
	// allow model-level JSON paths to patch it after serialization.
	_, replaceChoice := request.ExtraFields[extraFieldToolChoice]
	for key, value := range m.extraFields {
		if skipJSONExtraField(key, disabled) || (replaceChoice && strings.HasPrefix(key, extraFieldToolChoice+".")) {
			continue
		}
		opts = append(opts, option.WithJSONSet(key, value))
	}
	if !disabled && changesToolChoiceType(m.extraFields, request.ExtraFields) {
		opts = append(opts, option.WithJSONDel(extraFieldToolChoice))
	}
	for key, value := range request.ExtraFields {
		if skipJSONExtraField(key, disabled) {
			continue
		}
		opts = append(opts, option.WithJSONSet(key, value))
	}
	for key, value := range request.Headers {
		opts = append(opts, option.WithHeader(key, value))
	}
	if !disabled {
		return opts
	}
	// Restore only this request's declarations after SDK options and extra
	// fields. Replayed items can also supply tools without a top-level list.
	opts = append(opts, option.WithJSONDel("parallel_tool_calls"))
	if len(tools) == 0 {
		opts = append(opts, option.WithJSONDel("tools"))
		if !historyDeclaresTools(request.Messages) {
			return append(opts, option.WithJSONDel(extraFieldToolChoice))
		}
	} else {
		opts = append(opts, option.WithJSONSet("tools", tools))
	}
	return append(opts, option.WithJSONSet(extraFieldToolChoice, "none"))
}

// Skip disabled tool controls before encoding and avoid applying typed
// fields twice. A raw include value would discard the merged include list.
func skipJSONExtraField(key string, disabled bool) bool {
	if disabled {
		root, _, _ := strings.Cut(key, ".")
		if modelrequest.IsToolControlField(root) {
			return true
		}
	}
	return key == extraFieldToolChoice || key == extraFieldInclude
}

// Dotted paths normally patch a choice. A change of type must not inherit
// fields from the previous type, such as a forced function's name.
func changesToolChoiceType(defaults, fields map[string]any) bool {
	const typePath = extraFieldToolChoice + ".type"
	next, ok := fields[typePath].(string)
	if !ok {
		return false
	}
	prev, _ := defaults[typePath].(string)
	if choice, ok := defaults[extraFieldToolChoice].(map[string]any); ok {
		prev, _ = choice["type"].(string)
		if prev == "" {
			prev = functionToolType
		}
	}
	return prev != "" && prev != next
}

func apiErrorResponse(err error) *model.Response {
	respErr := &model.ResponseError{
		Message: err.Error(),
		Type:    model.ErrorTypeAPIError,
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		respErr.Message = apiErr.Message
		if strings.TrimSpace(respErr.Message) == "" {
			// Use the SDK's status summary, not the raw response body.
			respErr.Message = apiErr.Error()
		}
		respErr.Type = providerErrorType(apiErr.Type)
		respErr.Code = strPtr(apiErr.Code)
		respErr.Param = strPtr(apiErr.Param)
	}
	return &model.Response{
		Object:    model.ObjectTypeError,
		Error:     respErr,
		Timestamp: time.Now(),
		Done:      true,
	}
}

// Keep provider errors distinct from intentional agent stops and callback failures.
func providerErrorType(kind string) string {
	switch kind {
	case "", "stop_agent_error", "agent_callback_error":
		return model.ErrorTypeAPIError
	default:
		return kind
	}
}

func responseAPIError(resp *responses.Response) *model.Response {
	if resp == nil || resp.Error.Message == "" {
		return nil
	}
	code := string(resp.Error.Code)
	return &model.Response{
		ID:        resp.ID,
		Object:    model.ObjectTypeError,
		Created:   createdUnix(resp),
		Timestamp: time.Now(),
		Done:      true,
		Error: &model.ResponseError{
			Message: resp.Error.Message,
			Type:    model.ErrorTypeAPIError,
			Code:    strPtr(code),
		},
	}
}

func responseStatusError(resp *responses.Response) *model.Response {
	message := "responses request did not complete"
	if resp != nil {
		switch resp.Status {
		case responses.ResponseStatusIncomplete:
			message = "responses request was incomplete"
			if resp.IncompleteDetails.Reason != "" {
				message += ": " + string(resp.IncompleteDetails.Reason)
			}
		case responses.ResponseStatusCancelled:
			message = "responses request was cancelled"
		case responses.ResponseStatusFailed:
			message = "responses request failed"
		default:
			message += ": status " + string(resp.Status)
		}
		if resp.Error.Message != "" {
			message = resp.Error.Message
		}
	}
	result := apiErrorResponse(errors.New(message))
	if resp != nil {
		result.ID = resp.ID
		result.Created = createdUnix(resp)
		result.Model = string(resp.Model)
		result.Usage = mapUsage(resp)
		result.Error.Code = strPtr(string(resp.Error.Code))
	}
	return result
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

var _ model.Model = (*Model)(nil)
