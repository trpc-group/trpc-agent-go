//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package openai provides OpenAI-compatible model implementations.
package openai

import (
	"context"
	"reflect"
	"time"

	openai "github.com/openai/openai-go"
	openaiopt "github.com/openai/openai-go/option"
	"trpc.group/trpc-go/trpc-agent-go/model"
	imodel "trpc.group/trpc-go/trpc-agent-go/model/internal/model"
)

const (
	// defaultChannelBufferSize is the default channel buffer size.
	defaultChannelBufferSize = 256
	// defaultBatchCompletionWindow is the default batch completion window.
	defaultBatchCompletionWindow = "24h"
)

// ChatRequestCallbackFunc is the function type for the chat request callback.
type ChatRequestCallbackFunc func(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
)

// ChatRequestJSONCallbackFunc is the function type for the chat request
// JSON callback.
type ChatRequestJSONCallbackFunc func(
	ctx context.Context,
	chatRequestJSON []byte,
	marshalErr error,
)

// ChatResponseCallbackFunc is the function type for the chat response callback.
type ChatResponseCallbackFunc func(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
	chatResponse *openai.ChatCompletion,
)

// ChatChunkCallbackFunc is the function type for the chat chunk callback.
type ChatChunkCallbackFunc func(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
	chatChunk *openai.ChatCompletionChunk,
)

// ChatStreamCompleteCallbackFunc is the function type for the chat stream completion callback.
// This callback is invoked when streaming is completely finished (success or error).
type ChatStreamCompleteCallbackFunc func(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
	accumulator *openai.ChatCompletionAccumulator, // nil if streamErr is not nil
	streamErr error, // nil if streaming completed successfully
)

// options contains configuration options for creating a Model.
type options struct {
	// API key for the OpenAI client.
	APIKey string
	// Base URL for the OpenAI client. It is optional for OpenAI-compatible APIs.
	BaseURL string
	// Buffer size for response channels (default: 256)
	ChannelBufferSize int
	// Options for the HTTP client.
	HTTPClientOptions []HTTPClientOption
	// Callback for the chat request.
	ChatRequestCallback ChatRequestCallbackFunc
	// Callback for the marshaled chat request JSON.
	ChatRequestJSONCallback ChatRequestJSONCallbackFunc
	// Callback for the chat response.
	ChatResponseCallback ChatResponseCallbackFunc
	// Callback for the chat chunk.
	ChatChunkCallback ChatChunkCallbackFunc
	// Callback for the chat stream completion.
	ChatStreamCompleteCallback ChatStreamCompleteCallbackFunc
	// ChatTelemetry enables opt-in telemetry for direct model usage.
	ChatTelemetry bool
	// Options for the OpenAI client.
	OpenAIOptions            []openaiopt.RequestOption
	rawOpenAIOptions         bool
	bytePreservingHTTPClient model.HTTPClient
	// Extra fields to be added to the HTTP request body.
	ExtraFields map[string]any
	// Variant for model-specific behavior.
	Variant Variant
	// variantSet tracks whether WithVariant was explicitly provided.
	variantSet bool
	// Batch completion window for batch processing.
	BatchCompletionWindow openai.BatchNewParamsCompletionWindow
	// Batch metadata for batch processing.
	BatchMetadata map[string]string
	// BatchBaseURL overrides the base URL for batch requests (batches/files).
	BatchBaseURL string
	// EnableTokenTailoring enables automatic token tailoring based on model context window.
	EnableTokenTailoring bool
	// TokenCounter count tokens for token tailoring.
	TokenCounter model.TokenCounter
	// TailoringStrategy defines the strategy for token tailoring.
	TailoringStrategy model.TailoringStrategy
	// MaxInputTokens is the max input tokens for token tailoring.
	MaxInputTokens int
	// ContextWindow is the model context window size in tokens.
	ContextWindow int
	// TokenTailoringConfig allows customization of token tailoring parameters.
	TokenTailoringConfig *model.TokenTailoringConfig
	// ShowToolCallDelta controls whether to expose tool call
	// deltas in streaming responses. When true, raw tool_call
	// chunks from the provider will be forwarded via
	// Response.Choices[].Delta.ToolCalls instead of being
	// suppressed until the final aggregated response.
	ShowToolCallDelta bool
	// ReasoningContentBackfill controls whether assistant messages should
	// replay an empty reasoning_content field when the message has no
	// reasoning text.
	ReasoningContentBackfill    bool
	reasoningContentBackfillSet bool
	accumulateChunkUsage        AccumulateChunkUsage
	// OptimizeForCache controls whether to optimize message structure for prompt caching.
	// When enabled, system messages will be moved to the front to improve cache hit rates.
	// OpenAI's prompt caching is automatic and doesn't require explicit cache control,
	// but message ordering affects cache effectiveness.
	OptimizeForCache    bool
	optimizeForCacheSet bool

	// OmitFileContentParts controls whether file content parts are removed
	// from requests sent to the model provider.
	//
	// This can be useful when a provider rejects file inputs in chat messages,
	// while still keeping the file parts in-memory for downstream tools.
	OmitFileContentParts bool

	// textOnlyMessageContent overrides the variant default when set.
	textOnlyMessageContent *bool

	preserveToolsWhenDisabled bool
}

var (
	defaultOptions = options{
		Variant:               VariantOpenAI, // The default variant is VariantOpenAI.
		ChannelBufferSize:     defaultChannelBufferSize,
		BatchCompletionWindow: defaultBatchCompletionWindow,
		TokenCounter:          model.NewSimpleTokenCounter(),
		TokenTailoringConfig: &model.TokenTailoringConfig{
			ProtocolOverheadTokens: imodel.DefaultProtocolOverheadTokens,
			ReserveOutputTokens:    imodel.DefaultReserveOutputTokens,
			SafetyMarginRatio:      imodel.DefaultSafetyMarginRatio,
			InputTokensFloor:       imodel.DefaultInputTokensFloor,
			MaxInputTokensRatio:    imodel.DefaultMaxInputTokensRatio,
		},
		OptimizeForCache: false,
	}
)

// Option is a function that configures an OpenAI model.
type Option func(*options)

// WithPreserveToolsWhenDisabled keeps tool definitions in requests where the
// framework disables tool calls, such as during call-limit finalization.
// The default is false, which omits the definitions in those requests.
//
// When enabled, tools follow the usual request processing. The adapter sets
// tool_choice to "none" after callbacks, extra fields, and SDK JSON options,
// even if the tool list is empty. The legacy functions and function_call
// fields are omitted during finalization.
//
// Enable this only for endpoints verified to honor "none". Preserving tool
// definitions can help reuse the prompt cache. API errors and unexpected tool
// calls follow the existing finalization error path.
func WithPreserveToolsWhenDisabled(enabled bool) Option {
	return func(opts *options) {
		opts.preserveToolsWhenDisabled = enabled
	}
}

// WithAPIKey sets the API key for the OpenAI client.
func WithAPIKey(key string) Option {
	return func(opts *options) {
		opts.APIKey = key
	}
}

// WithBaseURL sets the base URL for the OpenAI client.
func WithBaseURL(url string) Option {
	return func(opts *options) {
		opts.BaseURL = url
	}
}

// WithChannelBufferSize sets the channel buffer size for the OpenAI client.
func WithChannelBufferSize(size int) Option {
	return func(opts *options) {
		if size <= 0 {
			size = defaultChannelBufferSize
		}
		opts.ChannelBufferSize = size
	}
}

// WithChatRequestCallback sets the function to be called before sending a
// chat request. The callback runs synchronously in GenerateContent before
// the response goroutine starts. Start your own goroutine in the callback
// if asynchronous behavior is needed.
func WithChatRequestCallback(fn ChatRequestCallbackFunc) Option {
	return func(opts *options) {
		opts.ChatRequestCallback = fn
	}
}

// WithChatRequestJSONCallback sets the function to be called with the
// marshaled chat request JSON before sending the request.
func WithChatRequestJSONCallback(fn ChatRequestJSONCallbackFunc) Option {
	return func(opts *options) {
		opts.ChatRequestJSONCallback = fn
	}
}

// WithChatResponseCallback sets the function to be called after receiving a chat response.
// Used for non-streaming responses.
// If the callback changes prompt or cache token counts, the resulting model.Usage
// leaves PromptCacheAccounting unspecified so consumers use their legacy fallback.
// Changes only to output counts or other response fields preserve provider accounting.
func WithChatResponseCallback(fn ChatResponseCallbackFunc) Option {
	return func(opts *options) {
		opts.ChatResponseCallback = fn
	}
}

// WithChatChunkCallback sets the function to be called after receiving a chat chunk.
// Used for streaming responses.
func WithChatChunkCallback(fn ChatChunkCallbackFunc) Option {
	return func(opts *options) {
		opts.ChatChunkCallback = fn
	}
}

// WithChatStreamCompleteCallback sets the function to be called when
// streaming is completed. The callback runs synchronously before the
// terminal streaming result is surfaced to the caller.
// Called for both successful and failed streaming completions.
func WithChatStreamCompleteCallback(fn ChatStreamCompleteCallbackFunc) Option {
	return func(opts *options) {
		opts.ChatStreamCompleteCallback = fn
	}
}

// WithChatTelemetry enables chat trace and metric reporting for direct
// model/openai usage.
//
// This option is intended for users who call Model.GenerateContent or
// Model.GenerateContentIter directly. The recommended runner + agent path
// already reports chat telemetry from llmflow. Reusing a model with this
// option enabled inside runner + agent may report duplicate chat telemetry.
func WithChatTelemetry(enabled bool) Option {
	return func(opts *options) {
		opts.ChatTelemetry = enabled
	}
}

// WithReasoningContentBackfill enables replay-time reasoning_content backfill
// for assistant messages that have no reasoning text.
func WithReasoningContentBackfill(enabled bool) Option {
	return func(opts *options) {
		opts.ReasoningContentBackfill = enabled
		opts.reasoningContentBackfillSet = true
	}
}

// WithHTTPClientOptions sets the HTTP client options for the OpenAI client.
func WithHTTPClientOptions(httpOpts ...HTTPClientOption) Option {
	return func(opts *options) {
		opts.HTTPClientOptions = httpOpts
	}
}

// WithOpenAIOptions sets the OpenAI options for the OpenAI client.
// E.g. use its middleware option:
//
//	import (
//		openai "github.com/openai/openai-go"
//		openaiopt "github.com/openai/openai-go/option"
//	)
//
//	WithOpenAIOptions(openaiopt.WithMiddleware(
//		func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
//			// do something
//			return next(req)
//		}
//	)))
func WithOpenAIOptions(openaiOpts ...openaiopt.RequestOption) Option {
	return func(opts *options) {
		opts.OpenAIOptions = append(opts.OpenAIOptions, openaiOpts...)
		opts.rawOpenAIOptions = opts.rawOpenAIOptions || len(openaiOpts) != 0
	}
}

// WithBytePreservingHTTPClient installs a caller-audited HTTP client. Its
// Do implementation and any downstream transport or redirects must send the
// supplied JSON body unchanged. Verification covers the SDK boundary, not
// a custom client, proxy or gateway. A non-nil client replaces the default
// HTTP client factory; nil or a typed nil uses that factory. Raw
// WithOpenAIOptions/WithHTTPClientOptions remain unconfirmed.
func WithBytePreservingHTTPClient(client model.HTTPClient) Option {
	// Preserve the default-client behavior of a nil *http.Client, and
	// apply it to typed nil implementations of the wider Do interface.
	if client != nil {
		value := reflect.ValueOf(client)
		switch value.Kind() {
		case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
			if value.IsNil() {
				client = nil
			}
		}
	}
	return func(opts *options) { opts.bytePreservingHTTPClient = client }
}

// WithBytePreservingMiddleware installs audited SDK middleware. Reading and
// restoring Body is supported, but middleware must call next exactly once
// without changing its body bytes or replacing the response. Final SDK messages
// are independently checked after the middleware before transport.
func WithBytePreservingMiddleware(middleware ...openaiopt.Middleware) Option {
	return func(opts *options) {
		opts.OpenAIOptions = append(opts.OpenAIOptions, openaiopt.WithMiddleware(middleware...))
	}
}

// WithSDKRequestTimeout sets the SDK per-attempt deadline without replacing
// its HTTP transport or mutating the JSON body.
func WithSDKRequestTimeout(timeout time.Duration) Option {
	return func(opts *options) {
		opts.OpenAIOptions = append(opts.OpenAIOptions, openaiopt.WithRequestTimeout(timeout))
	}
}

// WithHeaders appends static HTTP headers to all OpenAI requests.
func WithHeaders(headers map[string]string) Option {
	return func(opts *options) {
		if len(headers) == 0 {
			return
		}
		for k, v := range headers {
			opts.OpenAIOptions = append(opts.OpenAIOptions, openaiopt.WithHeader(k, v))
		}
	}
}

// WithExtraFields sets extra fields to be added to the HTTP request body.
// These fields will be included in every chat completion request.
// E.g.:
//
//	WithExtraFields(map[string]any{
//		"custom_metadata": map[string]string{
//			"session_id": "abc",
//		},
//	})
//
// and "session_id" : "abc" will be added to the HTTP request json body.
func WithExtraFields(extraFields map[string]any) Option {
	return func(opts *options) {
		if opts.ExtraFields == nil {
			opts.ExtraFields = make(map[string]any)
		}
		for k, v := range extraFields {
			opts.ExtraFields[k] = v
		}
	}
}

// WithVariant sets the model variant for specific behavior.
// The default variant is VariantOpenAI.
// Optional variants are:
// - VariantHunyuan: Hunyuan variant with specific file handling.
// - VariantDeepSeek: DeepSeek-compatible request behavior.
// - VariantQwen: Qwen-compatible request behavior.
// - VariantGLM: GLM-compatible request and response behavior.
// - VariantMiniMax: MiniMax-compatible request behavior.
// - VariantKimi: Kimi-compatible request and file behavior.
func WithVariant(variant Variant) Option {
	return func(opts *options) {
		opts.Variant = variant
		opts.variantSet = true
	}
}

// WithOmitFileContentParts controls whether file content parts are removed
// from requests sent to the model provider.
func WithOmitFileContentParts(omit bool) Option {
	return func(opts *options) {
		opts.OmitFileContentParts = omit
	}
}

// WithTextOnlyMessageContent controls whether user message content parts are
// reduced to text-only payloads before sending them to the provider.
func WithTextOnlyMessageContent(enabled bool) Option {
	return func(opts *options) {
		opts.textOnlyMessageContent = &enabled
	}
}

// WithBatchCompletionWindow sets the batch completion window.
func WithBatchCompletionWindow(window openai.BatchNewParamsCompletionWindow) Option {
	return func(opts *options) {
		if window == "" {
			window = defaultBatchCompletionWindow
		}
		opts.BatchCompletionWindow = window
	}
}

// WithBatchMetadata sets the batch metadata.
func WithBatchMetadata(metadata map[string]string) Option {
	return func(opts *options) {
		opts.BatchMetadata = metadata
	}
}

// WithBatchBaseURL sets a base URL override for batch requests (batches/files).
// When set, batch operations will use this base URL via per-request override.
func WithBatchBaseURL(url string) Option {
	return func(opts *options) {
		opts.BatchBaseURL = url
	}
}

// WithEnableTokenTailoring controls automatic message trimming before sending a
// request to the model provider. It is disabled by default.
// Setting WithMaxInputTokens or WithContextWindow alone does not enable trimming.
// When enabled, trimming uses Model.InputTokenBudget, which derives the budget
// from the context window unless a positive WithMaxInputTokens limit is set.
func WithEnableTokenTailoring(enabled bool) Option {
	return func(opts *options) {
		opts.EnableTokenTailoring = enabled
	}
}

// WithMaxInputTokens sets the messages input budget used by Model.InputTokenBudget
// and token tailoring. A non-positive limit derives the budget from the context
// window instead.
// This option does not enable automatic trimming; use
// WithEnableTokenTailoring(true) to apply trimming before provider requests.
// The input budget remains available to other framework consumers when trimming
// is disabled. The default counter and strategy are SimpleTokenCounter and
// MiddleOutStrategy.
func WithMaxInputTokens(limit int) Option {
	return func(opts *options) {
		opts.MaxInputTokens = limit
	}
}

// WithContextWindow sets the model context window size in tokens for this
// model instance.
// This option does not enable automatic trimming; use
// WithEnableTokenTailoring(true) to apply trimming before provider requests.
// The window is also exposed through Model.Info for other framework consumers,
// such as context-threshold summaries, regardless of the trimming setting.
func WithContextWindow(tokens int) Option {
	return func(opts *options) {
		if tokens > 0 {
			opts.ContextWindow = tokens
		}
	}
}

// AccumulateChunkUsage is the function type for accumulating chunk usage.
type AccumulateChunkUsage func(u model.Usage, delta model.Usage) model.Usage

// WithAccumulateChunkTokenUsage sets the function to be called to accumulate chunk token usage.
// The returned PromptCacheAccounting is preserved for subsequent calls and the
// final response. An empty or unknown mode keeps the legacy telemetry fallback;
// the adapter does not infer a mode for custom accumulated usage.
func WithAccumulateChunkTokenUsage(a AccumulateChunkUsage) Option {
	return func(opts *options) {
		opts.accumulateChunkUsage = a
	}
}

func hasUsageTokens(usage model.Usage) bool {
	return usage.PromptTokens != 0 ||
		usage.CompletionTokens != 0 ||
		usage.TotalTokens != 0 ||
		usage.PromptTokensDetails.CachedTokens != 0 ||
		usage.PromptTokensDetails.CacheReadTokens != 0 ||
		usage.PromptTokensDetails.CacheCreationTokens != 0 ||
		usage.CompletionTokensDetails.ReasoningTokens != 0
}

// inverseOpenAISDKAddChunkUsage calculates the inverse of OPENAISKDAddChunkUsage, related to the current openai sdk version
func inverseOpenAISDKAddChunkUsage(u model.Usage, delta model.Usage) model.Usage {
	return model.Usage{
		PromptTokens:     u.PromptTokens - delta.PromptTokens,
		CompletionTokens: u.CompletionTokens - delta.CompletionTokens,
		TotalTokens:      u.TotalTokens - delta.TotalTokens,
		PromptTokensDetails: model.PromptTokensDetails{
			CachedTokens:        int(u.PromptTokensDetails.CachedTokens - delta.PromptTokensDetails.CachedTokens),
			CacheReadTokens:     u.PromptTokensDetails.CacheReadTokens - delta.PromptTokensDetails.CacheReadTokens,
			CacheCreationTokens: u.PromptTokensDetails.CacheCreationTokens - delta.PromptTokensDetails.CacheCreationTokens,
		},
		CompletionTokensDetails: model.CompletionTokensDetails{
			ReasoningTokens: int(u.CompletionTokensDetails.ReasoningTokens - delta.CompletionTokensDetails.ReasoningTokens),
		},
	}
}

// completionUsageToModelUsage converts openai.CompletionUsage to model.Usage.
//
// Besides the OpenAI-standard cached_tokens, the conversion surfaces the prompt
// cache read and cache write counts that providers and gateways report in
// prompt_tokens_details (and top-level usage fallback for cache writes). Those
// counts stay 0 for providers that do not report them.
func completionUsageToModelUsage(usage openai.CompletionUsage) model.Usage {
	cacheReadTokens, cacheCreationTokens := usageCacheTokens(usage)
	return model.Usage{
		PromptTokens:     int(usage.PromptTokens),
		CompletionTokens: int(usage.CompletionTokens),
		TotalTokens:      int(usage.TotalTokens),
		PromptTokensDetails: model.PromptTokensDetails{
			CachedTokens:        int(usage.PromptTokensDetails.CachedTokens),
			CacheReadTokens:     cacheReadTokens,
			CacheCreationTokens: cacheCreationTokens,
		},
		CompletionTokensDetails: model.CompletionTokensDetails{
			ReasoningTokens: int(usage.CompletionTokensDetails.ReasoningTokens),
		},
	}
}

// modelUsageToCompletionUsage converts model.Usage to openai.CompletionUsage.
//
// The prompt cache read and write counts are carried through the same
// prompt_tokens_details extra fields that completionUsageToModelUsage reads,
// so a custom WithAccumulateChunkTokenUsage result keeps them.
func modelUsageToCompletionUsage(usage model.Usage) openai.CompletionUsage {
	converted := openai.CompletionUsage{
		PromptTokens:     int64(usage.PromptTokens),
		CompletionTokens: int64(usage.CompletionTokens),
		TotalTokens:      int64(usage.TotalTokens),
		PromptTokensDetails: openai.CompletionUsagePromptTokensDetails{
			CachedTokens: int64(usage.PromptTokensDetails.CachedTokens),
		},
		CompletionTokensDetails: openai.CompletionUsageCompletionTokensDetails{
			ReasoningTokens: int64(usage.CompletionTokensDetails.ReasoningTokens),
		},
	}
	setUsageCacheTokens(&converted, usage.PromptTokensDetails.CacheReadTokens,
		usage.PromptTokensDetails.CacheCreationTokens)
	return converted
}

// WithTokenCounter sets the TokenCounter used for token tailoring.
// If not provided and token limit is enabled, a SimpleTokenCounter will be used.
func WithTokenCounter(counter model.TokenCounter) Option {
	return func(opts *options) {
		if counter == nil {
			return
		}
		opts.TokenCounter = counter
	}
}

// WithTailoringStrategy sets the TailoringStrategy used for token tailoring.
// If not provided and token limit is enabled, a MiddleOutStrategy will be used.
func WithTailoringStrategy(strategy model.TailoringStrategy) Option {
	return func(opts *options) {
		opts.TailoringStrategy = strategy
	}
}

// WithTokenTailoringConfig sets custom token tailoring budget parameters.
// This allows advanced users to fine-tune the token allocation strategy.
//
// Example:
//
//	openai.WithTokenTailoringConfig(&model.TokenTailoringConfig{
//	    ProtocolOverheadTokens: 1024,
//	    ReserveOutputTokens:    4096,
//	    SafetyMarginRatio:      0.15,
//	})
//
// Note: It is recommended to use the default values unless you have specific
// requirements.
func WithTokenTailoringConfig(config *model.TokenTailoringConfig) Option {
	return func(opts *options) {
		if config == nil {
			return
		}
		if config.ProtocolOverheadTokens <= 0 {
			config.ProtocolOverheadTokens = imodel.DefaultProtocolOverheadTokens
		}
		if config.ReserveOutputTokens <= 0 {
			config.ReserveOutputTokens = imodel.DefaultReserveOutputTokens
		}
		if config.SafetyMarginRatio <= 0 {
			config.SafetyMarginRatio = imodel.DefaultSafetyMarginRatio
		}
		if config.InputTokensFloor <= 0 {
			config.InputTokensFloor = imodel.DefaultInputTokensFloor
		}
		if config.MaxInputTokensRatio <= 0 {
			config.MaxInputTokensRatio = imodel.DefaultMaxInputTokensRatio
		}
		opts.TokenTailoringConfig = config
	}
}

// WithShowToolCallDelta controls whether to expose tool call
// deltas in streaming responses. When enabled, the model will
// forward provider tool_call chunks via Delta.ToolCalls so
// callers can reconstruct arguments incrementally.
func WithShowToolCallDelta(show bool) Option {
	return func(opts *options) {
		opts.ShowToolCallDelta = show
	}
}

// WithOptimizeForCache controls whether to optimize message structure for prompt caching.
// When enabled, system messages will be moved to the front of the message list
// to improve cache hit rates with OpenAI's automatic prompt caching.
//
// OpenAI's prompt caching works automatically and doesn't require explicit cache control,
// but consistent message ordering significantly improves cache effectiveness.
//
// Enable this for:
// - Multi-turn conversations with consistent system prompts
// - Scenarios where system context is reused across requests
//
// Disable this for:
// - Cases where message order must be strictly preserved
// - Testing scenarios requiring deterministic behavior
// - When you want explicit control over message ordering
//
// This option is enabled by default for VariantOpenAI.
//
// Example:
//
//	model := openai.New("gpt-4o",
//	    openai.WithOptimizeForCache(false),  // Disable cache optimization
//	)
func WithOptimizeForCache(optimize bool) Option {
	return func(opts *options) {
		opts.OptimizeForCache = optimize
		opts.optimizeForCacheSet = true
	}
}
