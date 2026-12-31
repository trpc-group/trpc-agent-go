//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package anthropic provides Anthropic-compatible model implementations.
package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonrepair"
	imodelrequest "trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolorder"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	imodel "trpc.group/trpc-go/trpc-agent-go/model/internal/model"
	"trpc.group/trpc-go/trpc-agent-go/model/internal/modeltailoring"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	functionToolType       = "function"
	claudeMythosPreview    = "claude-mythos-preview"
	claudeFable5           = "claude-fable-5"
	claudeMythos5          = "claude-mythos-5"
	claudeOpus5            = "claude-opus-5"
	claudeSonnet5          = "claude-sonnet-5"
	claudeOpus48           = "claude-opus-4-8"
	claudeOpus48Alias      = "claude-4.8-opus"
	claudeOpus47           = "claude-opus-4-7"
	claudeOpus47Alias      = "claude-4.7-opus"
	claudeOpus46           = "claude-opus-4-6"
	claudeOpus46Alias      = "claude-4.6-opus"
	claudeSonnet46         = "claude-sonnet-4-6"
	claudeSonnet46Alias    = "claude-4.6-sonnet"
	defaultThinkingDisplay = anthropic.ThinkingConfigAdaptiveDisplaySummarized
)

// Model implements the model.Model interface for Anthropic API.
type Model struct {
	client                     anthropic.Client
	name                       string
	baseURL                    string
	apiKey                     string
	channelBufferSize          int
	anthropicRequestOptions    []option.RequestOption
	chatRequestCallback        ChatRequestCallbackFunc
	chatResponseCallback       ChatResponseCallbackFunc
	chatChunkCallback          ChatChunkCallbackFunc
	chatStreamCompleteCallback ChatStreamCompleteCallbackFunc
	enableTokenTailoring       bool                    // Enable automatic token tailoring.
	maxInputTokens             int                     // Max input tokens for token tailoring.
	contextWindow              int                     // Context window for this model instance.
	tokenCounter               model.TokenCounter      // Token counter for token tailoring.
	tailoringStrategy          model.TailoringStrategy // Tailoring strategy for token tailoring.
	// Token tailoring budget parameters (instance-level overrides).
	protocolOverheadTokens int
	reserveOutputTokens    int
	inputTokensFloor       int
	outputTokensFloor      int
	safetyMarginRatio      float64
	maxInputTokensRatio    float64
	// Prompt cache configuration
	cacheSystemPrompt bool
	cacheTools        bool
	cacheMessages     bool
	showToolCallDelta bool

	// Stream retry configuration. See WithStreamRetry for semantics.
	streamMaxRetries       int
	streamRetryEnabled     bool
	streamRetryBaseBackoff time.Duration
	streamRetryMaxBackoff  time.Duration
}

// New creates a new Anthropic model adapter.
func New(name string, opts ...Option) *Model {
	o := defaultOptions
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
	clientOpts = append(clientOpts, option.WithHTTPClient(model.DefaultNewHTTPClient(o.httpClientOptions...)))
	clientOpts = append(clientOpts, o.anthropicClientOptions...)
	client := anthropic.NewClient(clientOpts...)

	if o.tailoringStrategy == nil {
		o.tailoringStrategy = model.NewMiddleOutStrategy(o.tokenCounter)
	}

	return &Model{
		client:                     client,
		name:                       name,
		baseURL:                    o.baseURL,
		apiKey:                     o.apiKey,
		channelBufferSize:          o.channelBufferSize,
		anthropicRequestOptions:    o.anthropicRequestOptions,
		chatRequestCallback:        o.chatRequestCallback,
		chatResponseCallback:       o.chatResponseCallback,
		chatChunkCallback:          o.chatChunkCallback,
		chatStreamCompleteCallback: o.chatStreamCompleteCallback,
		enableTokenTailoring:       o.enableTokenTailoring,
		contextWindow:              o.contextWindow,
		tokenCounter:               o.tokenCounter,
		tailoringStrategy:          o.tailoringStrategy,
		maxInputTokens:             o.maxInputTokens,
		protocolOverheadTokens:     o.tokenTailoringConfig.ProtocolOverheadTokens,
		reserveOutputTokens:        o.tokenTailoringConfig.ReserveOutputTokens,
		inputTokensFloor:           o.tokenTailoringConfig.InputTokensFloor,
		outputTokensFloor:          o.tokenTailoringConfig.OutputTokensFloor,
		safetyMarginRatio:          o.tokenTailoringConfig.SafetyMarginRatio,
		maxInputTokensRatio:        o.tokenTailoringConfig.MaxInputTokensRatio,
		cacheSystemPrompt:          o.cacheSystemPrompt,
		cacheTools:                 o.cacheTools,
		cacheMessages:              o.cacheMessages,
		showToolCallDelta:          o.showToolCallDelta,
		streamMaxRetries:           o.streamMaxRetries,
		streamRetryEnabled:         o.streamRetryEnabled,
		streamRetryBaseBackoff:     o.streamRetryBaseBackoff,
		streamRetryMaxBackoff:      o.streamRetryMaxBackoff,
	}
}

// Info returns the model information.
func (m *Model) Info() model.Info {
	return model.Info{
		Name:          m.name,
		ContextWindow: m.contextWindow,
	}
}

func (m *Model) runChatRequestCallback(
	ctx context.Context,
	chatRequest *anthropic.MessageNewParams,
) {
	if m.chatRequestCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat request callback")
	m.chatRequestCallback(ctx, chatRequest)
}

func disableChatRequestTools(request *anthropic.MessageNewParams) {
	if request == nil {
		return
	}
	request.Tools = nil
	request.ToolChoice = anthropic.ToolChoiceUnionParam{}
	if override, ok := request.Overrides(); ok {
		if filtered, ok := imodelrequest.FilterToolControlObject(override); ok {
			request.SetExtraFields(filtered)
		}
		return
	}
	if fields := request.ExtraFields(); len(fields) > 0 {
		request.SetExtraFields(
			imodelrequest.FilterToolControlFields(fields, true),
		)
	}
}

func (m *Model) requestOptions(ctx context.Context) []option.RequestOption {
	if !imodelrequest.ToolsDisabled(ctx) {
		return m.anthropicRequestOptions
	}
	opts := append([]option.RequestOption(nil), m.anthropicRequestOptions...)
	return append(
		opts,
		option.WithJSONDel("tools"),
		option.WithJSONDel("tool_choice"),
	)
}

func (m *Model) runChatResponseCallback(
	ctx context.Context,
	chatRequest *anthropic.MessageNewParams,
	chatResponse *anthropic.Message,
) {
	if m.chatResponseCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat response callback")
	m.chatResponseCallback(ctx, chatRequest, chatResponse)
}

func (m *Model) runChatChunkCallback(
	ctx context.Context,
	chatRequest *anthropic.MessageNewParams,
	chatChunk *anthropic.MessageStreamEventUnion,
) {
	if m.chatChunkCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat chunk callback")
	m.chatChunkCallback(ctx, chatRequest, chatChunk)
}

func (m *Model) runChatStreamCompleteCallback(
	ctx context.Context,
	chatRequest *anthropic.MessageNewParams,
	chatResponse *anthropic.Message,
	streamErr error,
) {
	if m.chatStreamCompleteCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat stream complete callback")
	m.chatStreamCompleteCallback(ctx, chatRequest, chatResponse, streamErr)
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
			m.handleStreamingResponse(ctx, *chatRequest, responseChan)
			return
		}
		m.handleNonStreamingResponse(ctx, *chatRequest, responseChan)
	}()
	return responseChan, nil
}

// applyTokenTailoring performs best-effort token tailoring if configured.
// It uses the token tailoring strategy defined in imodel package.
func (m *Model) applyTokenTailoring(ctx context.Context, request *model.Request) {
	// Early return if token tailoring is disabled or no messages to process.
	if !m.enableTokenTailoring || len(request.Messages) == 0 {
		return
	}

	maxInputTokens := m.InputTokenBudget(ctx, request)
	if m.maxInputTokens <= 0 {
		log.DebugfContext(
			ctx,
			"auto-calculated max input tokens: model=%s, "+
				"maxInputTokens=%d",
			m.name,
			maxInputTokens,
		)
	}
	finishObservation := modeltailoring.ObserveChanges(
		ctx, "anthropic.Model", request, maxInputTokens,
	)
	defer finishObservation()

	// Apply token tailoring.
	tailored, err := m.tailoringStrategy.TailorMessages(ctx, request.Messages, maxInputTokens)
	if err != nil {
		if len(tailored) > 0 {
			log.WarnContext(
				ctx,
				"token tailoring returned best-effort messages in anthropic.Model",
				err,
			)
			modeltailoring.ApplyResult(
				ctx, "anthropic.Model", request, tailored,
			)
			return
		}
		log.WarnContext(
			ctx,
			"token tailoring failed in anthropic.Model",
			err,
		)
		return
	}

	modeltailoring.ApplyResult(
		ctx, "anthropic.Model", request, tailored,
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

// buildChatRequest builds the chat request for the Anthropic API.
func (m *Model) buildChatRequest(request *model.Request) (*anthropic.MessageNewParams, error) {
	// Convert messages to Anthropic format.
	messages, systemPrompts, err := convertMessages(request.Messages)
	if err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("request must include at least one message")
	}

	// Convert tools
	tools := convertTools(request.Tools)

	// Apply cache control breakpoints if any cache option is enabled.
	// Uses multiple independent breakpoints (up to 4 allowed by Anthropic) for optimal caching:
	// - System prompt breakpoint: caches stable system instructions
	// - Tools breakpoint: caches stable tool definitions
	// - Messages breakpoint: caches conversation history at last assistant message
	if m.cacheSystemPrompt || m.cacheTools || m.cacheMessages {
		systemPrompts, tools, messages = m.applyCacheControl(systemPrompts, tools, messages)
	}

	// Build chat request.
	chatRequest := &anthropic.MessageNewParams{
		Model:    anthropic.Model(m.name),
		Messages: messages,
		Tools:    tools,
	}
	if len(systemPrompts) > 0 {
		chatRequest.System = systemPrompts
	}
	if mt := imodel.ClampMaxTokensForModel(m.name, request.MaxTokens); mt != nil {
		chatRequest.MaxTokens = int64(*mt)
	}
	if chatRequest.MaxTokens < int64(imodel.MinValidCompletionTokens) {
		chatRequest.MaxTokens = 4096
	}
	if request.Temperature != nil {
		chatRequest.Temperature = anthropic.Float(*request.Temperature)
	}
	if request.TopP != nil {
		chatRequest.TopP = anthropic.Float(*request.TopP)
	}
	if len(request.Stop) > 0 {
		chatRequest.StopSequences = append(chatRequest.StopSequences, request.Stop...)
	}
	if err := m.applyThinkingConfig(chatRequest, request); err != nil {
		return nil, err
	}
	return chatRequest, nil
}

func (m *Model) applyThinkingConfig(
	chatRequest *anthropic.MessageNewParams,
	request *model.Request,
) error {
	if request.ThinkingEnabled == nil {
		return nil
	}
	if !*request.ThinkingEnabled {
		if isAlwaysThinking(m.name) {
			return fmt.Errorf("anthropic: thinking cannot be disabled for model %s", m.name)
		}
		if !supportsAdaptiveThinking(m.name) {
			return nil
		}
		disabled := anthropic.NewThinkingConfigDisabledParam()
		chatRequest.Thinking = anthropic.ThinkingConfigParamUnion{OfDisabled: &disabled}
		return nil
	}
	if supportsAdaptiveThinking(m.name) {
		chatRequest.Thinking = newAdaptiveThinkingConfig()
		if request.ReasoningEffort != nil {
			chatRequest.OutputConfig.Effort = anthropic.OutputConfigEffort(*request.ReasoningEffort)
		}
		return nil
	}
	if request.ThinkingTokens == nil {
		return nil
	}
	chatRequest.Thinking = anthropic.ThinkingConfigParamOfEnabled(int64(*request.ThinkingTokens))
	return nil
}

func newAdaptiveThinkingConfig() anthropic.ThinkingConfigParamUnion {
	return anthropic.ThinkingConfigParamUnion{
		OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{
			Display: defaultThinkingDisplay,
		},
	}
}

func supportsAdaptiveThinking(modelName string) bool {
	return modelNameMatches(
		modelName,
		claudeMythosPreview,
		claudeFable5,
		claudeMythos5,
		claudeOpus5,
		claudeSonnet5,
		claudeOpus48,
		claudeOpus48Alias,
		claudeOpus47,
		claudeOpus47Alias,
		claudeOpus46,
		claudeOpus46Alias,
		claudeSonnet46,
		claudeSonnet46Alias,
	)
}

// isAlwaysThinking reports whether a model thinks unconditionally, so that
// `thinking.type=disabled` is not merely ignored but rejected by the API.
// Sending it for one of these turns a caller's explicit ThinkingEnabled=false
// into a 400, so the request is refused here with a message naming the model.
func isAlwaysThinking(modelName string) bool {
	return modelNameMatches(modelName, claudeMythosPreview, claudeFable5, claudeMythos5)
}

func modelNameMatches(modelName string, targets ...string) bool {
	for _, target := range targets {
		if modelName == target || strings.HasPrefix(modelName, target+"-") {
			return true
		}
	}
	return false
}

// applyCacheControl applies independent cache control breakpoints.
// Unlike the previous single-breakpoint strategy, this sets multiple breakpoints
// independently (Anthropic supports up to 4). This ensures stable content like
// system prompts and tools always benefit from caching, regardless of whether
// message caching is also enabled.
//
// Breakpoints applied (each independent):
//   - System prompt: always cached when cacheSystemPrompt is true (stable across turns)
//   - Tools: always cached when cacheTools is true (stable across turns)
//   - Last assistant message: cached when cacheMessages is true (opt-in, benefits multi-turn)
func (m *Model) applyCacheControl(
	systemPrompts []anthropic.TextBlockParam,
	tools []anthropic.ToolUnionParam,
	messages []anthropic.MessageParam,
) ([]anthropic.TextBlockParam, []anthropic.ToolUnionParam, []anthropic.MessageParam) {
	if m.cacheSystemPrompt && len(systemPrompts) > 0 {
		systemPrompts = m.applyCacheControlToSystem(systemPrompts)
	}
	if m.cacheTools && len(tools) > 0 {
		tools = m.applyCacheControlToTools(tools)
	}
	if m.cacheMessages && len(messages) > 1 {
		if idx := m.findLastAssistantMessageIndex(messages); idx >= 0 {
			messages = m.applyCacheControlToMessages(messages, idx)
		}
	}
	return systemPrompts, tools, messages
}

// findLastAssistantMessageIndex finds the index of the last assistant message
// that is not the final message (we want to cache up to but not including the current turn).
func (m *Model) findLastAssistantMessageIndex(messages []anthropic.MessageParam) int {
	// We look for the last assistant message before the final user message
	// In a typical conversation: [user, assistant, user, assistant, user]
	// We want to cache at the second-to-last assistant (index 3)
	for i := len(messages) - 2; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			return i
		}
	}
	return -1
}

// applyCacheControlToMessages adds cache control to a specific message.
// This is used for multi-turn conversation caching.
func (m *Model) applyCacheControlToMessages(messages []anthropic.MessageParam, index int) []anthropic.MessageParam {
	if index < 0 || index >= len(messages) {
		return messages
	}

	// Create a copy to avoid modifying the original
	result := make([]anthropic.MessageParam, len(messages))
	copy(result, messages)

	// Add cache control to the last cacheable content block of the target message.
	// We iterate backwards to find the first block that supports cache control,
	// in case the last block is an image or other unsupported media type.
	msg := result[index]
	for i := len(msg.Content) - 1; i >= 0; i-- {
		content := msg.Content[i]
		cacheApplied := false

		// Apply cache control based on content type
		if content.OfText != nil {
			newContent := *content.OfText
			newContent.CacheControl = anthropic.NewCacheControlEphemeralParam()
			msg.Content[i] = anthropic.ContentBlockParamUnion{OfText: &newContent}
			cacheApplied = true
		} else if content.OfToolResult != nil {
			newContent := *content.OfToolResult
			newContent.CacheControl = anthropic.NewCacheControlEphemeralParam()
			msg.Content[i] = anthropic.ContentBlockParamUnion{OfToolResult: &newContent}
			cacheApplied = true
		} else if content.OfToolUse != nil {
			newContent := *content.OfToolUse
			newContent.CacheControl = anthropic.NewCacheControlEphemeralParam()
			msg.Content[i] = anthropic.ContentBlockParamUnion{OfToolUse: &newContent}
			cacheApplied = true
		}

		if cacheApplied {
			break // Stop after applying to the first valid block from the end
		}
	}
	result[index] = msg

	return result
}

// applyCacheControlToSystem adds cache control to the last system prompt block.
func (m *Model) applyCacheControlToSystem(systemPrompts []anthropic.TextBlockParam) []anthropic.TextBlockParam {
	if len(systemPrompts) == 0 {
		return systemPrompts
	}

	// Create a copy to avoid modifying the original slice elements.
	result := make([]anthropic.TextBlockParam, len(systemPrompts))
	copy(result, systemPrompts)

	lastIdx := len(result) - 1
	result[lastIdx].CacheControl = anthropic.NewCacheControlEphemeralParam()

	return result
}

// applyCacheControlToTools adds cache control to the last tool definition.
func (m *Model) applyCacheControlToTools(tools []anthropic.ToolUnionParam) []anthropic.ToolUnionParam {
	if len(tools) == 0 {
		return tools
	}

	// Create a copy to avoid modifying the original slice elements.
	result := make([]anthropic.ToolUnionParam, len(tools))
	copy(result, tools)

	lastIdx := len(result) - 1
	if result[lastIdx].OfTool != nil {
		toolCopy := *result[lastIdx].OfTool
		toolCopy.CacheControl = anthropic.NewCacheControlEphemeralParam()
		result[lastIdx].OfTool = &toolCopy
	}

	return result
}

// handleNonStreamingResponse sends a non-streaming request to the Anthropic API and emits exactly one final response.
func (m *Model) handleNonStreamingResponse(
	ctx context.Context,
	chatRequest anthropic.MessageNewParams,
	responseChan chan<- *model.Response,
) {
	// Issue non-streaming request.
	message, err := m.client.Messages.New(ctx, chatRequest, m.requestOptions(ctx)...)
	if err != nil {
		m.sendErrorResponse(ctx, responseChan, model.ErrorTypeAPIError, err)
		return
	}
	m.runChatResponseCallback(ctx, &chatRequest, message)
	// Build final response payload.
	now := time.Now()
	response := &model.Response{
		ID:        message.ID,
		Object:    model.ObjectTypeChatCompletion,
		Created:   now.Unix(),
		Model:     string(message.Model),
		Timestamp: now,
		Done:      true,
	}
	// Convert assistant content blocks.
	assistantMessage := convertContentBlock(message.Content)
	response.Choices = []model.Choice{
		{
			Index:   0,
			Message: assistantMessage,
		},
	}
	// Set finish reason.
	if finishReason := strings.TrimSpace(string(message.StopReason)); finishReason != "" {
		response.Choices[0].FinishReason = &finishReason
	}
	// Set usage.
	if message.Usage.InputTokens > 0 || message.Usage.OutputTokens > 0 {
		response.Usage = &model.Usage{
			PromptTokens:     int(message.Usage.InputTokens),
			CompletionTokens: int(message.Usage.OutputTokens),
			TotalTokens:      int(message.Usage.InputTokens + message.Usage.OutputTokens),
			PromptTokensDetails: model.PromptTokensDetails{
				CachedTokens:        int(message.Usage.CacheReadInputTokens),
				CacheCreationTokens: int(message.Usage.CacheCreationInputTokens),
				CacheReadTokens:     int(message.Usage.CacheReadInputTokens),
			},
		}
		markExclusivePromptCacheAccounting(response.Usage)
	}
	// Emit final response.
	select {
	case responseChan <- response:
	case <-ctx.Done():
	}
}

// handleStreamingResponse sends a streaming request to the Anthropic API and
// emits partial deltas followed by a final response. Transport-level failures
// that occur before any caller-visible chunk is delivered to responseChan are
// retried when WithStreamRetry opted in, using exponential backoff.
//
// Each attempt keeps the Anthropic SDK's request retry policy (429/5xx/
// Retry-After). The outer loop retries whole streams after that attempt
// finishes with a truncated SSE body or other mid-stream transport failure.
// Once any partial content or WithChatChunkCallback has been delivered, the
// error is surfaced immediately — retrying would leak duplicate tokens.
func (m *Model) handleStreamingResponse(
	ctx context.Context,
	chatRequest anthropic.MessageNewParams,
	responseChan chan<- *model.Response,
) {
	maxRetries := m.effectiveStreamMaxRetries()

	attempt := 0
	for {
		finalResponse, callbackAcc, streamErr, sawCallerOutput := m.runStreamingAttempt(ctx, chatRequest, responseChan)
		if streamErr == nil {
			m.runChatStreamCompleteCallback(ctx, &chatRequest, callbackAcc, nil)
			if finalResponse != nil {
				select {
				case responseChan <- finalResponse:
				case <-ctx.Done():
				}
			}
			return
		}
		// Only treat parent-context cancellation as a hard stop. Attempt-local
		// deadlines from option.WithRequestTimeout wrap DeadlineExceeded while
		// the caller's ctx can still be live and should remain retryable.
		if parentErr := ctx.Err(); parentErr != nil {
			m.runChatStreamCompleteCallback(ctx, &chatRequest, nil, streamErr)
			m.sendErrorResponse(ctx, responseChan, model.ErrorTypeStreamError, streamErr)
			return
		}
		// Don't retry after any caller-visible output: partial responses on
		// responseChan or raw chunk callbacks via WithChatChunkCallback.
		if sawCallerOutput {
			m.runChatStreamCompleteCallback(ctx, &chatRequest, nil, streamErr)
			m.sendErrorResponse(ctx, responseChan, model.ErrorTypeStreamError, streamErr)
			return
		}
		if !isStreamRetryableError(streamErr) || maxRetries == 0 {
			m.runChatStreamCompleteCallback(ctx, &chatRequest, nil, streamErr)
			m.sendErrorResponse(ctx, responseChan, model.ErrorTypeStreamError, streamErr)
			return
		}
		if attempt >= maxRetries {
			terminalErr := fmt.Errorf("anthropic stream failed after %d attempts: %w", attempt+1, streamErr)
			m.runChatStreamCompleteCallback(ctx, &chatRequest, nil, terminalErr)
			m.sendErrorResponse(ctx, responseChan, model.ErrorTypeStreamError, terminalErr)
			return
		}
		attempt++
		backoff := m.streamRetryBackoff(attempt)
		log.WarnfContext(ctx,
			"anthropic streaming request interrupted before first chunk (attempt %d/%d): %v; retrying after %s",
			attempt, maxRetries+1, streamErr, backoff,
		)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			m.runChatStreamCompleteCallback(ctx, &chatRequest, nil, ctx.Err())
			m.sendErrorResponse(ctx, responseChan, model.ErrorTypeStreamError, ctx.Err())
			return
		}
	}
}

// effectiveStreamMaxRetries resolves the retry budget for handleStreamingResponse.
// Stream retries are disabled unless WithStreamRetry was used. When enabled,
// zero uses defaultStreamMaxRetries and negative disables retries.
func (m *Model) effectiveStreamMaxRetries() int {
	if !m.streamRetryEnabled {
		return 0
	}
	if m.streamMaxRetries < 0 {
		return 0
	}
	if m.streamMaxRetries == 0 {
		return defaultStreamMaxRetries
	}
	return m.streamMaxRetries
}

// runStreamingAttempt performs a single streaming attempt and returns:
//   - finalResponse: the terminal response when streaming completed cleanly
//     (caller is responsible for delivering it to responseChan).
//   - streamErr: a non-nil error if the stream failed at any point.
//   - sawCallerOutput: true if this attempt delivered caller-visible output
//     (a partial/final response on responseChan, or a WithChatChunkCallback
//     invocation). When true the caller MUST NOT retry because downstream
//     consumers have already observed stream state from this attempt.
func (m *Model) runStreamingAttempt(
	ctx context.Context,
	chatRequest anthropic.MessageNewParams,
	responseChan chan<- *model.Response,
) (finalResponse *model.Response, callbackAcc *anthropic.Message, streamErr error, sawCallerOutput bool) {
	stream := m.client.Messages.NewStreaming(ctx, chatRequest, m.requestOptions(ctx)...)
	defer stream.Close()
	acc := newStreamingMessageAccumulatorWithRepair(isToolUseJSONRepairEnabled(ctx))

loop:
	for stream.Next() {
		chunk := stream.Current()
		if err := acc.Accumulate(chunk); err != nil {
			streamErr = err
			break
		}
		if m.chatChunkCallback != nil {
			m.runChatChunkCallback(ctx, &chatRequest, &chunk)
			sawCallerOutput = true
		}
		response, err := buildStreamingPartialResponse(acc.Message(), chunk, m.showToolCallDelta)
		if err != nil {
			streamErr = err
			break
		}
		if response == nil {
			continue
		}
		select {
		case responseChan <- response:
			sawCallerOutput = true
		case <-ctx.Done():
			streamErr = ctx.Err()
			break loop
		}
	}
	if streamErr == nil {
		streamErr = stream.Err()
	}
	if streamErr == nil {
		if !acc.sawMessageStop && !acc.sawCompletionDelta {
			// Quiet scanner EOF without message_stop or a terminal message_delta
			// stop_reason is premature termination.
			streamErr = errors.New("anthropic stream ended without message_stop")
		} else if err := acc.Finalize(); err != nil {
			streamErr = err
		} else {
			finalResponse = buildStreamingFinalResponse(acc.Message())
		}
	}
	if streamErr == nil {
		finalAcc := acc.Message()
		callbackAcc = &finalAcc
	}
	return finalResponse, callbackAcc, streamErr, sawCallerOutput
}

// streamRetryBackoff returns the sleep duration before retry attempt n
// (1-indexed). It doubles for each attempt, capped at streamRetryMaxBackoff.
func (m *Model) streamRetryBackoff(attempt int) time.Duration {
	base := m.streamRetryBaseBackoff
	if base <= 0 {
		base = defaultStreamRetryBaseBackoff
	}
	maxWait := m.streamRetryMaxBackoff
	if maxWait <= 0 {
		maxWait = defaultStreamRetryMaxBackoff
	}
	d := base
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= maxWait {
			return maxWait
		}
	}
	if d > maxWait {
		return maxWait
	}
	return d
}

// streamRetryableErrorPatterns are substrings found in transport-level errors
// that indicate a transient interruption worth retrying. We intentionally
// match on substrings (rather than typed errors) because the Anthropic SDK
// wraps low-level network errors in fmt.Errorf strings; using errors.As on
// those would miss the cases that matter.
var streamRetryableErrorPatterns = []string{
	"connection reset",
	"connection refused",
	"broken pipe",
	"i/o timeout",
	"tls handshake timeout",
	"unexpected eof",
	"http2: server",
	"http2: stream",
	"network is unreachable",
	"server misbehaving",
	"no such host",
	"overloaded",
	"stream ended without message_stop",
}

// streamRetryableHTTPStatusCodes are HTTP status codes worth retrying when they
// appear as isolated tokens in error text (not substrings of longer numbers).
var streamRetryableHTTPStatusCodes = []string{
	"502",
	"503",
	"504",
	"529", // anthropic-specific "overloaded" status code
}

// isStreamRetryableHTTPStatusCode reports whether an HTTP status is transient.
func isStreamRetryableHTTPStatusCode(status int) bool {
	switch status {
	case 502, 503, 504, 529:
		return true
	default:
		return false
	}
}

// isStreamRetryableError returns true when the given streaming-attempt error
// looks like a transient transport/server condition that should be retried.
func isStreamRetryableError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		return isStreamRetryableHTTPStatusCode(apiErr.StatusCode)
	}
	if isStreamRetryableTransportError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, p := range streamRetryableErrorPatterns {
		if strings.Contains(msg, p) {
			return true
		}
	}
	for _, code := range streamRetryableHTTPStatusCodes {
		if containsHTTPStatusContext(msg, code) {
			return true
		}
	}
	return false
}

func isStreamRetryableTransportError(err error) bool {
	if errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// containsHTTPStatusContext reports whether code appears in msg with explicit
// HTTP-status phrasing (not bare port/path numbers in URLs).
func containsHTTPStatusContext(msg, code string) bool {
	if code == "" {
		return false
	}
	markers := []string{
		"status " + code,
		"http status " + code,
		"http " + code + " ",
		": " + code + " ",
	}
	for _, marker := range markers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func isToolUseJSONRepairEnabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	invocation, ok := agent.InvocationFromContext(ctx)
	return ok && jsonrepair.IsToolCallArgumentsJSONRepairEnabled(invocation)
}

type streamingMessageAccumulator struct {
	message             anthropic.Message
	inputDeltaStartedAt []bool
	finalized           bool
	sawMessageStop      bool
	sawCompletionDelta  bool
	repairToolUseJSON   bool
}

func newStreamingMessageAccumulator() *streamingMessageAccumulator {
	return newStreamingMessageAccumulatorWithRepair(false)
}

func newStreamingMessageAccumulatorWithRepair(repair bool) *streamingMessageAccumulator {
	return &streamingMessageAccumulator{repairToolUseJSON: repair}
}

func (a *streamingMessageAccumulator) Message() anthropic.Message {
	if a == nil {
		return anthropic.Message{}
	}
	return a.message
}

func (a *streamingMessageAccumulator) Accumulate(event anthropic.MessageStreamEventUnion) error {
	if a == nil {
		return errors.New("accumulate: cannot accumulate into nil accumulator")
	}
	switch event := event.AsAny().(type) {
	case anthropic.MessageStartEvent:
		a.message = event.Message
		a.inputDeltaStartedAt = make([]bool, len(a.message.Content))
		a.finalized = false
		a.sawMessageStop = false
		a.sawCompletionDelta = false
	case anthropic.MessageDeltaEvent:
		a.message.StopReason = event.Delta.StopReason
		a.message.StopSequence = event.Delta.StopSequence
		a.message.Usage.OutputTokens = event.Usage.OutputTokens
		a.sawCompletionDelta = event.Delta.StopReason != ""
	case anthropic.MessageStopEvent:
		a.sawMessageStop = true
		return a.finalize()
	case anthropic.ContentBlockStartEvent:
		var block anthropic.ContentBlockUnion
		if err := block.UnmarshalJSON([]byte(event.ContentBlock.RawJSON())); err != nil {
			return err
		}
		a.message.Content = append(a.message.Content, block)
		a.inputDeltaStartedAt = append(a.inputDeltaStartedAt, false)
	case anthropic.ContentBlockDeltaEvent:
		block, started, err := a.lastContentBlock()
		if err != nil {
			return fmt.Errorf("received event of type %s but %w", event.Type, err)
		}
		switch delta := event.Delta.AsAny().(type) {
		case anthropic.TextDelta:
			block.Text += delta.Text
		case anthropic.InputJSONDelta:
			appendInputJSONDelta(block, started, delta.PartialJSON)
		case anthropic.ThinkingDelta:
			block.Thinking += delta.Thinking
		case anthropic.SignatureDelta:
			block.Signature += delta.Signature
		case anthropic.CitationsDelta:
			citation := anthropic.TextCitationUnion{}
			if err := citation.UnmarshalJSON([]byte(delta.Citation.RawJSON())); err != nil {
				return fmt.Errorf("could not unmarshal citation delta into citation type: %w", err)
			}
			block.Citations = append(block.Citations, citation)
		}
	case anthropic.ContentBlockStopEvent:
		block, _, err := a.lastContentBlock()
		if err != nil {
			return fmt.Errorf("received event of type %s but %w", event.Type, err)
		}
		// Guard against invalid/partial JSON in tool-use Input fields.
		// Repair runs only when the caller explicitly opted into tool-call
		// JSON repair on the invocation; otherwise invalid/truncated JSON is
		// normalized to {} so truncated arguments are never silently executed.
		if err := refreshContentBlockRawJSONWithPolicy(block, a.repairToolUseJSON); err != nil {
			return fmt.Errorf("error converting content block to JSON: %w", err)
		}
	}
	return nil
}

func (a *streamingMessageAccumulator) Finalize() error {
	if a == nil {
		return nil
	}
	return a.finalize()
}

func (a *streamingMessageAccumulator) lastContentBlock() (*anthropic.ContentBlockUnion, *bool, error) {
	if len(a.message.Content) == 0 {
		return nil, nil, errors.New("no content block")
	}
	last := len(a.message.Content) - 1
	return &a.message.Content[last], &a.inputDeltaStartedAt[last], nil
}

func (a *streamingMessageAccumulator) finalize() error {
	if a == nil || a.finalized {
		return nil
	}
	if err := finalizeStreamingMessageWithPolicy(&a.message, a.repairToolUseJSON); err != nil {
		return err
	}
	a.finalized = true
	return nil
}

func appendInputJSONDelta(block *anthropic.ContentBlockUnion, started *bool, partial string) {
	if block == nil || started == nil || partial == "" {
		return
	}
	if !*started {
		// Treat the first streamed input delta as authoritative to avoid
		// concatenating a complete start-event value with a second JSON value.
		block.Input = bytes.Clone([]byte(partial))
		*started = true
		return
	}
	block.Input = append(block.Input, partial...)
}

func finalizeStreamingMessage(message *anthropic.Message) error {
	return finalizeStreamingMessageWithPolicy(message, false)
}

func finalizeStreamingMessageWithPolicy(message *anthropic.Message, allowRepair bool) error {
	if message == nil {
		return nil
	}
	for i := range message.Content {
		if err := refreshContentBlockRawJSONWithPolicy(&message.Content[i], allowRepair); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return message.UnmarshalJSON(raw)
}

// repairToolUseInputIfNeeded repairs streamed tool_use argument JSON when
// opt-in tool-call JSON repair is enabled.
func repairToolUseInputIfNeeded(block *anthropic.ContentBlockUnion) {
	if block == nil || block.Type != "tool_use" {
		return
	}
	input := bytes.TrimSpace(block.Input)
	if len(input) == 0 {
		block.Input = json.RawMessage("{}")
		return
	}
	if json.Valid(input) {
		return
	}
	repaired, err := jsonrepair.Repair(input)
	if err != nil {
		return
	}
	repaired = bytes.TrimSpace(repaired)
	if json.Valid(repaired) {
		block.Input = json.RawMessage(repaired)
	}
}

func refreshContentBlockRawJSON(block *anthropic.ContentBlockUnion) error {
	return refreshContentBlockRawJSONWithPolicy(block, false)
}

func refreshContentBlockRawJSONWithPolicy(block *anthropic.ContentBlockUnion, allowRepair bool) error {
	if block == nil {
		return nil
	}
	if allowRepair {
		repairToolUseInputIfNeeded(block)
	}
	ensureValidToolInput(block)
	raw, err := json.Marshal(block)
	if err != nil {
		return err
	}
	return block.UnmarshalJSON(raw)
}

// ensureValidToolInput resets a ContentBlockUnion's Input to an empty JSON
// object if it is empty, nil, or contains invalid/partial JSON. This handles
// three cases with Anthropic-compatible proxies:
//  1. "input": null decodes to nil bytes — normalize to {} so the tool call
//     arguments stay valid JSON.
//  2. "input":"null" (the literal JSON null) — json.Valid returns true but
//     null is not a valid tool arguments object, so normalize to {}.
//  3. The stream ends before all input_json_delta events are received, leaving
//     accumulated Input as incomplete JSON.
func ensureValidToolInput(cb *anthropic.ContentBlockUnion) {
	if cb == nil {
		return
	}
	if cb.Type != "tool_use" {
		return
	}
	input := bytes.TrimSpace(cb.Input)
	if len(input) == 0 || string(input) == "null" || !json.Valid(input) {
		cb.Input = json.RawMessage("{}")
	}
}

// buildStreamingPartialResponse builds a partial streaming response for a chunk.
// Returns nil if the chunk should be skipped.
func buildStreamingPartialResponse(acc anthropic.Message,
	chunk anthropic.MessageStreamEventUnion,
	showToolCallDelta bool) (*model.Response, error) {
	now := time.Now()
	response := &model.Response{
		ID:        acc.ID,
		Object:    model.ObjectTypeChatCompletionChunk,
		Created:   now.Unix(),
		Model:     string(acc.Model),
		Timestamp: now,
		Done:      false,
		IsPartial: true,
		Choices: []model.Choice{
			{
				Delta: model.Message{Role: model.RoleAssistant},
			},
		},
	}
	// Branch by event type.
	switch event := chunk.AsAny().(type) {
	case anthropic.ContentBlockDeltaEvent:
		switch delta := event.Delta.AsAny().(type) {
		case anthropic.TextDelta:
			if delta.Text == "" {
				return nil, nil
			}
			response.Choices[0].Delta.Content = delta.Text
		case anthropic.ThinkingDelta:
			if delta.Thinking == "" {
				return nil, nil
			}
			response.Choices[0].Delta.ReasoningContent = delta.Thinking
		case anthropic.InputJSONDelta:
			if !showToolCallDelta || delta.PartialJSON == "" {
				return nil, nil
			}
			block, index, ok := streamingToolCallTarget(acc, event.Index)
			if !ok {
				return nil, nil
			}
			response.Choices[0].Delta.ToolCalls = []model.ToolCall{
				buildStreamingToolCallDelta(block, index, delta.PartialJSON),
			}
		default:
			return nil, nil
		}
	case anthropic.MessageDeltaEvent:
		if event.Delta.StopReason == "" {
			return nil, nil
		}
		finishReason := string(event.Delta.StopReason)
		response.Choices[0].FinishReason = &finishReason
	default:
		return nil, nil
	}
	return response, nil
}

func buildStreamingToolCallDelta(
	block anthropic.ToolUseBlock,
	index int,
	partialJSON string,
) model.ToolCall {
	return model.ToolCall{
		Index: &index,
		ID:    block.ID,
		Type:  functionToolType,
		Function: model.FunctionDefinitionParam{
			Name:      block.Name,
			Arguments: []byte(partialJSON),
		},
	}
}

func streamingToolCallTarget(acc anthropic.Message, contentBlockIndex int64) (anthropic.ToolUseBlock, int, bool) {
	index := int(contentBlockIndex)
	if index < 0 || index >= len(acc.Content) {
		return anthropic.ToolUseBlock{}, 0, false
	}
	toolCallIndex := 0
	for i := 0; i <= index; i++ {
		block, ok := acc.Content[i].AsAny().(anthropic.ToolUseBlock)
		if !ok {
			continue
		}
		if i == index {
			return block, toolCallIndex, true
		}
		toolCallIndex++
	}
	return anthropic.ToolUseBlock{}, 0, false
}

// buildStreamingFinalResponse builds a final streaming response from the accumulator.
func buildStreamingFinalResponse(acc anthropic.Message) *model.Response {
	var (
		accumulatedToolCalls []model.ToolCall
		accumulatedContent   string
		accumulatedReasoning string
		index                int
	)
	// Aggregate all blocks into final assistant message.
	for _, content := range acc.Content {
		switch block := content.AsAny().(type) {
		case anthropic.ToolUseBlock:
			accumulatedToolCalls = append(accumulatedToolCalls, model.ToolCall{
				Index: func() *int { idx := index; index++; return &idx }(),
				Type:  functionToolType,
				ID:    block.ID,
				Function: model.FunctionDefinitionParam{
					Name:      block.Name,
					Arguments: block.Input,
				},
			})
		case anthropic.TextBlock:
			accumulatedContent += block.Text
		case anthropic.ThinkingBlock:
			accumulatedReasoning += block.Thinking
		}
	}
	// Build final response.
	now := time.Now()
	resp := &model.Response{
		Object:  model.ObjectTypeChatCompletion,
		ID:      acc.ID,
		Created: now.Unix(),
		Model:   string(acc.Model),
		Choices: []model.Choice{
			{
				Index: 0,
				Message: model.Message{
					Role:             model.RoleAssistant,
					Content:          accumulatedContent,
					ReasoningContent: accumulatedReasoning,
					ToolCalls:        accumulatedToolCalls,
				},
			},
		},
		Usage: &model.Usage{
			PromptTokens:     int(acc.Usage.InputTokens),
			CompletionTokens: int(acc.Usage.OutputTokens),
			TotalTokens:      int(acc.Usage.InputTokens + acc.Usage.OutputTokens),
			PromptTokensDetails: model.PromptTokensDetails{
				CachedTokens:        int(acc.Usage.CacheReadInputTokens),
				CacheCreationTokens: int(acc.Usage.CacheCreationInputTokens),
				CacheReadTokens:     int(acc.Usage.CacheReadInputTokens),
			},
		},
		Timestamp: now,
		Done:      true,
		IsPartial: false,
	}
	markExclusivePromptCacheAccounting(resp.Usage)
	return resp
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

// convertContentBlock builds a single assistant message from Anthropic content blocks.
func convertContentBlock(contents []anthropic.ContentBlockUnion) model.Message {
	var (
		textBuilder      strings.Builder
		reasoningBuilder strings.Builder
		toolCalls        []model.ToolCall
	)
	for _, content := range contents {
		switch block := content.AsAny().(type) {
		case anthropic.TextBlock:
			textBuilder.WriteString(block.Text)
		case anthropic.ThinkingBlock:
			reasoningBuilder.WriteString(block.Thinking)
		case anthropic.ToolUseBlock:
			toolCall := model.ToolCall{
				Type: functionToolType,
				ID:   block.ID,
				Function: model.FunctionDefinitionParam{
					Name:      block.Name,
					Arguments: block.Input,
				},
			}
			toolCalls = append(toolCalls, toolCall)
		}
	}
	return model.Message{
		Role:             model.RoleAssistant,
		Content:          textBuilder.String(),
		ReasoningContent: reasoningBuilder.String(),
		ToolCalls:        toolCalls,
	}
}

// convertTools maps our tool declarations to Anthropic tool parameters.
func convertTools(tools map[string]tool.Tool) []anthropic.ToolUnionParam {
	var result []anthropic.ToolUnionParam
	for _, t := range toolorder.SortedTools(tools) {
		declaration := t.Declaration()
		effectiveSchemaType := declaration.InputSchema.Type
		// The Anthropic SDK marshals an empty type as "object". Use that
		// effective type when normalizing properties so a typed nil map does
		// not become JSON null for an implicit object schema.
		if effectiveSchemaType == "" {
			effectiveSchemaType = "object"
		}
		properties := declaration.InputSchema.Properties
		// Some Anthropic-compatible endpoints reject null properties for object schemas.
		if effectiveSchemaType == "object" && properties == nil {
			properties = map[string]*tool.Schema{}
		}
		result = append(result, anthropic.ToolUnionParam{
			OfTool: &anthropic.ToolParam{
				Name:        declaration.Name,
				Description: anthropic.String(buildToolDescription(declaration)),
				InputSchema: anthropic.ToolInputSchemaParam{
					Type:       constant.Object(declaration.InputSchema.Type),
					Properties: properties,
					Required:   declaration.InputSchema.Required,
				},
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

// convertMessages builds Anthropic message parameters and system prompts from trpc-agent-go messages.
// Merges consecutive tool results into a single user message and drops empty-content messages.
func convertMessages(messages []model.Message) ([]anthropic.MessageParam, []anthropic.TextBlockParam, error) {
	// Convert messages by role and collect system prompts.
	conversation := make([]anthropic.MessageParam, 0, len(messages))
	systemPrompts := make([]anthropic.TextBlockParam, 0)
	for _, message := range messages {
		switch message.Role {
		case model.RoleSystem:
			converted, err := convertSystemMessageContent(message)
			if err != nil {
				return nil, nil, err
			}
			systemPrompts = append(systemPrompts, converted...)
		case model.RoleAssistant:
			converted, err := convertAssistantMessageContent(message)
			if err != nil {
				return nil, nil, err
			}
			conversation = append(conversation, converted)
		case model.RoleTool:
			conversation = append(conversation, convertToolResult(message))
		case model.RoleUser:
			converted, err := convertUserMessage(message)
			if err != nil {
				return nil, nil, err
			}
			conversation = append(conversation, converted)
		default:
			converted, err := convertUserMessage(message)
			if err != nil {
				return nil, nil, err
			}
			conversation = append(conversation, converted)
		}
	}
	// Merge consecutive tool result messages into a single user message to support parallel tool invocation.
	mergedConversation := conversation[:0]
	isToolResult := func(message anthropic.MessageParam) bool {
		return len(message.Content) > 0 &&
			message.Content[0].OfToolResult != nil &&
			!param.IsOmitted(message.Content[0].OfToolResult)
	}
	for l, r := 0, -1; l < len(conversation); l = r + 1 {
		// Skip empty content messages.
		if len(conversation[l].Content) == 0 {
			r++
			continue
		}
		// Forward non-tool result messages.
		if !isToolResult(conversation[l]) {
			mergedConversation = append(mergedConversation, conversation[l])
			r++
			continue
		}
		// Gather contiguous tool results and wrap into a single user message to support parallel tool invocation.
		blocks := make([]anthropic.ContentBlockParamUnion, 0, len(conversation[l].Content))
		for r+1 < len(conversation) && isToolResult(conversation[r+1]) {
			toolResult := conversation[r+1].Content[0].OfToolResult
			blocks = append(blocks, anthropic.NewToolResultBlock(
				toolResult.ToolUseID,
				toolResult.Content[0].OfText.Text,
				toolResult.IsError.Value,
			))
			r++
		}
		mergedConversation = append(mergedConversation, anthropic.NewUserMessage(blocks...))
	}
	return mergedConversation, systemPrompts, nil
}

// convertUserMessage converts a user message including supported multimodal parts.
func convertUserMessage(message model.Message) (anthropic.MessageParam, error) {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, 1+len(message.ContentParts))
	if message.Content != "" {
		blocks = append(blocks, anthropic.NewTextBlock(message.Content))
	}
	for i, part := range message.ContentParts {
		block, ok, err := convertUserContentPart(part)
		if err != nil {
			return anthropic.MessageParam{}, fmt.Errorf("anthropic: convert user content part %d: %w", i, err)
		}
		if ok {
			blocks = append(blocks, block)
		}
	}
	return anthropic.NewUserMessage(blocks...), nil
}

func convertUserContentPart(part model.ContentPart) (anthropic.ContentBlockParamUnion, bool, error) {
	switch part.Type {
	case model.ContentTypeText:
		if part.Text == nil {
			return anthropic.ContentBlockParamUnion{}, false, nil
		}
		return anthropic.NewTextBlock(*part.Text), true, nil
	case model.ContentTypeImage:
		block, err := convertImageContentPart(part.Image)
		return block, true, err
	case model.ContentTypeFile:
		block, err := convertFileContentPart(part.File)
		return block, true, err
	case model.ContentTypeAudio:
		return anthropic.ContentBlockParamUnion{}, false, fmt.Errorf("audio content is not supported")
	default:
		return anthropic.ContentBlockParamUnion{}, false, fmt.Errorf("unsupported content type %q", part.Type)
	}
}

func convertImageContentPart(image *model.Image) (anthropic.ContentBlockParamUnion, error) {
	if image == nil {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("image payload is nil")
	}
	if imageURL := strings.TrimSpace(image.URL); imageURL != "" {
		if imageURLMediaTypeUnsupported(image) {
			return anthropic.NewTextBlock(imageURLText(image)), nil
		}
		return anthropic.NewImageBlock(anthropic.URLImageSourceParam{URL: imageURL}), nil
	}
	if len(image.Data) == 0 {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("image data is empty")
	}
	mediaType, err := imageMediaType(image.Format, image.Data)
	if err != nil {
		return anthropic.ContentBlockParamUnion{}, err
	}
	return anthropic.NewImageBlockBase64(mediaType, base64.StdEncoding.EncodeToString(image.Data)), nil
}

func imageURLMediaTypeUnsupported(image *model.Image) bool {
	mediaType := normalizeMediaType(image.Format)
	if mediaType == "" {
		mediaType = mediaTypeFromURL(image.URL)
	}
	if mediaType == "" {
		return false
	}
	_, err := normalizeImageMediaType(mediaType)
	return err != nil
}

func imageURLText(image *model.Image) string {
	imageURL := strings.TrimSpace(image.URL)
	format := strings.TrimSpace(image.Format)
	if format == "" {
		return "Image URL: " + imageURL
	}
	return fmt.Sprintf("Image URL (%s): %s", format, imageURL)
}

func convertFileContentPart(file *model.File) (anthropic.ContentBlockParamUnion, error) {
	if file == nil {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("file payload is nil")
	}
	if file.FileID != "" {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("file_id content is not supported")
	}
	if len(file.Data) > 0 {
		mediaType := fileMediaType(file)
		if imageType, err := normalizeImageMediaType(mediaType); err == nil {
			return anthropic.NewImageBlockBase64(imageType, base64.StdEncoding.EncodeToString(file.Data)), nil
		}
		switch mediaType {
		case "application/pdf":
			block := anthropic.NewDocumentBlock(anthropic.Base64PDFSourceParam{
				Data: base64.StdEncoding.EncodeToString(file.Data),
			})
			return applyDocumentTitle(block, file.Name), nil
		case "text/plain":
			block := anthropic.NewDocumentBlock(anthropic.PlainTextSourceParam{
				Data: string(file.Data),
			})
			return applyDocumentTitle(block, file.Name), nil
		default:
			if isTextLikeFileMediaType(mediaType) {
				return anthropic.NewTextBlock(fileDataText(file, mediaType)), nil
			}
			return anthropic.ContentBlockParamUnion{}, fmt.Errorf("unsupported file media type %q", mediaType)
		}
	}
	if fileURL := strings.TrimSpace(file.URL); fileURL != "" {
		mediaType := fileURLMediaType(file)
		if mediaType == "application/pdf" {
			block := anthropic.NewDocumentBlock(anthropic.URLPDFSourceParam{
				URL: fileURL,
			})
			return applyDocumentTitle(block, file.Name), nil
		}
		return anthropic.NewTextBlock(model.FileURLText(file)), nil
	}
	return anthropic.ContentBlockParamUnion{}, fmt.Errorf("file data is empty")
}

func isTextLikeFileMediaType(mediaType string) bool {
	return mediaType != "" && strings.HasPrefix(mediaType, "text/")
}

func fileDataText(file *model.File, mediaType string) string {
	data := string(file.Data)
	name := strings.TrimSpace(file.Name)
	if name != "" && mediaType != "" {
		return fmt.Sprintf("File: %s (%s)\n\n%s", name, mediaType, data)
	}
	if name != "" {
		return fmt.Sprintf("File: %s\n\n%s", name, data)
	}
	if mediaType != "" {
		return fmt.Sprintf("File (%s)\n\n%s", mediaType, data)
	}
	return data
}

func applyDocumentTitle(block anthropic.ContentBlockParamUnion, name string) anthropic.ContentBlockParamUnion {
	if block.OfDocument != nil && strings.TrimSpace(name) != "" {
		block.OfDocument.Title = anthropic.String(name)
	}
	return block
}

func imageMediaType(format string, data []byte) (string, error) {
	if mediaType, err := normalizeImageMediaType(format); err == nil {
		return mediaType, nil
	}
	detected := ""
	if len(data) > 0 {
		detected = http.DetectContentType(data)
	}
	if mediaType, err := normalizeImageMediaType(detected); err == nil {
		return mediaType, nil
	}
	return "", fmt.Errorf("unsupported image format %q", format)
}

func normalizeImageMediaType(value string) (string, error) {
	switch normalizeMediaType(value) {
	case "jpg", "jpeg", ".jpg", ".jpeg", "image/jpeg":
		return "image/jpeg", nil
	case "png", ".png", "image/png":
		return "image/png", nil
	case "gif", ".gif", "image/gif":
		return "image/gif", nil
	case "webp", ".webp", "image/webp":
		return "image/webp", nil
	default:
		return "", fmt.Errorf("unsupported image media type %q", value)
	}
}

func fileMediaType(file *model.File) string {
	if mediaType := normalizeMediaType(file.MimeType); mediaType != "" {
		return mediaType
	}
	if mediaType := mediaTypeFromName(file.Name); mediaType != "" {
		return mediaType
	}
	if len(file.Data) > 0 {
		return normalizeMediaType(http.DetectContentType(file.Data))
	}
	return ""
}

func fileURLMediaType(file *model.File) string {
	if mediaType := normalizeMediaType(file.MimeType); mediaType != "" {
		return mediaType
	}
	if mediaType := mediaTypeFromName(file.Name); mediaType != "" {
		return mediaType
	}
	return mediaTypeFromURL(file.URL)
}

func mediaTypeFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return mediaTypeFromName(u.Path)
}

func mediaTypeFromName(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".pdf":
		return "application/pdf"
	case ".txt":
		return "text/plain"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	}
	return normalizeMediaType(mime.TypeByExtension(filepath.Ext(name)))
}

func normalizeMediaType(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(value); err == nil {
		return mediaType
	}
	mediaType, _, _ := strings.Cut(value, ";")
	return strings.TrimSpace(mediaType)
}

// convertAssistantMessageContent converts an assistant message including tool calls into Anthropic format.
func convertAssistantMessageContent(message model.Message) (anthropic.MessageParam, error) {
	// Append text blocks.
	blocks := make([]anthropic.ContentBlockParamUnion, 0, 1+len(message.ContentParts)+len(message.ToolCalls))
	if message.Content != "" {
		blocks = append(blocks, anthropic.NewTextBlock(message.Content))
	}
	for i, part := range message.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text == nil {
				continue
			}
			blocks = append(blocks, anthropic.NewTextBlock(*part.Text))
		default:
			return anthropic.MessageParam{}, fmt.Errorf("anthropic: assistant content part %d: unsupported content type %q", i, part.Type)
		}
	}
	// Append tool use blocks.
	for _, toolCall := range message.ToolCalls {
		toolUse := anthropic.NewToolUseBlock(
			toolCall.ID,
			decodeToolArguments(toolCall.Function.Arguments),
			toolCall.Function.Name,
		)
		blocks = append(blocks, toolUse)
	}
	return anthropic.NewAssistantMessage(blocks...), nil
}

// decodeToolArguments parses JSON bytes into any, returning an empty object on failure.
func decodeToolArguments(args []byte) any {
	if len(args) == 0 {
		return map[string]any{}
	}
	var decoded any
	if err := json.Unmarshal(args, &decoded); err != nil {
		return map[string]any{}
	}
	return decoded
}

// convertToolResult wraps a tool result into a user message with a ToolResult block.
func convertToolResult(message model.Message) anthropic.MessageParam {
	return anthropic.NewUserMessage(anthropic.NewToolResultBlock(message.ToolID, message.Content, false))
}

// convertSystemMessageContent converts message content to system message content union.
func convertSystemMessageContent(message model.Message) ([]anthropic.TextBlockParam, error) {
	blocks := make([]anthropic.TextBlockParam, 0, 1+len(message.ContentParts))
	if message.Content != "" {
		blocks = append(blocks, anthropic.TextBlockParam{
			Text: message.Content,
		})
	}
	for i, part := range message.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text == nil {
				continue
			}
			blocks = append(blocks, anthropic.TextBlockParam{
				Text: *part.Text,
			})
		default:
			return nil, fmt.Errorf("anthropic: system content part %d: unsupported content type %q", i, part.Type)
		}
	}
	return blocks, nil
}

// markExclusivePromptCacheAccounting declares that Anthropic input_tokens
// exclude cache-read and cache-creation tokens.
func markExclusivePromptCacheAccounting(usage *model.Usage) {
	if usage == nil {
		return
	}
	usage.PromptCacheAccounting = model.PromptCacheAccountingUnspecified
	if usage.PromptTokensDetails != (model.PromptTokensDetails{}) {
		usage.PromptCacheAccounting = model.PromptCacheAccountingExclusive
	}
}
