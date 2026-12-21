//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package hunyuan provides Hunyuan-compatible model implementations.
package hunyuan

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	imodelrequest "trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolorder"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/hunyuan/internal/hunyuan"
	imodel "trpc.group/trpc-go/trpc-agent-go/model/internal/model"
	"trpc.group/trpc-go/trpc-agent-go/model/internal/modeltailoring"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	defaultChannelBufferSize = 256
	functionToolType         = "function"
)

// Model implements the model.Model interface for Hunyuan API.
type Model struct {
	client                     *hunyuan.Client
	name                       string
	contextWindow              int
	contextWindowConfigured    bool
	channelBufferSize          int
	chatRequestCallback        ChatRequestCallbackFunc
	chatResponseCallback       ChatResponseCallbackFunc
	chatChunkCallback          ChatChunkCallbackFunc
	chatStreamCompleteCallback ChatStreamCompleteCallbackFunc
	enableTokenTailoring       bool               // Enable automatic token tailoring.
	maxInputTokens             int                // Max input tokens for token tailoring.
	tokenCounter               model.TokenCounter // Token counter for token tailoring.
	tokenCounterConfigured     bool
	tailoringStrategy          model.TailoringStrategy // Tailoring strategy for token tailoring.
	// Token tailoring budget parameters (instance-level overrides).
	protocolOverheadTokens int
	reserveOutputTokens    int
	inputTokensFloor       int
	safetyMarginRatio      float64
	maxInputTokensRatio    float64
}

// ChatRequestCallbackFunc is the function type for the chat request callback.
type ChatRequestCallbackFunc func(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
)

// ChatResponseCallbackFunc is the function type for the chat response callback.
type ChatResponseCallbackFunc func(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	chatResponse *hunyuan.ChatCompletionResponse,
)

// ChatChunkCallbackFunc is the function type for the chat chunk callback.
type ChatChunkCallbackFunc func(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	chatChunk *hunyuan.ChatCompletionResponse,
)

// ChatStreamCompleteCallbackFunc is the function type for the chat stream completion callback.
type ChatStreamCompleteCallbackFunc func(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	streamErr error,
)

// options contains configuration options for creating a Hunyuan model.
type options struct {
	// SecretId for Hunyuan API authentication.
	secretId string
	// SecretKey for Hunyuan API authentication.
	secretKey string
	// Base URL for the Hunyuan server.
	baseUrl string
	// Host for the Hunyuan server.
	host string
	// HTTP client for the Hunyuan client.
	httpClient *http.Client
	// Buffer size for response channels (default: 256)
	channelBufferSize int
	// Callback for the chat request.
	chatRequestCallback ChatRequestCallbackFunc
	// Callback for the chat response.
	chatResponseCallback ChatResponseCallbackFunc
	// Callback for the chat chunk.
	chatChunkCallback ChatChunkCallbackFunc
	// Callback for the chat stream completion.
	chatStreamCompleteCallback ChatStreamCompleteCallbackFunc
	// enableTokenTailoring enables automatic token tailoring based on model context window.
	enableTokenTailoring bool
	// tokenCounter count tokens for token tailoring.
	tokenCounter           model.TokenCounter
	tokenCounterConfigured bool
	// tailoringStrategy defines the strategy for token tailoring.
	tailoringStrategy model.TailoringStrategy
	// maxInputTokens is the max input tokens for token tailoring.
	maxInputTokens int
	// contextWindow is the model context window size in tokens.
	contextWindow           int
	contextWindowConfigured bool
	// tokenTailoringConfig allows customization of token tailoring parameters.
	tokenTailoringConfig *model.TokenTailoringConfig
}

// New creates a new Hunyuan model adapter.
func New(name string, opts ...Option) *Model {
	o := defaultOptions

	for _, opt := range opts {
		opt(&o)
	}

	// Build client options.
	var clientOpts []hunyuan.Option
	if o.secretId != "" {
		clientOpts = append(clientOpts, hunyuan.WithSecretId(o.secretId))
	}
	if o.secretKey != "" {
		clientOpts = append(clientOpts, hunyuan.WithSecretKey(o.secretKey))
	}
	if o.baseUrl != "" {
		clientOpts = append(clientOpts, hunyuan.WithBaseUrl(o.baseUrl))
	}
	if o.host != "" {
		clientOpts = append(clientOpts, hunyuan.WithHost(o.host))
	}
	if o.httpClient != nil {
		clientOpts = append(clientOpts, hunyuan.WithHttpClient(o.httpClient))
	}

	// Create Hunyuan API client.
	client := hunyuan.NewClient(clientOpts...)

	if o.tailoringStrategy == nil {
		o.tailoringStrategy = model.NewMiddleOutStrategy(o.tokenCounter)
	}

	m := &Model{
		client:                     client,
		name:                       name,
		channelBufferSize:          o.channelBufferSize,
		chatRequestCallback:        o.chatRequestCallback,
		chatResponseCallback:       o.chatResponseCallback,
		chatChunkCallback:          o.chatChunkCallback,
		chatStreamCompleteCallback: o.chatStreamCompleteCallback,
		enableTokenTailoring:       o.enableTokenTailoring,
		tokenCounter:               o.tokenCounter,
		tokenCounterConfigured:     o.tokenCounterConfigured,
		tailoringStrategy:          o.tailoringStrategy,
		maxInputTokens:             o.maxInputTokens,
		contextWindow:              o.contextWindow,
		contextWindowConfigured:    o.contextWindowConfigured,
		protocolOverheadTokens:     o.tokenTailoringConfig.ProtocolOverheadTokens,
		reserveOutputTokens:        o.tokenTailoringConfig.ReserveOutputTokens,
		inputTokensFloor:           o.tokenTailoringConfig.InputTokensFloor,
		safetyMarginRatio:          o.tokenTailoringConfig.SafetyMarginRatio,
		maxInputTokensRatio:        o.tokenTailoringConfig.MaxInputTokensRatio,
	}

	return m
}

// TokenCounter returns the counter set by WithTokenCounter, or nil if unset.
func (m *Model) TokenCounter() model.TokenCounter {
	if !m.tokenCounterConfigured {
		return nil
	}
	return m.tokenCounter
}

// Info returns the model information.
func (m *Model) Info() model.Info {
	contextWindow := 0
	if m.contextWindowConfigured {
		contextWindow = m.contextWindow
	}
	return model.Info{
		Name:          m.name,
		ContextWindow: contextWindow,
	}
}

func (m *Model) runChatRequestCallback(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
) {
	if m.chatRequestCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat request callback")
	m.chatRequestCallback(ctx, chatRequest)
}

func disableChatRequestTools(request *hunyuan.ChatCompletionNewParams) {
	if request == nil {
		return
	}
	request.Tools = nil
	request.ToolChoice = ""
	request.CustomTool = nil
}

func (m *Model) runChatResponseCallback(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	chatResponse *hunyuan.ChatCompletionResponse,
) {
	if m.chatResponseCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat response callback")
	m.chatResponseCallback(ctx, chatRequest, chatResponse)
}

func (m *Model) runChatChunkCallback(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	chatChunk *hunyuan.ChatCompletionResponse,
) {
	if m.chatChunkCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat chunk callback")
	m.chatChunkCallback(ctx, chatRequest, chatChunk)
}

func (m *Model) runChatStreamCompleteCallback(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	streamErr error,
) {
	if m.chatStreamCompleteCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat stream complete callback")
	m.chatStreamCompleteCallback(ctx, chatRequest, streamErr)
}

// GenerateContent generates content from the model.
func (m *Model) GenerateContent(
	ctx context.Context,
	request *model.Request,
) (<-chan *model.Response, error) {
	if request == nil {
		return nil, errors.New("request cannot be nil")
	}

	// Apply token tailoring if configured.
	m.applyTokenTailoring(ctx, request)

	chatRequest, err := m.buildChatRequest(request)
	if err != nil {
		return nil, fmt.Errorf("build chat request: %w", err)
	}

	// Execute callback synchronously before starting the goroutine
	// to avoid a race where the runner and HTTP handler finish
	// (closing the SSE writer) while the callback is still running.
	m.runChatRequestCallback(ctx, chatRequest)
	if imodelrequest.ToolsDisabled(ctx) {
		disableChatRequestTools(chatRequest)
	}
	// Send chat request and handle response.
	responseChan := make(chan *model.Response, m.channelBufferSize)
	go func() {
		defer close(responseChan)
		if request.Stream {
			m.handleStreamingResponse(ctx, chatRequest, responseChan)
			return
		}
		m.handleNonStreamingResponse(ctx, chatRequest, responseChan)
	}()
	return responseChan, nil
}

// applyTokenTailoring performs best-effort token tailoring if configured.
func (m *Model) applyTokenTailoring(ctx context.Context, request *model.Request) {
	// Early return if token tailoring is disabled or no messages to process.
	if !m.enableTokenTailoring || len(request.Messages) == 0 {
		return
	}

	maxInputTokens := m.InputTokenBudget(ctx, request)
	if m.maxInputTokens <= 0 {
		log.DebugfContext(ctx, "auto-calculated max input tokens: model=%s, maxInputTokens=%d",
			m.name, maxInputTokens)
	}
	finishObservation := modeltailoring.ObserveChanges(
		ctx, "hunyuan.Model", request, maxInputTokens,
	)
	defer finishObservation()

	// Apply token tailoring.
	tailored, err := m.tailoringStrategy.TailorMessages(ctx, request.Messages, maxInputTokens)
	if err != nil {
		if len(tailored) > 0 {
			log.WarnContext(ctx, "token tailoring returned best-effort messages in hunyuan.Model", err)
			modeltailoring.ApplyResult(
				ctx, "hunyuan.Model", request, tailored,
			)
			return
		}
		log.WarnContext(ctx, "token tailoring failed in hunyuan.Model", "error", err)
		return
	}

	modeltailoring.ApplyResult(
		ctx, "hunyuan.Model", request, tailored,
	)
}

// InputTokenBudget returns the same input budget used by token tailoring.
func (m *Model) InputTokenBudget(_ context.Context, _ *model.Request) int {
	if m.maxInputTokens > 0 {
		return m.maxInputTokens
	}
	contextWindow := m.contextWindow
	if contextWindow <= 0 {
		contextWindow = imodel.ResolveContextWindow(m.name)
	}
	if m.protocolOverheadTokens > 0 || m.reserveOutputTokens > 0 {
		return imodel.CalculateMaxInputTokensWithParams(
			contextWindow,
			m.protocolOverheadTokens,
			m.reserveOutputTokens,
			m.inputTokensFloor,
			m.safetyMarginRatio,
			m.maxInputTokensRatio,
		)
	}
	return imodel.CalculateMaxInputTokens(contextWindow)
}

// buildChatRequest builds the chat request for the Hunyuan API.
func (m *Model) buildChatRequest(request *model.Request) (*hunyuan.ChatCompletionNewParams, error) {
	// Convert messages to Hunyuan format.
	messages, err := convertMessages(request.Messages)
	if err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("request must include at least one message")
	}

	// Build chat request.
	chatRequest := &hunyuan.ChatCompletionNewParams{
		Model:    m.name,
		Messages: messages,
		Stream:   request.Stream,
	}

	// Convert tools if present.
	if len(request.Tools) > 0 {
		chatRequest.Tools = convertTools(request.Tools)
	}

	// Set generation parameters.
	if request.Temperature != nil {
		chatRequest.Temperature = *request.Temperature
	}
	if request.TopP != nil {
		chatRequest.TopP = *request.TopP
	}
	if len(request.Stop) > 0 {
		chatRequest.Stop = request.Stop
	}
	if request.MaxTokens != nil {
		// Note: Hunyuan doesn't have a direct MaxTokens parameter in the API
		// This would need to be handled differently based on Hunyuan's API capabilities
		log.Debugf("MaxTokens parameter not directly supported by Hunyuan API: %d", *request.MaxTokens)
	}
	if request.ThinkingEnabled != nil && *request.ThinkingEnabled {
		chatRequest.EnableThinking = true
	}

	return chatRequest, nil
}

// handleNonStreamingResponse sends a non-streaming request to the Hunyuan API.
func (m *Model) handleNonStreamingResponse(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	responseChan chan<- *model.Response,
) {
	// Issue non-streaming request.
	chatResponse, err := m.client.ChatCompletion(ctx, chatRequest)
	if err != nil {
		m.sendErrorResponse(ctx, responseChan, model.ErrorTypeAPIError, err)
		return
	}

	m.runChatResponseCallback(ctx, chatRequest, chatResponse)

	response, err := convertChatResponse(chatResponse)
	if err != nil {
		m.sendErrorResponse(ctx, responseChan, model.ErrorTypeAPIError, err)
		return
	}
	response.Model = m.name

	// Emit final response.
	select {
	case responseChan <- response:
	case <-ctx.Done():
	}
}

// handleStreamingResponse sends a streaming request to the Hunyuan API.
func (m *Model) handleStreamingResponse(
	ctx context.Context,
	chatRequest *hunyuan.ChatCompletionNewParams,
	responseChan chan<- *model.Response,
) {
	var (
		streamErr     error
		finalResponse *model.Response
	)

	err := m.client.ChatCompletionStream(ctx, chatRequest, func(chunk *hunyuan.ChatCompletionResponse) error {
		m.runChatChunkCallback(ctx, chatRequest, chunk)

		response, err := convertChatResponse(chunk)
		if err != nil {
			return err
		}
		response.Model = m.name
		if response.Done {
			finalResponse = response
			return nil
		}

		// Emit partial response.
		select {
		case responseChan <- response:
		case <-ctx.Done():
			return ctx.Err()
		}

		return nil
	})

	if err != nil {
		streamErr = err
	}

	// Call the stream complete callback before surfacing the terminal result.
	m.runChatStreamCompleteCallback(ctx, chatRequest, streamErr)

	if streamErr != nil {
		m.sendErrorResponse(ctx, responseChan, model.ErrorTypeStreamError, streamErr)
		return
	}
	if finalResponse == nil {
		return
	}
	select {
	case responseChan <- finalResponse:
	case <-ctx.Done():
	}
}

// sendErrorResponse sends an error response through the channel.
func (m *Model) sendErrorResponse(ctx context.Context, responseChan chan<- *model.Response, errType string, err error) {
	errorResponse := &model.Response{
		Error: &model.ResponseError{
			Message: err.Error(),
			Type:    errType,
		},
		Timestamp: time.Now(),
		Done:      true,
	}
	select {
	case responseChan <- errorResponse:
	case <-ctx.Done():
	}
}

// convertChatResponse converts Hunyuan chat response to model response.
func convertChatResponse(resp *hunyuan.ChatCompletionResponse) (*model.Response, error) {
	if resp == nil {
		return nil, fmt.Errorf("response is nil")
	}

	var choices []model.Choice
	var done bool
	for _, choice := range resp.Choices {
		var toolCalls []model.ToolCall
		if choice.FinishReason != "" || choice.Delta == nil {
			done = true
		}

		// Handle tool calls from message or delta
		var sourceToolCalls []*hunyuan.ChatCompletionMessageToolCall
		if choice.Message != nil && choice.Message.ToolCalls != nil {
			sourceToolCalls = choice.Message.ToolCalls
		} else if choice.Delta != nil && choice.Delta.ToolCalls != nil {
			sourceToolCalls = choice.Delta.ToolCalls
		}

		for _, tc := range sourceToolCalls {
			if tc.Function != nil {
				toolCalls = append(toolCalls, model.ToolCall{
					Type: functionToolType,
					ID:   tc.Id,
					Function: model.FunctionDefinitionParam{
						Name:      tc.Function.Name,
						Arguments: []byte(tc.Function.Arguments),
					},
				})
			}
		}

		c := model.Choice{}
		if choice.Message != nil {
			c.Message = model.Message{
				Role:             model.Role(choice.Message.Role),
				Content:          choice.Message.Content,
				ReasoningContent: choice.Message.ReasoningContent,
				ToolCalls:        toolCalls,
			}
		}
		if choice.Delta != nil {
			c.Delta = model.Message{
				Role:             model.Role(choice.Delta.Role),
				Content:          choice.Delta.Content,
				ReasoningContent: choice.Delta.ReasoningContent,
				ToolCalls:        toolCalls,
			}
		}
		if choice.FinishReason != "" {
			c.FinishReason = &choice.FinishReason
		}
		choices = append(choices, c)
	}

	now := time.Now()
	obj := model.ObjectTypeChatCompletionChunk
	var usage *model.Usage
	if done {
		obj = model.ObjectTypeChatCompletion
		usage = &model.Usage{
			PromptTokens:     int(resp.Usage.PromptTokens),
			CompletionTokens: int(resp.Usage.CompletionTokens),
			TotalTokens:      int(resp.Usage.TotalTokens),
		}
	}

	response := &model.Response{
		ID:        resp.Id,
		Object:    obj,
		Created:   resp.Created,
		Timestamp: now,
		IsPartial: !done,
		Choices:   choices,
		Done:      done,
		Usage:     usage,
	}

	return response, nil
}

// convertMessages converts model messages to Hunyuan messages.
func convertMessages(messages []model.Message) ([]*hunyuan.ChatCompletionMessageParam, error) {
	result := make([]*hunyuan.ChatCompletionMessageParam, 0, len(messages))
	for _, msg := range messages {
		hMsg, err := convertMessage(msg)
		if err != nil {
			return nil, err
		}
		result = append(result, hMsg)
	}
	return result, nil
}

// convertMessage converts a model message to a Hunyuan message.
func convertMessage(msg model.Message) (*hunyuan.ChatCompletionMessageParam, error) {
	hMsg := &hunyuan.ChatCompletionMessageParam{
		Role:             msg.Role.String(),
		Content:          msg.Content,
		ToolCallId:       msg.ToolID,
		ReasoningContent: msg.ReasoningContent,
	}

	// Convert tool calls
	if len(msg.ToolCalls) > 0 {
		for _, tc := range msg.ToolCalls {
			hMsg.ToolCalls = append(hMsg.ToolCalls, &hunyuan.ChatCompletionMessageToolCall{
				Id:   tc.ID,
				Type: tc.Type,
				Function: &hunyuan.ChatCompletionMessageToolCallFunction{
					Name:      tc.Function.Name,
					Arguments: string(tc.Function.Arguments),
				},
			})
		}
	}

	// Convert content parts (multimodal content)
	if len(msg.ContentParts) > 0 {
		var contents []*hunyuan.ChatCompletionMessageContentParam
		for _, part := range msg.ContentParts {
			switch part.Type {
			case model.ContentTypeText:
				if part.Text != nil {
					contents = append(contents, &hunyuan.ChatCompletionMessageContentParam{
						Type: "text",
						Text: *part.Text,
					})
				}
				// hunyuan image example https://cloud.tencent.com/document/api/1729/105701#.E7.A4.BA.E4.BE.8B9-.E5.9B.BE.E7.89.87.E7.90.86.E8.A7.A3.E7.A4.BA.E4.BE.8B
			case model.ContentTypeImage:
				if part.Image != nil {
					imageUrl := imageToURLOrBase64(part.Image)
					contents = append(contents, &hunyuan.ChatCompletionMessageContentParam{
						Type: "image_url",
						ImageUrl: &hunyuan.ChatCompletionContentImageUrlParam{
							Url: imageUrl,
						},
					})
				}
			case model.ContentTypeAudio:
				if part.Audio != nil {
					contents = append(contents, &hunyuan.ChatCompletionMessageContentParam{
						Type: "audio_url",
						VideoUrl: &hunyuan.ChatCompletionContentVideoUrlParam{
							Url: audioToURLOrBase64(part.Audio),
						},
					})
				}
			case model.ContentTypeVideo:
				if part.Video != nil {
					contents = append(contents, &hunyuan.ChatCompletionMessageContentParam{
						Type: "video_url",
						VideoUrl: &hunyuan.ChatCompletionContentVideoUrlParam{
							Url: videoToURLOrBase64(part.Video),
						},
					})
				}
			default:

			}
		}
		if len(contents) > 0 {
			hMsg.Contents = contents
			hMsg.Content = "" // Clear simple content when using structured content
		}
	}

	return hMsg, nil
}

// convertTools converts our tool declarations to Hunyuan tool parameters.
func convertTools(tools map[string]tool.Tool) []*hunyuan.ChatCompletionMessageTool {
	var result []*hunyuan.ChatCompletionMessageTool
	for _, tl := range toolorder.SortedTools(tools) {
		decl := tl.Declaration()

		schemaBytes, err := json.Marshal(decl.InputSchema)
		if err != nil {
			log.Errorf("failed to marshal tool schema for %s: %v", decl.Name, err)
			continue
		}

		result = append(result, &hunyuan.ChatCompletionMessageTool{
			Type: functionToolType,
			Function: &hunyuan.ChatCompletionMessageToolFunction{
				Name:        decl.Name,
				Parameters:  string(schemaBytes),
				Description: buildToolDescription(decl),
			},
		})
	}
	return result
}

// buildToolDescription builds the description for a tool.
// It appends the output schema to the description.
func buildToolDescription(declaration *tool.Declaration) string {
	desc := declaration.Description
	if declaration.OutputSchema == nil {
		return desc
	}
	schemaJSON, err := json.Marshal(declaration.OutputSchema)
	if err != nil {
		log.Debugf("marshal output schema for tool %s: %v", declaration.Name, err)
		return desc
	}
	desc += "Output schema: " + string(schemaJSON)
	return desc
}

func imageToURLOrBase64(image *model.Image) string {
	if image.URL != "" {
		return image.URL
	}
	format := image.Format
	if strings.HasPrefix(format, "image/") {
		return "data:" + format + ";base64," + base64.StdEncoding.EncodeToString(image.Data)
	}
	return "data:image/" + format + ";base64," + base64.StdEncoding.EncodeToString(image.Data)
}

func audioToURLOrBase64(audio *model.Audio) string {
	if audio.URL != "" {
		return audio.URL
	}
	return mediaToBase64("audio", audio.Format, audio.Data)
}

func videoToURLOrBase64(video *model.Video) string {
	if video.URL != "" {
		return video.URL
	}
	return mediaToBase64("video", video.Format, video.Data)
}

func mediaToBase64(mediaType, format string, data []byte) string {
	mimeType := format
	if !strings.HasPrefix(mimeType, mediaType+"/") {
		mimeType = mediaType + "/" + mimeType
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}
