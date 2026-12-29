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
	"bytes"
	"context"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	openai "github.com/openai/openai-go"
	openaiopt "github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/packages/respjson"
	"github.com/openai/openai-go/packages/ssestream"
	"github.com/openai/openai-go/shared"
	"trpc.group/trpc-go/trpc-agent-go/internal/fileref"
	imodelrequest "trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/modeltelemetry"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/statecopy"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolorder"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	imodel "trpc.group/trpc-go/trpc-agent-go/model/internal/model"
	"trpc.group/trpc-go/trpc-agent-go/model/internal/modeltailoring"
	"trpc.group/trpc-go/trpc-agent-go/model/internal/tailoringproof"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	functionToolType string = "function"

	// defaultBatchEndpoint is the default batch endpoint.
	defaultBatchEndpoint = openai.BatchNewParamsEndpointV1ChatCompletions
	//nolint:gosec
	deepSeekAPIKeyName     string = "DEEPSEEK_API_KEY"
	defaultDeepSeekBaseURL string = "https://api.deepseek.com"
	deepSeekAPIHost        string = "api.deepseek.com"

	//nolint:gosec
	qwenAPIKeyName     string = "DASHSCOPE_API_KEY"
	defaultQwenBaseURL string = "https://dashscope.aliyuncs.com/compatible-mode/v1"

	//nolint:gosec
	miniMaxAPIKeyName     string = "MINIMAX_API_KEY"
	defaultMiniMaxBaseURL string = "https://api.minimax.io/v1"
	miniMaxAPIHost        string = "api.minimax.io"
	miniMaxCNAPIHost      string = "api.minimaxi.com"
	miniMaxFileUploadPath string = "/v1/files/upload"
	miniMaxFileDeletePath string = "/v1/files/delete"
	miniMaxFilePurpose           = openai.FilePurpose("video_understanding")

	//nolint:gosec
	kimiAPIKeyName     string = "MOONSHOT_API_KEY"
	defaultKimiBaseURL string = "https://api.moonshot.ai/v1"
	kimiAPIHost        string = "api.moonshot.ai"
	kimiCNAPIHost      string = "api.moonshot.cn"

	//nolint:gosec
	litellmAPIKeyName     string = "LITELLM_API_KEY"
	defaultLiteLLMBaseURL string = "http://localhost:4000/v1"
)

// Variant represents different model variants with specific behaviors.
type Variant string

const (
	// VariantOpenAI is the default OpenAI variant.
	VariantOpenAI Variant = "openai"
	// VariantHunyuan is the Hunyuan variant with specific file handling.
	VariantHunyuan Variant = "hunyuan"
	// VariantDeepSeek is the DeepSeek variant with specific base_url handling.
	// It backfills empty reasoning_content for assistant history messages by
	// default, including when inferred from the default DeepSeek base URL. Use
	// WithReasoningContentBackfill(false) to disable this behavior.
	VariantDeepSeek Variant = "deepseek"
	// VariantQwen is the Qwen variant with specific base_url handling.
	VariantQwen Variant = "qwen"
	// VariantGLM is the GLM OpenAI-compatible variant. Some GLM gateways
	// return the visible final answer in reasoning_content with empty content.
	VariantGLM Variant = "glm"
	// VariantMiniMax is the MiniMax OpenAI-compatible variant.
	VariantMiniMax Variant = "minimax"
	// VariantKimi is the Kimi OpenAI-compatible variant.
	VariantKimi Variant = "kimi"
	// VariantLiteLLM is the LiteLLM OpenAI-compatible variant. LiteLLM is an AI
	// gateway that exposes 100+ LLM providers behind a single OpenAI-compatible
	// API. It defaults to the local LiteLLM proxy endpoint and reads the
	// LITELLM_API_KEY environment variable; override WithBaseURL to target a
	// remote proxy.
	VariantLiteLLM Variant = "litellm"
)

// thinkingValueConvertor converts ThinkingEnabled bool to the variant-specific value.
type thinkingValueConvertor func(enabled bool) any

const thinkingKey = "thinking"

// defaultThinkingValueConvertor returns the bool value as-is.
var defaultThinkingValueConvertor = func(enabled bool) any {
	return enabled
}

// thinkingTypeValueConvertor converts to the nested thinking-toggle format
// used by providers such as DeepSeek v3.2+, Hunyuan, and GLM.
var thinkingTypeValueConvertor = func(enabled bool) any {
	const (
		thinkingTypeEnabled  = "enabled"
		thinkingTypeDisabled = "disabled"
	)
	thinkingType := thinkingTypeDisabled
	if enabled {
		thinkingType = thinkingTypeEnabled
	}
	return map[string]string{"type": thinkingType}
}

// miniMaxThinkingValueConvertor converts to MiniMax's thinking-toggle format.
var miniMaxThinkingValueConvertor = func(enabled bool) any {
	const (
		thinkingTypeAdaptive = "adaptive"
		thinkingTypeDisabled = "disabled"
	)
	thinkingType := thinkingTypeDisabled
	if enabled {
		thinkingType = thinkingTypeAdaptive
	}
	return map[string]string{"type": thinkingType}
}

// variantConfig holds configuration for different variants.
type variantConfig struct {
	// Default file upload path for this variant.
	fileUploadPath   string
	fileDeletionPath string
	// Default file purpose for this variant.
	filePurpose openai.FilePurpose
	// Default HTTP method for file deletion.
	fileDeletionMethod         string
	fileDeletionBodyConvertor  fileDeletionBodyConvertor
	fileDeletionValidator      fileDeletionResponseValidator
	fileUploadRequestConvertor fileUploadRequestConvertor
	fileIDExtractor            fileIDExtractor
	// Whether to skip file type in content parts for this variant.
	skipFileTypeInContent bool
	// Whether user message content must be reduced to text only.
	textOnlyMessageContent bool

	// Default base URL for this variant.
	defaultBaseURL string
	// Default API key name for this variant.
	apiKeyName string
	// Thinking key for this variant.
	thinkingEnabledKey string
	// thinkingValueConvertor converts ThinkingEnabled to variant-specific format.
	thinkingValueConvertor thinkingValueConvertor

	// defaultOptimizeForCache controls the default value for cache optimization
	// when WithOptimizeForCache is not explicitly set.
	defaultOptimizeForCache bool
	// defaultReasoningContentBackfill controls replay-time empty
	// reasoning_content backfill for assistant messages.
	defaultReasoningContentBackfill bool
	// reasoningContentAsContentFallback copies reasoning_content into
	// content only when content is empty and the response has no tool calls.
	reasoningContentAsContentFallback bool
}
type fileDeletionBodyConvertor func(
	body []byte,
	fileID string,
	purpose openai.FilePurpose,
) []byte

// defaultFileDeletionBodyConvertor is the default file deletion body converter.
var defaultFileDeletionBodyConvertor = func(
	body []byte,
	_ string,
	_ openai.FilePurpose,
) []byte {
	return body
}

type fileUploadRequestConvertor func(r *http.Request, file *os.File, fileOpts *FileOptions) (*http.Request, error)
type fileIDExtractor func(file *openai.FileObject) (string, error)
type fileDeletionResponseValidator func(file *openai.FileDeleted) error

func miniMaxFileDeletionBodyConvertor(
	body []byte,
	fileID string,
	purpose openai.FilePurpose,
) []byte {
	if body != nil {
		return body
	}
	id := strings.TrimSpace(fileID)
	parsedID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		id = strconv.Quote(id)
	} else {
		id = strconv.FormatInt(parsedID, 10)
	}
	return []byte(`{"file_id":` + id + `,"purpose":` +
		strconv.Quote(string(purpose)) + `}`)
}

func miniMaxFileIDExtractor(file *openai.FileObject) (string, error) {
	if file == nil {
		return "", fmt.Errorf("minimax file upload returned an empty response")
	}
	if file.ID != "" {
		return file.ID, nil
	}
	nested, ok := file.JSON.ExtraFields["file"]
	if !ok {
		return "", fmt.Errorf("minimax file upload response is missing file")
	}
	var payload struct {
		FileID json.RawMessage `json:"file_id"`
	}
	if err := json.Unmarshal([]byte(nested.Raw()), &payload); err != nil {
		return "", fmt.Errorf("decode minimax file upload response: %w", err)
	}
	rawID := strings.TrimSpace(string(payload.FileID))
	if rawID == "" || rawID == "null" {
		return "", fmt.Errorf("minimax file upload response is missing file_id")
	}
	if strings.HasPrefix(rawID, `"`) {
		var id string
		_ = json.Unmarshal(payload.FileID, &id)
		if strings.TrimSpace(id) == "" {
			return "", fmt.Errorf("minimax file upload response has an empty file_id")
		}
		return id, nil
	}
	if _, err := strconv.ParseInt(rawID, 10, 64); err != nil {
		return "", fmt.Errorf("decode minimax file_id %q: %w", rawID, err)
	}
	return rawID, nil
}

func miniMaxFileDeletionResponseValidator(file *openai.FileDeleted) error {
	if file == nil {
		return fmt.Errorf("minimax file deletion returned an empty response")
	}
	nested, ok := file.JSON.ExtraFields["base_resp"]
	if !ok {
		return fmt.Errorf("minimax file deletion response is missing base_resp")
	}
	var response struct {
		StatusCode int64  `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	}
	if err := json.Unmarshal([]byte(nested.Raw()), &response); err != nil {
		return fmt.Errorf("decode minimax file deletion response: %w", err)
	}
	if response.StatusCode != 0 {
		return fmt.Errorf(
			"minimax file deletion failed with status_code %d: %s",
			response.StatusCode,
			response.StatusMsg,
		)
	}
	return nil
}

// variantConfigs maps variant names to their configurations.
var variantConfigs = map[Variant]variantConfig{
	VariantOpenAI: {
		fileUploadPath:            "/openapi/v1/files",
		filePurpose:               openai.FilePurposeUserData,
		fileDeletionMethod:        http.MethodDelete,
		skipFileTypeInContent:     false,
		fileDeletionBodyConvertor: defaultFileDeletionBodyConvertor,
		thinkingEnabledKey:        model.ThinkingEnabledKey,
		thinkingValueConvertor:    defaultThinkingValueConvertor,
		defaultOptimizeForCache:   true,
	},
	VariantDeepSeek: {
		fileUploadPath:            "/openapi/v1/files",
		filePurpose:               openai.FilePurposeUserData,
		fileDeletionMethod:        http.MethodDelete,
		skipFileTypeInContent:     false,
		textOnlyMessageContent:    true,
		fileDeletionBodyConvertor: defaultFileDeletionBodyConvertor,
		apiKeyName:                deepSeekAPIKeyName,
		defaultBaseURL:            defaultDeepSeekBaseURL,
		// DeepSeek v3.2+ (incl. v4-pro / v4-flash) uses
		// {"thinking": {"type": "enabled"/"disabled"}} format.
		thinkingEnabledKey:              thinkingKey,
		thinkingValueConvertor:          thinkingTypeValueConvertor,
		defaultReasoningContentBackfill: true,
	},
	VariantHunyuan: {
		fileUploadPath:        "/openapi/v1/files/uploads",
		fileDeletionPath:      "/openapi/v1/files",
		filePurpose:           openai.FilePurpose("file-extract"),
		fileDeletionMethod:    http.MethodPost,
		skipFileTypeInContent: true,
		fileDeletionBodyConvertor: func(
			body []byte,
			fileID string,
			_ openai.FilePurpose,
		) []byte {
			if body != nil {
				return body
			}
			return []byte(`{"file_id":"` + fileID + `"}`)
		},
		fileUploadRequestConvertor: func(r *http.Request, file *os.File, fileOpts *FileOptions) (*http.Request, error) {
			// Create multipart form data.
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)
			// Add purpose field.
			if err := writer.WriteField("purpose", string(fileOpts.Purpose)); err != nil {
				return nil, fmt.Errorf("failed to write purpose field: %w", err)
			}
			// Add file field.
			fileInfo, err := file.Stat()
			if err != nil {
				return nil, fmt.Errorf("failed to get file info: %w", err)
			}
			part, err := writer.CreateFormFile("file", fileInfo.Name())
			if err != nil {
				return nil, fmt.Errorf("failed to create form file: %w", err)
			}
			// Reset file position and copy file content.
			if _, err := file.Seek(0, 0); err != nil {
				return nil, fmt.Errorf("failed to reset file position: %w", err)
			}
			if _, err := io.Copy(part, file); err != nil {
				return nil, fmt.Errorf("failed to copy file content: %w", err)
			}
			// Close the writer to finalize the multipart data.
			if err := writer.Close(); err != nil {
				return nil, fmt.Errorf("failed to close multipart writer: %w", err)
			}
			// Set the request body and content type.
			r.Body = io.NopCloser(body)
			r.Header.Set("Content-Type", writer.FormDataContentType())
			r.ContentLength = int64(body.Len())
			return r, nil
		},
		// TokenHub Hunyuan thinking models use
		// {"thinking": {"type": "enabled"/"disabled"}} format.
		thinkingEnabledKey:     thinkingKey,
		thinkingValueConvertor: thinkingTypeValueConvertor,
	},
	VariantQwen: {
		fileUploadPath:            "/openapi/v1/files",
		filePurpose:               openai.FilePurposeUserData,
		fileDeletionMethod:        http.MethodDelete,
		skipFileTypeInContent:     false,
		fileDeletionBodyConvertor: defaultFileDeletionBodyConvertor,
		apiKeyName:                qwenAPIKeyName,
		defaultBaseURL:            defaultQwenBaseURL,
		// refer:https://help.aliyun.com/zh/model-studio/deep-thinking
		thinkingEnabledKey:     model.EnableThinkingKey,
		thinkingValueConvertor: defaultThinkingValueConvertor,
	},
	VariantGLM: {
		fileUploadPath:                    "/openapi/v1/files",
		filePurpose:                       openai.FilePurposeUserData,
		fileDeletionMethod:                http.MethodDelete,
		skipFileTypeInContent:             false,
		fileDeletionBodyConvertor:         defaultFileDeletionBodyConvertor,
		thinkingEnabledKey:                thinkingKey,
		thinkingValueConvertor:            thinkingTypeValueConvertor,
		reasoningContentAsContentFallback: true,
	},
	VariantMiniMax: {
		fileUploadPath:            miniMaxFileUploadPath,
		fileDeletionPath:          miniMaxFileDeletePath,
		filePurpose:               miniMaxFilePurpose,
		fileDeletionMethod:        http.MethodPost,
		skipFileTypeInContent:     false,
		fileDeletionBodyConvertor: miniMaxFileDeletionBodyConvertor,
		fileDeletionValidator:     miniMaxFileDeletionResponseValidator,
		fileIDExtractor:           miniMaxFileIDExtractor,
		apiKeyName:                miniMaxAPIKeyName,
		defaultBaseURL:            defaultMiniMaxBaseURL,
		thinkingEnabledKey:        thinkingKey,
		thinkingValueConvertor:    miniMaxThinkingValueConvertor,
	},
	VariantKimi: {
		filePurpose:               openai.FilePurpose("file-extract"),
		fileDeletionMethod:        http.MethodDelete,
		skipFileTypeInContent:     false,
		fileDeletionBodyConvertor: defaultFileDeletionBodyConvertor,
		apiKeyName:                kimiAPIKeyName,
		defaultBaseURL:            defaultKimiBaseURL,
		thinkingEnabledKey:        thinkingKey,
		thinkingValueConvertor:    thinkingTypeValueConvertor,
	},
	// LiteLLM is an OpenAI-compatible gateway, so it reuses the default OpenAI
	// request/response behavior and only overrides the credential env var and
	// the default (local proxy) base URL.
	VariantLiteLLM: {
		fileUploadPath:            "/openapi/v1/files",
		filePurpose:               openai.FilePurposeUserData,
		fileDeletionMethod:        http.MethodDelete,
		skipFileTypeInContent:     false,
		fileDeletionBodyConvertor: defaultFileDeletionBodyConvertor,
		apiKeyName:                litellmAPIKeyName,
		defaultBaseURL:            defaultLiteLLMBaseURL,
		thinkingEnabledKey:        model.ThinkingEnabledKey,
		thinkingValueConvertor:    defaultThinkingValueConvertor,
		defaultOptimizeForCache:   true,
	},
}

// Model implements the model.Model interface for OpenAI API.
type Model struct {
	client                     openai.Client
	name                       string
	baseURL                    string
	apiKey                     string
	showToolCallDelta          bool
	channelBufferSize          int
	chatRequestCallback        ChatRequestCallbackFunc
	chatRequestJSONCallback    ChatRequestJSONCallbackFunc
	chatResponseCallback       ChatResponseCallbackFunc
	chatChunkCallback          ChatChunkCallbackFunc
	chatStreamCompleteCallback ChatStreamCompleteCallbackFunc
	chatTelemetry              bool
	extraFields                map[string]any
	variant                    Variant
	variantConfig              variantConfig
	reasoningContentBackfill   bool
	batchCompletionWindow      openai.BatchNewParamsCompletionWindow
	batchMetadata              map[string]string
	batchBaseURL               string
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

	accumulateChunkUsage      AccumulateChunkUsage
	optimizeForCache          bool // Optimize message structure for prompt caching
	omitFileContentParts      bool
	preserveToolsWhenDisabled bool
}

// New creates a new OpenAI-like model.
func New(name string, opts ...Option) *Model {
	o := defaultOptions
	for _, opt := range opts {
		opt(&o)
	}
	if !o.variantSet {
		o.Variant = inferVariant(o.BaseURL)
	}

	cfg, cfgOK := variantConfigs[o.Variant]
	if !o.optimizeForCacheSet {
		o.OptimizeForCache = cfgOK && cfg.defaultOptimizeForCache
	}
	if !o.reasoningContentBackfillSet {
		o.ReasoningContentBackfill = cfgOK && cfg.defaultReasoningContentBackfill
	}

	// Set default API key and base URL if not specified.
	if cfgOK {
		if val, ok := os.LookupEnv(cfg.apiKeyName); ok && o.APIKey == "" {
			o.APIKey = val
		}
		if cfg.defaultBaseURL != "" && o.BaseURL == "" {
			o.BaseURL = cfg.defaultBaseURL
		}
	}

	var clientOpts []openaiopt.RequestOption

	if o.APIKey != "" {
		clientOpts = append(clientOpts, openaiopt.WithAPIKey(o.APIKey))
	}

	if o.BaseURL != "" {
		clientOpts = append(clientOpts, openaiopt.WithBaseURL(o.BaseURL))
	}

	clientHTTP := model.DefaultNewHTTPClient(o.HTTPClientOptions...)
	clientOpts = append(clientOpts, openaiopt.WithHTTPClient(clientHTTP))
	clientOpts = append(clientOpts, o.OpenAIOptions...)

	client := openai.NewClient(clientOpts...)

	if o.TailoringStrategy == nil {
		o.TailoringStrategy = model.NewMiddleOutStrategy(o.TokenCounter)
	}
	variantCfg := variantConfigs[o.Variant]
	if o.textOnlyMessageContent != nil {
		variantCfg.textOnlyMessageContent = *o.textOnlyMessageContent
	}

	return &Model{
		client:                     client,
		name:                       name,
		baseURL:                    o.BaseURL,
		apiKey:                     o.APIKey,
		showToolCallDelta:          o.ShowToolCallDelta,
		channelBufferSize:          o.ChannelBufferSize,
		chatRequestCallback:        o.ChatRequestCallback,
		chatRequestJSONCallback:    o.ChatRequestJSONCallback,
		chatResponseCallback:       o.ChatResponseCallback,
		chatChunkCallback:          o.ChatChunkCallback,
		chatStreamCompleteCallback: o.ChatStreamCompleteCallback,
		chatTelemetry:              o.ChatTelemetry,
		extraFields:                o.ExtraFields,
		variant:                    o.Variant,
		variantConfig:              variantCfg,
		reasoningContentBackfill:   o.ReasoningContentBackfill,
		batchCompletionWindow:      o.BatchCompletionWindow,
		batchMetadata:              o.BatchMetadata,
		batchBaseURL:               o.BatchBaseURL,
		enableTokenTailoring:       o.EnableTokenTailoring,
		contextWindow:              o.ContextWindow,
		tokenCounter:               o.TokenCounter,
		tailoringStrategy:          o.TailoringStrategy,
		maxInputTokens:             o.MaxInputTokens,
		protocolOverheadTokens:     o.TokenTailoringConfig.ProtocolOverheadTokens,
		reserveOutputTokens:        o.TokenTailoringConfig.ReserveOutputTokens,
		inputTokensFloor:           o.TokenTailoringConfig.InputTokensFloor,
		outputTokensFloor:          o.TokenTailoringConfig.OutputTokensFloor,
		safetyMarginRatio:          o.TokenTailoringConfig.SafetyMarginRatio,
		maxInputTokensRatio:        o.TokenTailoringConfig.MaxInputTokensRatio,
		accumulateChunkUsage:       o.accumulateChunkUsage,
		optimizeForCache:           o.OptimizeForCache,
		omitFileContentParts:       o.OmitFileContentParts,
		preserveToolsWhenDisabled:  o.preserveToolsWhenDisabled,
	}
}

func inferVariant(baseURL string) Variant {
	if isDeepSeekBaseURL(baseURL) {
		return VariantDeepSeek
	}
	if isMiniMaxBaseURL(baseURL) {
		return VariantMiniMax
	}
	if isKimiBaseURL(baseURL) {
		return VariantKimi
	}
	return VariantOpenAI
}

func isDeepSeekBaseURL(raw string) bool {
	return baseURLMatchesHost(raw, deepSeekAPIHost)
}

func isMiniMaxBaseURL(raw string) bool {
	return baseURLMatchesHost(raw, miniMaxAPIHost, miniMaxCNAPIHost)
}

func isKimiBaseURL(raw string) bool {
	return baseURLMatchesHost(raw, kimiAPIHost, kimiCNAPIHost)
}

func baseURLMatchesHost(raw string, hosts ...string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	for _, host := range hosts {
		if strings.EqualFold(parsed.Hostname(), host) {
			return true
		}
	}
	return false
}

// PreservesToolsWhenDisabled reports whether the flow should retain tool
// definitions when disabling tool calls. The definitions remain visible to
// callbacks, token budgeting, and telemetry; GenerateContent enforces "none".
// Model wrappers must forward this capability to retain this optimization.
// When enabled, this model still enforces "none" and retains tools from its own
// configuration and callbacks even if a wrapper does not forward the capability.
func (m *Model) PreservesToolsWhenDisabled() bool {
	return m.preserveToolsWhenDisabled
}

// Info implements the model.Model interface.
func (m *Model) Info() model.Info {
	return model.Info{
		Name:          m.name,
		ContextWindow: m.contextWindow,
	}
}

// ListModels returns the model IDs advertised by the configured
// OpenAI-compatible endpoint via GET /v1/models. This is primarily useful for
// gateways such as a LiteLLM proxy, where the served models are defined by the
// proxy's own config rather than known ahead of time. When discovery fails or
// returns nothing, the configured model name is returned as a single-element
// fallback so callers always have something usable.
func (m *Model) ListModels(ctx context.Context) ([]string, error) {
	page, err := m.client.Models.List(ctx)
	if err != nil {
		if m.name != "" {
			return []string{m.name}, nil
		}
		return nil, fmt.Errorf("openai: list models: %w", err)
	}
	ids := make([]string, 0, len(page.Data))
	for _, md := range page.Data {
		if md.ID != "" {
			ids = append(ids, md.ID)
		}
	}
	if len(ids) == 0 && m.name != "" {
		return []string{m.name}, nil
	}
	return ids, nil
}

func (m *Model) runChatRequestCallback(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
) {
	if m.chatRequestCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat request callback")
	m.chatRequestCallback(ctx, chatRequest)
}

func (m *Model) runChatRequestJSONCallback(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
) {
	if m.chatRequestJSONCallback == nil {
		return
	}

	var (
		raw []byte
		err error
	)
	if chatRequest != nil {
		raw, err = chatRequest.MarshalJSON()
	}

	defer imodel.RecoverCallbackPanic(
		ctx,
		"chat request json callback",
	)
	m.chatRequestJSONCallback(ctx, raw, err)
}

func (m *Model) runChatResponseCallback(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
	chatResponse *openai.ChatCompletion,
) {
	if m.chatResponseCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat response callback")
	m.chatResponseCallback(ctx, chatRequest, chatResponse)
}

func (m *Model) runChatChunkCallback(
	ctx context.Context,
	chatRequest *openai.ChatCompletionNewParams,
	chatChunk *openai.ChatCompletionChunk,
) {
	if m.chatChunkCallback == nil {
		return
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat chunk callback")
	m.chatChunkCallback(ctx, chatRequest, chatChunk)
}

// prepareChatRequest validates and mutates the request in-place before sending it to the provider.
func (m *Model) prepareChatRequest(
	ctx context.Context,
	request *model.Request,
) (*openai.ChatCompletionNewParams, []openaiopt.RequestOption, error) {
	if request == nil {
		return nil, nil, errors.New("request cannot be nil")
	}
	if err := validateLogprobsConfig(request); err != nil {
		return nil, nil, err
	}
	prepared, changed, err := m.prepareProviderHistory(request.Messages)
	if err != nil {
		return nil, nil, err
	}
	if changed {
		copyRequest := *request
		copyRequest.Messages = prepared
		request = &copyRequest
	}
	rejection := m.preTailoringRejection(ctx, request, changed)
	// Optimize message structure for cache if enabled.
	if m.optimizeForCache {
		before := request.Messages
		request.Messages = m.optimizeMessagesForCache(before)
		if rejection == "" && !reflect.DeepEqual(before, request.Messages) {
			rejection = imodelrequest.PreTailoringMessagesMismatch
		}
	}
	m.applyObservedTokenTailoring(ctx, request, rejection)
	chatRequest, opts := m.buildChatRequestWithToolControl(
		request,
		imodelrequest.ToolsDisabled(ctx) && !m.preserveToolsWhenDisabled,
	)
	return chatRequest, opts, nil
}

func validateLogprobsConfig(request *model.Request) error {
	if request.TopLogprobs == nil {
		return nil
	}
	if request.Logprobs == nil || !*request.Logprobs {
		return errors.New("openai: top_logprobs requires logprobs to be true")
	}
	return nil
}

// GenerateContent implements the model.Model interface.
func (m *Model) GenerateContent(
	ctx context.Context,
	request *model.Request,
) (<-chan *model.Response, error) {
	chatRequest, opts, err := m.prepareChatRequest(ctx, request)
	if err != nil {
		return nil, err
	}
	reporter := modeltelemetry.StartChat(ctx, m, request, m.chatTelemetry)
	// Execute callback synchronously before starting the goroutine
	// to avoid a race where the runner and HTTP handler finish
	// (closing the SSE writer) while the callback is still running.
	m.runChatRequestCallback(ctx, chatRequest)
	if imodelrequest.ToolsDisabled(ctx) {
		opts = m.enforceDisabledTools(chatRequest, opts)
	}
	m.runChatRequestJSONCallback(ctx, chatRequest)
	responseChan := make(chan *model.Response, m.channelBufferSize)
	go func() {
		defer close(responseChan)
		defer reporter.End()
		emit := func(resp *model.Response) bool {
			reporter.TrackResponse(resp)
			select {
			case responseChan <- resp:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if request.Stream {
			m.handleStreamingResponseWithEmitter(ctx, *chatRequest, emit, opts...)
		} else {
			m.handleNonStreamingResponseWithEmitter(ctx, *chatRequest, emit, opts...)
		}
	}()
	return responseChan, nil
}

// markInclusivePromptCacheAccounting declares that Chat Completions
// prompt_tokens include cached and cache-write tokens on a provider response.
func markInclusivePromptCacheAccounting(resp *model.Response) {
	if resp != nil && resp.Usage != nil {
		resp.Usage.PromptCacheAccounting = model.PromptCacheAccountingUnspecified
		if resp.Usage.PromptTokensDetails != (model.PromptTokensDetails{}) {
			resp.Usage.PromptCacheAccounting = model.PromptCacheAccountingInclusive
		}
	}
}

// GenerateContentIter implements the model.IterModel interface.
func (m *Model) GenerateContentIter(
	ctx context.Context,
	request *model.Request,
) (model.Seq[*model.Response], error) {
	chatRequest, opts, err := m.prepareChatRequest(ctx, request)
	if err != nil {
		return nil, err
	}
	return func(yield func(*model.Response) bool) {
		reporter := modeltelemetry.StartChat(ctx, m, request, m.chatTelemetry)
		defer reporter.End()
		callOpts := opts
		m.runChatRequestCallback(ctx, chatRequest)
		if imodelrequest.ToolsDisabled(ctx) {
			callOpts = m.enforceDisabledTools(chatRequest, callOpts)
		}
		m.runChatRequestJSONCallback(ctx, chatRequest)
		emit := func(resp *model.Response) bool {
			if ctx.Err() != nil {
				return false
			}
			reporter.TrackResponse(resp)
			return yield(resp)
		}
		if request.Stream {
			m.handleStreamingResponseWithEmitter(ctx, *chatRequest, emit, callOpts...)
			return
		}
		m.handleNonStreamingResponseWithEmitter(ctx, *chatRequest, emit, callOpts...)
	}, nil
}

// optimizeMessagesForCache reorders messages to improve cache hit rates.
// System messages are moved to the front as they are most likely to be cached.
func (m *Model) optimizeMessagesForCache(messages []model.Message) []model.Message {
	if len(messages) == 0 {
		return messages
	}

	var systemMsgs, otherMsgs []model.Message

	for _, msg := range messages {
		if msg.Role == model.RoleSystem {
			systemMsgs = append(systemMsgs, msg)
		} else {
			otherMsgs = append(otherMsgs, msg)
		}
	}

	// If no reordering needed, return original
	if len(systemMsgs) == 0 {
		return messages
	}

	// System messages first, then other messages
	return append(systemMsgs, otherMsgs...)
}

// applyTokenTailoring performs best-effort token tailoring if configured.
// It uses the token tailoring strategy defined in imodel package.
func (m *Model) applyTokenTailoring(ctx context.Context, request *model.Request) {
	m.applyObservedTokenTailoring(ctx, request, preTailoringNotRequested)
}

func (m *Model) applyObservedTokenTailoring(ctx context.Context, request *model.Request, rejection string) {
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
	var overBudgetInputTokens int
	var normalizedOnly bool
	before := statecopy.Messages(request.Messages)
	defer func() {
		unchanged := reflect.DeepEqual(before, request.Messages)
		if unchanged && overBudgetInputTokens == 0 {
			return
		}
		record := imodelrequest.TokenTailoringRecord{
			Provider: "openai.Model", MaxInputTokens: maxInputTokens,
			BeforeMessages: len(before), AfterMessages: len(request.Messages),
			OverBudgetInputTokens: overBudgetInputTokens, Unchanged: unchanged,
			NormalizedOnly: normalizedOnly,
		}
		if rejection != preTailoringNotRequested {
			record.PreTailoringRejection = rejection
		}
		imodelrequest.RecordTokenTailoring(ctx, record)
	}()

	// Apply token tailoring.
	tailoringCtx := ctx
	// Only the exact built-in strategy owns this budget check. An arbitrary
	// wrapper may pass different input to its embedded MiddleOut.
	if _, builtIn := m.tailoringStrategy.(*model.MiddleOutStrategy); builtIn {
		observer := tailoringproof.Observer{OverBudget: func(n int) { overBudgetInputTokens = n }}
		if rejection == "" {
			observer.Normalized = func() { normalizedOnly = true }
		}
		tailoringCtx = tailoringproof.WithObserver(ctx, observer)
	}
	tailored, err := m.tailoringStrategy.TailorMessages(tailoringCtx, request.Messages, maxInputTokens)
	if err != nil {
		normalizedOnly = false
		if len(tailored) > 0 {
			log.WarnContext(
				ctx,
				"token tailoring returned best-effort messages in openai.Model",
				err,
			)
			modeltailoring.ApplyResult(
				ctx, "openai.Model", request, tailored,
			)
			return
		}
		log.WarnContext(
			ctx,
			"token tailoring failed in openai.Model",
			err,
		)
		return
	}

	if !modeltailoring.ApplyResult(ctx, "openai.Model", request, tailored) {
		normalizedOnly = false
	}
}

// InputTokenBudget returns the same input budget used by token tailoring.
func (m *Model) InputTokenBudget(ctx context.Context, request *model.Request) int {
	maxInputTokens := m.maxInputTokens
	outputReserveTokens := m.effectiveOutputReserveTokens(request)
	contextWindow := m.contextWindow
	if contextWindow <= 0 {
		contextWindow = imodel.ResolveContextWindow(m.name)
	}
	autoBudget := maxInputTokens <= 0
	if autoBudget {
		if m.protocolOverheadTokens > 0 || m.reserveOutputTokens > 0 {
			maxInputTokens = imodel.CalculateMaxInputTokensWithParams(
				contextWindow,
				m.protocolOverheadTokens,
				outputReserveTokens,
				m.inputTokensFloor,
				m.safetyMarginRatio,
				m.maxInputTokensRatio,
			)
		} else {
			maxInputTokens = imodel.CalculateMaxInputTokensWithParams(
				contextWindow,
				imodel.DefaultProtocolOverheadTokens,
				outputReserveTokens,
				imodel.DefaultInputTokensFloor,
				imodel.DefaultSafetyMarginRatio,
				imodel.DefaultMaxInputTokensRatio,
			)
		}
	}

	maxInputTokens = min(
		maxInputTokens,
		m.hardInputBudget(contextWindow, outputReserveTokens),
	)
	if autoBudget {
		var tools map[string]tool.Tool
		if request != nil {
			tools = request.Tools
		}
		maxInputTokens = max(
			maxInputTokens-m.estimateToolsTokens(ctx, tools),
			0,
		)
	}
	return maxInputTokens
}

func (m *Model) effectiveOutputReserveTokens(request *model.Request) int {
	reserve := m.reserveOutputTokens
	if reserve <= 0 {
		reserve = imodel.DefaultReserveOutputTokens
	}
	if request == nil {
		return reserve
	}
	if request.MaxTokens != nil {
		if mt := imodel.ClampMaxTokensForModel(m.name, request.MaxTokens); mt != nil && *mt > reserve {
			reserve = *mt
		}
	}
	if request.ThinkingTokens != nil && *request.ThinkingTokens > reserve {
		reserve = *request.ThinkingTokens
	}
	return reserve
}

func (m *Model) hardInputBudget(contextWindow, outputReserveTokens int) int {
	protocolOverheadTokens := m.protocolOverheadTokens
	if protocolOverheadTokens <= 0 {
		protocolOverheadTokens = imodel.DefaultProtocolOverheadTokens
	}
	safetyMarginRatio := m.safetyMarginRatio
	if safetyMarginRatio <= 0 {
		safetyMarginRatio = imodel.DefaultSafetyMarginRatio
	}
	safetyMargin := int(float64(contextWindow) * safetyMarginRatio)
	return max(contextWindow-outputReserveTokens-protocolOverheadTokens-safetyMargin, 0)
}

func (m *Model) estimateToolsTokens(
	ctx context.Context,
	tools map[string]tool.Tool,
) int {
	if len(tools) == 0 || m.tokenCounter == nil {
		return 0
	}
	converted := m.convertTools(tools)
	if len(converted) == 0 {
		return 0
	}
	raw, err := json.Marshal(converted)
	if err != nil {
		log.WarnContext(ctx, "failed to marshal tools for token tailoring", err)
		return 0
	}
	tokens, err := m.tokenCounter.CountTokens(ctx, model.Message{
		Role:    model.RoleSystem,
		Content: string(raw),
	})
	if err != nil {
		log.WarnContext(ctx, "failed to count tools tokens for token tailoring", err)
		return 0
	}
	return tokens
}

// buildChatRequest converts our Request to OpenAI request params and options.
func (m *Model) buildChatRequest(request *model.Request) (*openai.ChatCompletionNewParams, []openaiopt.RequestOption) {
	return m.buildChatRequestWithToolControl(request, false)
}

func (m *Model) buildChatRequestWithToolControl(
	request *model.Request,
	disableToolFields bool,
) (*openai.ChatCompletionNewParams, []openaiopt.RequestOption) {
	chatRequest := &openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(m.name),
		Messages: m.convertMessages(request.Messages),
		Tools:    m.convertTools(request.Tools),
	}

	// Set response_format for native structured outputs when requested.
	if request.StructuredOutput != nil &&
		request.StructuredOutput.Type == model.StructuredOutputJSONSchema &&
		request.StructuredOutput.JSONSchema != nil {
		js := request.StructuredOutput.JSONSchema
		if m.variant == VariantDeepSeek {
			jsonObject := shared.NewResponseFormatJSONObjectParam()
			chatRequest.ResponseFormat = openai.ChatCompletionNewParamsResponseFormatUnion{
				OfJSONObject: &jsonObject,
			}
		} else {
			chatRequest.ResponseFormat = openai.ChatCompletionNewParamsResponseFormatUnion{
				OfJSONSchema: &shared.ResponseFormatJSONSchemaParam{
					JSONSchema: shared.ResponseFormatJSONSchemaJSONSchemaParam{
						Name:        js.Name,
						Schema:      js.Schema,
						Strict:      openai.Bool(js.Strict),
						Description: openai.String(js.Description),
					},
				},
			}
		}
		if len(request.Tools) > 0 {
			// Parallel tool calls can interfere with strict JSON schema
			// output.
			chatRequest.ParallelToolCalls = openai.Bool(false)
		}
	}

	if mt := imodel.ClampMaxTokensForModel(m.name, request.MaxTokens); mt != nil {
		if m.variant == VariantDeepSeek {
			// DeepSeek's Chat Completions API documents max_tokens as the
			// output limit: https://api-docs.deepseek.com/api/create-chat-completion.
			chatRequest.MaxTokens = openai.Int(int64(*mt))
		} else {
			// max_tokens is deprecated and incompatible with OpenAI o-series
			// models. Use max_completion_tokens for other variants.
			chatRequest.MaxCompletionTokens = openai.Int(int64(*mt))
		}
	}
	if request.Temperature != nil {
		chatRequest.Temperature = openai.Float(*request.Temperature)
	}
	if request.TopP != nil {
		chatRequest.TopP = openai.Float(*request.TopP)
	}
	if len(request.Stop) > 0 {
		// Use the first stop string for simplicity.
		chatRequest.Stop = openai.ChatCompletionNewParamsStopUnion{
			OfString: openai.String(request.Stop[0]),
		}
	}
	if request.PresencePenalty != nil {
		chatRequest.PresencePenalty = openai.Float(*request.PresencePenalty)
	}
	if request.FrequencyPenalty != nil {
		chatRequest.FrequencyPenalty = openai.Float(*request.FrequencyPenalty)
	}
	if request.Logprobs != nil {
		chatRequest.Logprobs = openai.Bool(*request.Logprobs)
	}
	if request.TopLogprobs != nil {
		chatRequest.TopLogprobs = openai.Int(int64(*request.TopLogprobs))
	}
	if request.ReasoningEffort != nil {
		chatRequest.ReasoningEffort = shared.ReasoningEffort(*request.ReasoningEffort)
	}
	opts := m.buildThinkingOption(request)
	// Add model-level extra fields to the request.
	for key, value := range imodelrequest.FilterToolControlFields(
		m.extraFields,
		disableToolFields,
	) {
		opts = append(opts, openaiopt.WithJSONSet(key, value))
	}
	// Add request-level extra fields after model-level fields so they take precedence.
	for key, value := range imodelrequest.FilterToolControlFields(
		request.ExtraFields,
		disableToolFields,
	) {
		opts = append(opts, openaiopt.WithJSONSet(key, value))
	}
	// Add request-level headers after model-level client options so they take precedence.
	for key, value := range request.Headers {
		opts = append(opts, openaiopt.WithHeader(key, value))
	}

	// Add streaming options if needed.
	if request.Stream {
		chatRequest.StreamOptions = openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: openai.Bool(true),
		}
	}
	return chatRequest, appendToolControlDeleteOptions(
		opts,
		disableToolFields,
	)
}

func appendToolControlDeleteOptions(
	opts []openaiopt.RequestOption,
	enabled bool,
) []openaiopt.RequestOption {
	if !enabled {
		return opts
	}
	for _, key := range []string{
		"tools",
		"tool_choice",
		"parallel_tool_calls",
		"function_call",
		"functions",
	} {
		opts = append(opts, openaiopt.WithJSONDel(key))
	}
	return opts
}

func (m *Model) enforceDisabledTools(
	request *openai.ChatCompletionNewParams,
	opts []openaiopt.RequestOption,
) []openaiopt.RequestOption {
	if !m.preserveToolsWhenDisabled {
		disableChatRequestTools(request)
		return opts
	}
	request.ToolChoice = openai.ChatCompletionToolChoiceOptionUnionParam{
		OfAuto: openai.String("none"),
	}
	request.FunctionCall = openai.ChatCompletionNewParamsFunctionCallUnion{}
	request.Functions = nil
	// Apply the controls after client options, ExtraFields, and callback metadata.
	return append(opts,
		openaiopt.WithJSONDel("function_call"),
		openaiopt.WithJSONDel("functions"),
		openaiopt.WithJSONSet("tool_choice", "none"),
	)
}

func disableChatRequestTools(request *openai.ChatCompletionNewParams) {
	if request == nil {
		return
	}
	request.Tools = nil
	request.ToolChoice = openai.ChatCompletionToolChoiceOptionUnionParam{}
	request.ParallelToolCalls = param.Opt[bool]{}
	request.FunctionCall = openai.ChatCompletionNewParamsFunctionCallUnion{}
	request.Functions = nil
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

// buildThinkingOption converts our Request to OpenAI request RequestOption.
//
// Note on default behavior: when request.ThinkingEnabled is nil, this function
// does not emit any thinking-toggle field in the outgoing request. The
// upstream provider then applies its server-side default (e.g. DeepSeek v4
// defaults to thinking "enabled"). Callers that want a deterministic on/off
// behavior must set ThinkingEnabled explicitly.
func (m *Model) buildThinkingOption(request *model.Request) []openaiopt.RequestOption {
	var opts []openaiopt.RequestOption
	if request.ThinkingTokens != nil {
		opts = append(opts, openaiopt.WithJSONSet(model.ThinkingTokensKey, *request.ThinkingTokens))
	}
	if request.ThinkingEnabled == nil {
		return opts
	}
	// Use variant-specific key and value convertor.
	cfg := m.variantConfig
	key := cfg.thinkingEnabledKey
	if key == "" {
		key = model.ThinkingEnabledKey
	}
	convertor := cfg.thinkingValueConvertor
	if convertor == nil {
		convertor = defaultThinkingValueConvertor
	}
	opts = append(opts, openaiopt.WithJSONSet(key, convertor(*request.ThinkingEnabled)))
	return opts
}

// shouldBackfillReasoningContent reports whether replay should emit
// model.ReasoningContentKey as an empty string for assistant messages. Some
// providers require the key to be present for every assistant message in
// thinking mode even when no reasoning text was returned.
func (m *Model) shouldBackfillReasoningContent(
	msg model.Message,
) bool {
	return m.reasoningContentBackfill &&
		msg.Role == model.RoleAssistant &&
		msg.ReasoningContent == "" &&
		(msg.Content != "" || len(msg.ContentParts) > 0 || len(msg.ToolCalls) > 0)
}

// convertMessages converts our Message format to OpenAI's format.
func (m *Model) convertMessages(messages []model.Message) []openai.ChatCompletionMessageParamUnion {
	result := make([]openai.ChatCompletionMessageParamUnion, len(messages))

	for i, msg := range messages {
		toUserMessage := func() openai.ChatCompletionMessageParamUnion {
			content, extraFields := m.convertUserMessageContent(msg)
			userMessage := &openai.ChatCompletionUserMessageParam{
				Content: content,
			}
			if m.variantConfig.skipFileTypeInContent {
				userMessage.SetExtraFields(extraFields)
			}
			return openai.ChatCompletionMessageParamUnion{
				OfUser: userMessage,
			}
		}
		switch msg.Role {
		case model.RoleSystem:
			result[i] = openai.ChatCompletionMessageParamUnion{
				OfSystem: &openai.ChatCompletionSystemMessageParam{
					Content: m.convertSystemMessageContent(msg),
				},
			}
		case model.RoleAssistant:
			assistantMsg := &openai.ChatCompletionAssistantMessageParam{
				Content:   m.convertAssistantMessageContent(msg),
				ToolCalls: m.convertToolCalls(msg.ToolCalls),
			}
			// Pass reasoning_content to API if present, or when provider replay
			// requires the field for assistant history in thinking mode.
			if msg.ReasoningContent != "" ||
				m.shouldBackfillReasoningContent(msg) {
				assistantMsg.SetExtraFields(map[string]any{
					model.ReasoningContentKey: msg.ReasoningContent,
				})
			}
			result[i] = openai.ChatCompletionMessageParamUnion{
				OfAssistant: assistantMsg,
			}
		case model.RoleTool:
			result[i] = openai.ChatCompletionMessageParamUnion{
				OfTool: &openai.ChatCompletionToolMessageParam{
					Content: openai.ChatCompletionToolMessageParamContentUnion{
						OfString: openai.String(msg.Content),
					},
					ToolCallID: msg.ToolID,
				},
			}
		case model.RoleUser:
			result[i] = toUserMessage()
		default: // Default to user message if role is unknown.
			result[i] = toUserMessage()
		}
	}

	return result
}

// convertSystemMessageContent converts message content to system message content union.
func (m *Model) convertSystemMessageContent(msg model.Message) openai.ChatCompletionSystemMessageParamContentUnion {
	if len(msg.ContentParts) == 0 && msg.Content != "" {
		return openai.ChatCompletionSystemMessageParamContentUnion{
			OfString: openai.String(msg.Content),
		}
	}
	// Convert content parts to OpenAI content parts.
	var contentParts []openai.ChatCompletionContentPartTextParam
	if msg.Content != "" {
		contentParts = append(contentParts, openai.ChatCompletionContentPartTextParam{
			Text: msg.Content,
		})
	}
	for _, part := range msg.ContentParts {
		if part.Type == model.ContentTypeText && part.Text != nil {
			contentParts = append(contentParts, openai.ChatCompletionContentPartTextParam{
				Text: *part.Text,
			})
		}
	}
	return openai.ChatCompletionSystemMessageParamContentUnion{
		OfArrayOfContentParts: contentParts,
	}
}

// convertUserMessageContent converts a message into an OpenAI user
// message content union.
func (m *Model) convertUserMessageContent(
	msg model.Message,
) (openai.ChatCompletionUserMessageParamContentUnion, map[string]any) {
	// If there are no content parts and Content is not empty, return as string.
	if len(msg.ContentParts) == 0 && msg.Content != "" {
		return openai.ChatCompletionUserMessageParamContentUnion{
			OfString: openai.String(msg.Content),
		}, nil
	}

	fileHint := m.userFileHint(msg)
	contentParts := make(
		[]openai.ChatCompletionContentPartUnionParam,
		0,
		len(msg.ContentParts)+2,
	)
	if msg.Content != "" {
		contentParts = append(contentParts, userTextPart(msg.Content))
	}
	if fileHint != "" {
		contentParts = append(contentParts, userTextPart(fileHint))
	}
	if omittedHint := m.omittedContentHint(msg.ContentParts); omittedHint != "" {
		contentParts = append(contentParts, userTextPart(omittedHint))
	}
	extraFields := m.appendUserContentParts(&contentParts, msg.ContentParts)

	if strings.TrimSpace(msg.Content) == "" &&
		fileHint != "" &&
		onlyFileContentParts(msg.ContentParts) {
		return openai.ChatCompletionUserMessageParamContentUnion{
			OfArrayOfContentParts: contentParts,
		}, extraFields
	}

	if content, ok := singleUserContentString(
		msg.Content,
		fileHint,
		contentParts,
		extraFields,
	); ok {
		return openai.ChatCompletionUserMessageParamContentUnion{
			OfString: openai.String(content),
		}, nil
	}

	return openai.ChatCompletionUserMessageParamContentUnion{
		OfArrayOfContentParts: contentParts,
	}, extraFields
}

func (m *Model) userFileHint(msg model.Message) string {
	if strings.TrimSpace(msg.Content) != "" {
		return ""
	}
	if !m.omitFileContentParts &&
		!m.variantConfig.skipFileTypeInContent &&
		!onlyInternalFileContentParts(msg.ContentParts) {
		return ""
	}
	if !onlyFileContentParts(msg.ContentParts) {
		return ""
	}
	return fileHintForContentParts(msg.ContentParts)
}

func onlyFileContentParts(parts []model.ContentPart) bool {
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if part.Type != model.ContentTypeFile {
			return false
		}
	}
	return true
}

func onlyInternalFileContentParts(parts []model.ContentPart) bool {
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if part.Type != model.ContentTypeFile || part.File == nil {
			return false
		}
		if !isInternalOnlyFile(part.File) {
			return false
		}
	}
	return true
}

func fileURLFallbackText(file *model.File) string {
	if file == nil ||
		strings.TrimSpace(file.URL) == "" ||
		len(file.Data) != 0 ||
		isProviderFileID(file.FileID) {
		return ""
	}
	return model.FileURLText(file)
}

func userTextPart(text string) openai.ChatCompletionContentPartUnionParam {
	return openai.ChatCompletionContentPartUnionParam{
		OfText: &openai.ChatCompletionContentPartTextParam{
			Text: text,
		},
	}
}

func appendFileURLFallbackText(
	dst *[]openai.ChatCompletionContentPartUnionParam,
	file *model.File,
) bool {
	text := fileURLFallbackText(file)
	if text == "" {
		return false
	}
	*dst = append(*dst, userTextPart(text))
	return true
}

func (m *Model) appendUserContentParts(
	dst *[]openai.ChatCompletionContentPartUnionParam,
	parts []model.ContentPart,
) map[string]any {
	var extraFields map[string]any
	for _, part := range parts {
		if part.Type == model.ContentTypeFile &&
			m.omitFileContentParts {
			continue
		}
		if part.Type == model.ContentTypeFile &&
			part.File != nil &&
			isInternalOnlyFile(part.File) {
			continue
		}
		if m.variantConfig.textOnlyMessageContent &&
			part.Type != model.ContentTypeText {
			if part.Type == model.ContentTypeFile {
				appendFileURLFallbackText(dst, part.File)
			}
			continue
		}
		if part.Type == model.ContentTypeFile &&
			m.variantConfig.skipFileTypeInContent {
			if appendFileURLFallbackText(dst, part.File) {
				continue
			}
			extraFields = appendFileID(extraFields, part)
			continue
		}
		contentPart := m.convertContentPart(part)
		if contentPart == nil {
			continue
		}
		*dst = append(*dst, *contentPart)
	}
	return extraFields
}

func (m *Model) omittedContentHint(parts []model.ContentPart) string {
	var imageCount, audioCount, videoCount, fileCount int
	for _, part := range parts {
		switch part.Type {
		case model.ContentTypeImage:
			if m.variantConfig.textOnlyMessageContent {
				imageCount++
			}
		case model.ContentTypeAudio:
			if m.variantConfig.textOnlyMessageContent ||
				(part.Audio != nil && part.Audio.URL != "") {
				audioCount++
			}
		case model.ContentTypeVideo:
			if m.variantConfig.textOnlyMessageContent || part.Video != nil {
				videoCount++
			}
		case model.ContentTypeFile:
			if !m.variantConfig.textOnlyMessageContent {
				continue
			}
			if fileURLFallbackText(part.File) != "" {
				continue
			}
			fileCount++
		}
	}
	return omittedAttachmentHint(imageCount, audioCount, videoCount, fileCount)
}

func omittedAttachmentHint(
	imageCount int,
	audioCount int,
	videoCount int,
	fileCount int,
) string {
	const (
		omittedHintPrefix  = "Omitted non-text attachments for this provider: "
		omittedHintSuffix  = "."
		omittedImageSingle = "1 image"
		omittedImagePlural = "%d images"
		omittedAudioSingle = "1 audio clip"
		omittedAudioPlural = "%d audio clips"
		omittedVideoSingle = "1 video"
		omittedVideoPlural = "%d videos"
		omittedFileSingle  = "1 file"
		omittedFilePlural  = "%d files"
	)

	parts := make([]string, 0, 4)
	if imageCount == 1 {
		parts = append(parts, omittedImageSingle)
	} else if imageCount > 1 {
		parts = append(parts, fmt.Sprintf(omittedImagePlural, imageCount))
	}
	if audioCount == 1 {
		parts = append(parts, omittedAudioSingle)
	} else if audioCount > 1 {
		parts = append(parts, fmt.Sprintf(omittedAudioPlural, audioCount))
	}
	if videoCount == 1 {
		parts = append(parts, omittedVideoSingle)
	} else if videoCount > 1 {
		parts = append(parts, fmt.Sprintf(omittedVideoPlural, videoCount))
	}
	if fileCount == 1 {
		parts = append(parts, omittedFileSingle)
	} else if fileCount > 1 {
		parts = append(parts, fmt.Sprintf(omittedFilePlural, fileCount))
	}
	if len(parts) == 0 {
		return ""
	}
	return omittedHintPrefix + strings.Join(parts, ", ") + omittedHintSuffix
}

func appendFileID(
	extraFields map[string]any,
	part model.ContentPart,
) map[string]any {
	if part.File == nil || !isProviderFileID(part.File.FileID) {
		return extraFields
	}
	const fileIDsKey = "file_ids"
	if extraFields == nil {
		extraFields = make(map[string]any)
	}
	fileIDs, ok := extraFields[fileIDsKey].([]string)
	if !ok {
		fileIDs = []string{}
	}
	fileIDs = append(fileIDs, part.File.FileID)
	extraFields[fileIDsKey] = fileIDs
	return extraFields
}

func singleUserContentString(
	mainText string,
	fileHint string,
	contentParts []openai.ChatCompletionContentPartUnionParam,
	extraFields map[string]any,
) (string, bool) {
	if extraFields != nil {
		return "", false
	}
	if len(contentParts) != 1 {
		return "", false
	}
	if contentParts[0].OfText == nil {
		return "", false
	}

	text := contentParts[0].OfText.Text
	if mainText != "" && text == mainText {
		return mainText, true
	}
	if mainText == "" && fileHint != "" && text == fileHint {
		return fileHint, true
	}
	return "", false
}

func fileHintForContentParts(parts []model.ContentPart) string {
	const (
		fileHintDefaultName = "attachment"
		fileHintSingleFmt   = "Uploaded file: %s (available to tools)."
		fileHintMultiFmt    = "Uploaded files: %s (available to tools)."
	)

	var names []string
	for _, part := range parts {
		if part.Type != model.ContentTypeFile || part.File == nil {
			continue
		}
		name := safeFileHintName(part.File)
		if name == "" {
			name = fileHintDefaultName
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return ""
	}
	if len(names) == 1 {
		return fmt.Sprintf(fileHintSingleFmt, names[0])
	}
	return fmt.Sprintf(fileHintMultiFmt, strings.Join(names, ", "))
}

// convertAssistantMessageContent converts message content to assistant message content union.
func (m *Model) convertAssistantMessageContent(
	msg model.Message,
) openai.ChatCompletionAssistantMessageParamContentUnion {
	if len(msg.ContentParts) == 0 && msg.Content != "" {
		return openai.ChatCompletionAssistantMessageParamContentUnion{
			OfString: openai.String(msg.Content),
		}
	}
	// Convert content parts to OpenAI content parts.
	var contentParts []openai.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion
	if msg.Content != "" {
		contentParts = append(contentParts, openai.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion{
			OfText: &openai.ChatCompletionContentPartTextParam{
				Text: msg.Content,
			},
		})
	}
	for _, part := range msg.ContentParts {
		if part.Type == model.ContentTypeText && part.Text != nil {
			contentParts = append(contentParts,
				openai.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion{
					OfText: &openai.ChatCompletionContentPartTextParam{
						Text: *part.Text,
					},
				})
		}
	}
	return openai.ChatCompletionAssistantMessageParamContentUnion{
		OfArrayOfContentParts: contentParts,
	}
}

// convertContentPart converts a single content part to OpenAI format.
func (m *Model) convertContentPart(part model.ContentPart) *openai.ChatCompletionContentPartUnionParam {
	switch part.Type {
	case model.ContentTypeText:
		if part.Text != nil {
			return &openai.ChatCompletionContentPartUnionParam{
				OfText: &openai.ChatCompletionContentPartTextParam{
					Text: *part.Text,
				},
			}
		}
	case model.ContentTypeImage:
		if part.Image != nil {
			return &openai.ChatCompletionContentPartUnionParam{
				OfImageURL: &openai.ChatCompletionContentPartImageParam{
					ImageURL: openai.ChatCompletionContentPartImageImageURLParam{
						// The URL from openai-go can be used either as a URL or as a base64-encoded string.
						URL:    imageToURLOrBase64(part.Image),
						Detail: part.Image.Detail,
					},
				},
			}
		}
	case model.ContentTypeAudio:
		if part.Audio != nil && part.Audio.URL == "" && len(part.Audio.Data) > 0 {
			return &openai.ChatCompletionContentPartUnionParam{
				OfInputAudio: &openai.ChatCompletionContentPartInputAudioParam{
					InputAudio: openai.ChatCompletionContentPartInputAudioInputAudioParam{
						Data:   audioToBase64(part.Audio),
						Format: part.Audio.Format,
					},
				},
			}
		}
	case model.ContentTypeVideo:
		// Chat Completions does not define a video input content part.
		return nil
	case model.ContentTypeFile:
		if part.File != nil {
			params, ok := fileToParamsOK(part.File)
			if !ok {
				if text := fileURLFallbackText(part.File); text != "" {
					return &openai.ChatCompletionContentPartUnionParam{
						OfText: &openai.ChatCompletionContentPartTextParam{
							Text: text,
						},
					}
				}
				return nil
			}
			return &openai.ChatCompletionContentPartUnionParam{
				OfFile: &openai.ChatCompletionContentPartFileParam{
					File: params,
				},
			}
		}
	}
	return nil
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

func isProviderFileID(fileID string) bool {
	id := strings.TrimSpace(fileID)
	if id == "" {
		return false
	}
	return !fileref.IsInternalFileRef(id)
}

func isInternalOnlyFile(file *model.File) bool {
	if file == nil {
		return false
	}
	return fileref.IsInternalFileRef(file.FileID) &&
		len(file.Data) == 0 &&
		strings.TrimSpace(file.URL) == ""
}

func safeFileHintName(file *model.File) string {
	if file == nil {
		return ""
	}
	name := strings.TrimSpace(file.Name)
	if name != "" {
		return name
	}
	if display := fileref.DisplayName(file.FileID); display != "" {
		return display
	}
	if isProviderFileID(file.FileID) {
		return strings.TrimSpace(file.FileID)
	}
	return ""
}

func fileToParamsOK(
	file *model.File,
) (openai.ChatCompletionContentPartFileFileParam, bool) {
	if file == nil {
		return openai.ChatCompletionContentPartFileFileParam{}, false
	}
	if isProviderFileID(file.FileID) {
		return openai.ChatCompletionContentPartFileFileParam{
			FileID: openai.String(file.FileID),
		}, true
	}
	if len(file.Data) == 0 {
		return openai.ChatCompletionContentPartFileFileParam{}, false
	}
	const (
		fileDataPrefix = "data:"
		fileDataBase64 = ";base64,"
	)
	encoded := base64.StdEncoding.EncodeToString(file.Data)
	fileData := fileDataPrefix + file.MimeType + fileDataBase64 +
		encoded
	return openai.ChatCompletionContentPartFileFileParam{
		FileData: openai.String(fileData),
		Filename: openai.String(file.Name),
	}, true
}

func fileToParams(file *model.File) openai.ChatCompletionContentPartFileFileParam {
	params, _ := fileToParamsOK(file)
	return params
}

func audioToBase64(audio *model.Audio) string {
	return "data:" + audio.Format + ";base64," + base64.StdEncoding.EncodeToString(audio.Data)
}

func (m *Model) convertToolCalls(toolCalls []model.ToolCall) []openai.ChatCompletionMessageToolCallParam {
	var result []openai.ChatCompletionMessageToolCallParam
	for _, toolCall := range toolCalls {
		param := openai.ChatCompletionMessageToolCallParam{
			ID: toolCall.ID,
			Function: openai.ChatCompletionMessageToolCallFunctionParam{
				Name:      toolCall.Function.Name,
				Arguments: string(toolCall.Function.Arguments),
			},
		}
		// Pass through ExtraFields transparently (e.g., Gemini 3's thought_signature).
		if len(toolCall.ExtraFields) > 0 {
			param.SetExtraFields(toolCall.ExtraFields)
		}
		result = append(result, param)
	}
	return result
}

func (m *Model) convertTools(tools map[string]tool.Tool) []openai.ChatCompletionToolParam {
	var result []openai.ChatCompletionToolParam
	for _, t := range toolorder.SortedTools(tools) {
		declaration := t.Declaration()
		// Convert the InputSchema to JSON to correctly map to OpenAI's expected format
		schemaBytes, err := json.Marshal(declaration.InputSchema)
		if err != nil {
			log.Errorf("failed to marshal tool schema for %s: %v", declaration.Name, err)
			continue
		}
		var parameters shared.FunctionParameters
		if err := json.Unmarshal(schemaBytes, &parameters); err != nil {
			log.Errorf("failed to unmarshal tool schema for %s: %v", declaration.Name, err)
			continue
		}
		// Some OpenAI-compatible proxies require object schemas to include
		// a `properties` key, even when the tool takes no arguments.
		if typ, ok := parameters["type"].(string); ok && typ == "object" {
			if props, exists := parameters["properties"]; !exists || props == nil {
				parameters["properties"] = map[string]any{}
			}
		}
		result = append(result, openai.ChatCompletionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        declaration.Name,
				Description: openai.String(buildToolDescription(declaration)),
				Parameters:  parameters,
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
		log.Errorf("marshal output schema for tool %s: %v", declaration.Name, err)
		return desc
	}
	desc += "\nOutput schema: " + string(schemaJSON)
	return desc
}

// responseEmitter emits a response and returns false to stop streaming.
type responseEmitter func(*model.Response) bool

// handleStreamingResponseWithEmitter handles streaming chat completion responses.
// It returns early when emit returns false.
func (m *Model) handleStreamingResponseWithEmitter(
	ctx context.Context,
	chatRequest openai.ChatCompletionNewParams,
	emit responseEmitter,
	opts ...openaiopt.RequestOption,
) {
	// Run outside caller middleware and only for streaming chat requests.
	completions := m.client.Chat.Completions
	completions.Options = append([]openaiopt.RequestOption{
		openaiopt.WithMiddleware(normalizeSSEContentType),
	}, completions.Options...)
	stream := completions.NewStreaming(ctx, chatRequest, opts...)
	defer stream.Close()

	acc := chatStreamAccumulator{}
	// Track ID -> Index mapping.
	idToIndexMap := make(map[string]int)
	// Track ExtraFields by tool call ID (SDK accumulator doesn't preserve ExtraFields).
	extraFieldsMap := make(map[string]map[string]any)
	// Aggregate reasoning deltas for final message fallback (some providers don't retain it in accumulator).
	var reasoningBuf bytes.Buffer
	// Keep provider-to-accumulator index mappings for anonymous continuations.
	toolCallIndices := make(map[int64]*toolCallIndexState)

	for stream.Next() {
		chunk := stream.Current()

		// Skip empty chunks.
		if m.shouldSkipEmptyChunk(chunk) {
			continue
		}

		// Fix negative or conflicting tool call indices from compatible providers.
		// This must be done before updateToolCallIndexMapping and accumulation.
		chunk = fixToolCallIndices(chunk, toolCallIndices)

		// Collect ExtraFields from chunk tool_calls (SDK accumulator doesn't preserve ExtraFields).
		m.collectExtraFieldsFromChunk(chunk, extraFieldsMap)

		// Track ID -> Index mapping when ID is present (first chunk of each tool call).
		m.updateToolCallIndexMapping(chunk, idToIndexMap)

		// Accumulate chunk for correctness. When a chunk mixes reasoning with
		// content or tool-call deltas, strip only the reasoning metadata before
		// passing it to the SDK accumulator.
		m.accumulateChunk(chunk, &acc, &reasoningBuf)

		// Suppress chunks that carry no meaningful visible delta (including
		// tool_call deltas, which we'll surface only in the final response).
		// Note: reasoning content chunks are not suppressed even if they have no other content.
		if m.shouldSuppressChunk(chunk) {
			if !m.hasReasoningContent(chunk.Choices) {
				continue
			}
		}

		m.runChatChunkCallback(ctx, &chatRequest, &chunk)

		response := m.createPartialResponse(chunk)
		markInclusivePromptCacheAccounting(response)
		if !emit(response) {
			if err := ctx.Err(); err != nil {
				m.handleStreamCompleteCallback(ctx, chatRequest, acc.acc, err)
			}
			return
		}
	}

	// Call the stream complete callback before the final response is emitted.
	m.handleStreamCompleteCallback(ctx, chatRequest, acc.acc, stream.Err())

	finalEmit := func(resp *model.Response) bool {
		if resp != nil && resp.Usage != nil && m.accumulateChunkUsage != nil {
			// A custom accumulator owns the final counts and their accounting,
			// including an empty or unrecognized declaration.
			resp.Usage.PromptCacheAccounting = acc.promptCacheAccounting
		} else {
			markInclusivePromptCacheAccounting(resp)
		}
		return emit(resp)
	}
	m.emitStreamingFinalResponse(ctx, stream, acc.acc, idToIndexMap, extraFieldsMap, reasoningBuf.String(), finalEmit)
}

// sanitizeChunkForAccumulator returns a defensive copy of the given chunk that
// avoids structures known to cause panics in the upstream OpenAI SDK
// accumulator. In particular, it clears JSON.ToolCalls metadata when it is
// marked present but the typed ToolCalls slice is empty on a finish_reason
// chunk, which would otherwise lead to an out-of-range access in
// chatCompletionResponseState.update.
func sanitizeChunkForAccumulator(chunk openai.ChatCompletionChunk) openai.ChatCompletionChunk {
	if len(chunk.Choices) == 0 {
		return chunk
	}

	choice := chunk.Choices[0]
	delta := choice.Delta

	// Only sanitize the specific pattern that is known to be unsafe for the
	// accumulator:
	//   - finish_reason is set (e.g. "tool_calls" or "stop")
	//   - JSON.ToolCalls is marked present
	//   - but the typed ToolCalls slice is empty
	if choice.FinishReason == "" ||
		!delta.JSON.ToolCalls.Valid() ||
		len(delta.ToolCalls) != 0 {
		return chunk
	}

	sanitized := chunk
	sanitized.Choices = make([]openai.ChatCompletionChunkChoice, len(chunk.Choices))
	copy(sanitized.Choices, chunk.Choices)

	// Clear the JSON metadata for ToolCalls on the first choice only. This
	// preserves finish_reason and usage semantics while preventing the
	// accumulator from treating this as a tool-call delta that must have at
	// least one element.
	sanitized.Choices[0].Delta.JSON.ToolCalls = respjson.Field{}

	return sanitized
}

// stripReasoningFromChunkForAccumulator returns a defensive copy of the chunk
// with reasoning-only ExtraFields removed from the first choice delta. This
// lets the upstream accumulator keep non-reasoning payloads from mixed chunks
// without mutating the original chunk.
func stripReasoningFromChunkForAccumulator(
	chunk openai.ChatCompletionChunk,
) (openai.ChatCompletionChunk, bool) {
	if len(chunk.Choices) == 0 {
		return chunk, false
	}

	extraFields := chunk.Choices[0].Delta.JSON.ExtraFields
	if extractReasoningContent(extraFields) == "" {
		return chunk, false
	}

	stripped := chunk
	stripped.Choices = make([]openai.ChatCompletionChunkChoice, len(chunk.Choices))
	copy(stripped.Choices, chunk.Choices)
	stripped.Choices[0].Delta.JSON.ExtraFields =
		cloneRespJSONFieldMap(extraFields)
	delete(
		stripped.Choices[0].Delta.JSON.ExtraFields,
		model.ReasoningContentKey,
	)
	delete(
		stripped.Choices[0].Delta.JSON.ExtraFields,
		model.ReasoningContentKeyAlt,
	)
	return stripped, true
}

// hasAccumulatorPayloadBeyondReasoning reports whether the stripped chunk still
// contains payload the SDK accumulator must keep, such as content, refusal,
// tool calls, finish reasons, or usage. Pure reasoning-only chunks
// intentionally keep the old behavior and stay out of the accumulator.
func hasAccumulatorPayloadBeyondReasoning(
	chunk openai.ChatCompletionChunk,
) bool {
	if len(chunk.Choices) > 0 {
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			return true
		}

		delta := choice.Delta
		if delta.JSON.Content.Valid() || delta.JSON.Refusal.Valid() {
			return true
		}
		if len(delta.ToolCalls) > 0 {
			return true
		}
	}

	return hasUsageTokens(completionUsageToModelUsage(chunk.Usage))
}

// toolCallIndexState tracks provider indices separately from accumulator indices
// for one choice in one stream. This preserves anonymous continuations when a
// negative or conflicting provider index has to be remapped.
type toolCallIndexState struct {
	idToIndexMap  map[string]int
	rawToIndexMap map[int64]toolCallIndexMapping
	slots         map[int64]toolCallIndexSlot
	nextIndex     int
}

// toolCallIndexMapping distinguishes an assigned provider index from an alias
// introduced by a known ID at a different index. A new call may claim an alias.
type toolCallIndexMapping struct {
	index int64
	alias bool
}

// toolCallIndexSlot retains the identity and remapping origin of a slot.
// negativeRemap also follows collisions with previously displaced calls, so a
// new declaration cannot be mistaken for metadata of any call in that chain.
type toolCallIndexSlot struct {
	id            string
	negativeRemap bool
}

// canContinue accepts delayed metadata when the slot's identity is compatible.
// Missing indices do not claim a provider index. Distinct explicit indices still
// separate calls displaced by negative indices from new declarations; anonymous
// arguments retain the assigned-index fallback.
func (s toolCallIndexSlot) canContinue(tc openai.ChatCompletionChunkChoiceDeltaToolCall) bool {
	if tc.Index < 0 {
		return false
	}
	if tc.ID != "" && s.id != "" && tc.ID != s.id {
		return false
	}
	if !tc.JSON.Index.Valid() || !s.negativeRemap {
		return true
	}
	return tc.ID == "" && tc.Function.Name == ""
}

func newToolCallIndexState() *toolCallIndexState {
	return &toolCallIndexState{
		idToIndexMap:  make(map[string]int),
		rawToIndexMap: make(map[int64]toolCallIndexMapping),
		slots:         make(map[int64]toolCallIndexSlot),
	}
}

// uniqueCompatibleIndex resolves a missing index only when identity permits one
// existing call. Multiple candidates must retain the deterministic zero fallback.
func (s *toolCallIndexState) uniqueCompatibleIndex(tc openai.ChatCompletionChunkChoiceDeltaToolCall) (int64, bool) {
	var index int64
	found := false
	for candidate, slot := range s.slots {
		if !slot.canContinue(tc) {
			continue
		}
		if found {
			return 0, false
		}
		index, found = candidate, true
	}
	return index, found
}

// mappedIndex looks up a continuation that was not already resolved by ID.
// A conflicting new ID can claim an alias without replacing a primary mapping.
// At an alias, anonymous function names retain the original explicit-index
// fallback so metadata arriving before its ID does not pollute the alias owner.
// Argument-only deltas can still follow the alias.
func (s *toolCallIndexState) mappedIndex(tc openai.ChatCompletionChunkChoiceDeltaToolCall) (int64, bool) {
	if !tc.JSON.Index.Valid() {
		return s.uniqueCompatibleIndex(tc)
	}
	mapping, found := s.rawToIndexMap[tc.Index]
	if mapping.alias && (tc.Function.Name != "" || tc.ID != "" && tc.ID != s.slots[mapping.index].id) {
		return 0, false
	}
	return mapping.index, found
}

// indexFor keeps IDs authoritative and uses the original provider index for
// anonymous deltas. Missing or null indices must not create provider mappings.
// They can continue a unique compatible call before falling back to zero.
// Without a provider mapping, compatible metadata can still refer directly to
// an assigned non-negative index, preserving the legacy fallback.
// If several IDs share a primary provider index, anonymous deltas retain the
// first mapping. Aliases introduced by known IDs may be claimed by new calls.
func (s *toolCallIndexState) indexFor(tc openai.ChatCompletionChunkChoiceDeltaToolCall) int64 {
	rawIndex, id := tc.Index, tc.ID
	indexPresent := tc.JSON.Index.Valid()
	if id != "" {
		if index, ok := s.idToIndexMap[id]; ok {
			if _, exists := s.rawToIndexMap[rawIndex]; indexPresent && !exists {
				s.rawToIndexMap[rawIndex] = toolCallIndexMapping{
					index: int64(index),
					alias: rawIndex != int64(index),
				}
			}
			return int64(index)
		}
	}

	index, mapped := s.mappedIndex(tc)
	negativeRemap := rawIndex < 0
	if mapped {
		if slot := s.slots[index]; id != "" && slot.id != "" && slot.id != id {
			negativeRemap = negativeRemap || slot.negativeRemap
			index = int64(s.nextIndex)
		}
	} else {
		index = rawIndex
		if index < 0 {
			// Prefer the upstream SDK's zero fallback when that slot is free.
			// See https://github.com/openai/openai-go/commit/940e9a11d6d2063a350afaca02cd804fc17192fc.
			index = 0
		}
		if slot, used := s.slots[index]; used && !slot.canContinue(tc) {
			negativeRemap = negativeRemap || slot.negativeRemap
			index = int64(s.nextIndex)
		}
		if indexPresent {
			s.rawToIndexMap[rawIndex] = toolCallIndexMapping{index: index}
		}
	}
	slot, used := s.slots[index]
	if !used {
		slot.negativeRemap = negativeRemap
	}
	if id != "" {
		s.idToIndexMap[id] = int(index)
		slot.id = id
	}
	s.slots[index] = slot
	if int(index) >= s.nextIndex {
		s.nextIndex = int(index) + 1
	}
	return index
}

// fixToolCallIndices preserves tool-call identity while assigning non-negative
// accumulator indices. States must be retained across chunks and scoped by
// choice index. Valid indices in each chunk are reserved before negative ones;
// later collisions are remapped consistently, including anonymous continuations.
// Only changed slices are copied, leaving the input chunk unchanged.
func fixToolCallIndices(
	chunk openai.ChatCompletionChunk,
	states map[int64]*toolCallIndexState,
) openai.ChatCompletionChunk {
	fixed := chunk
	choicesCopied := false
	for i, choice := range chunk.Choices {
		if len(choice.Delta.ToolCalls) == 0 {
			continue
		}
		state := states[choice.Index]
		if state == nil {
			state = newToolCallIndexState()
			states[choice.Index] = state
		}
		toolsCopied := false
		for _, negative := range []bool{false, true} {
			for j, tc := range choice.Delta.ToolCalls {
				if (tc.Index < 0) != negative {
					continue
				}
				index := state.indexFor(tc)
				if index == tc.Index {
					continue
				}
				if !choicesCopied {
					fixed.Choices = append([]openai.ChatCompletionChunkChoice(nil), chunk.Choices...)
					choicesCopied = true
				}
				if !toolsCopied {
					fixed.Choices[i].Delta.ToolCalls = append(
						[]openai.ChatCompletionChunkChoiceDeltaToolCall(nil), choice.Delta.ToolCalls...,
					)
					toolsCopied = true
				}
				fixed.Choices[i].Delta.ToolCalls[j].Index = index
			}
		}
	}
	return fixed
}

// updateToolCallIndexMapping records canonical indices for the first completion
// choice, which processAccumulatedToolCalls uses for the final tool calls.
func (m *Model) updateToolCallIndexMapping(chunk openai.ChatCompletionChunk, idToIndexMap map[string]int) {
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			continue
		}
		for _, toolCall := range choice.Delta.ToolCalls {
			if toolCall.ID != "" {
				idToIndexMap[toolCall.ID] = int(toolCall.Index)
			}
		}
	}
}

// collectExtraFieldsFromChunk collects ExtraFields from chunk tool_calls.
func (m *Model) collectExtraFieldsFromChunk(
	chunk openai.ChatCompletionChunk,
	extraFieldsMap map[string]map[string]any,
) {
	if len(chunk.Choices) == 0 || len(chunk.Choices[0].Delta.ToolCalls) == 0 {
		return
	}
	for _, tc := range chunk.Choices[0].Delta.ToolCalls {
		extraFields := convertExtraFields(tc.JSON.ExtraFields)
		if len(extraFields) == 0 {
			continue
		}
		// Use ID if available, otherwise use index as key.
		key := tc.ID
		if key == "" && tc.Index != 0 {
			key = fmt.Sprintf("index_%d", tc.Index)
		}
		if key != "" {
			extraFieldsMap[key] = extraFields
		}
	}
}

func applyOpenAISDKTokenDetailsAccumulationFix(
	acc *openai.ChatCompletionAccumulator,
	chunk openai.ChatCompletionChunk,
) {
	// Temporary workaround for token details accumulation.
	// See https://github.com/trpc-group/trpc-agent-go/issues/1270.
	// Remove this after upgrading openai-go to v3.10.0.
	acc.Usage.CompletionTokensDetails.AcceptedPredictionTokens += chunk.Usage.CompletionTokensDetails.AcceptedPredictionTokens
	acc.Usage.CompletionTokensDetails.AudioTokens += chunk.Usage.CompletionTokensDetails.AudioTokens
	acc.Usage.CompletionTokensDetails.ReasoningTokens += chunk.Usage.CompletionTokensDetails.ReasoningTokens
	acc.Usage.CompletionTokensDetails.RejectedPredictionTokens += chunk.Usage.CompletionTokensDetails.RejectedPredictionTokens
	acc.Usage.PromptTokensDetails.AudioTokens += chunk.Usage.PromptTokensDetails.AudioTokens
	acc.Usage.PromptTokensDetails.CachedTokens += chunk.Usage.PromptTokensDetails.CachedTokens
}

// accumulateChunk accumulates non-reasoning deltas into the SDK accumulator and
// always appends reasoning deltas to the reasoning buffer.
func (m *Model) accumulateChunk(
	chunk openai.ChatCompletionChunk,
	acc *chatStreamAccumulator,
	reasoningBuf *bytes.Buffer,
) {
	chunkForAccumulator := chunk
	shouldAccumulate := true
	if strippedChunk, stripped := stripReasoningFromChunkForAccumulator(chunk); stripped {
		if hasAccumulatorPayloadBeyondReasoning(strippedChunk) {
			chunkForAccumulator = strippedChunk
		} else {
			shouldAccumulate = false
		}
	}

	if shouldAccumulate {
		// Sanitize chunks before feeding them into the upstream accumulator to
		// avoid known panics when JSON.ToolCalls is marked present but the
		// typed ToolCalls slice is empty, especially on finish_reason chunks.
		sanitizedChunk := sanitizeChunkForAccumulator(chunkForAccumulator)
		if acc.addChunk(sanitizedChunk) {
			applyOpenAISDKTokenDetailsAccumulationFix(&acc.acc, chunk)
			acc.addCacheTokens(chunk.Usage)
		}

		if m.accumulateChunkUsage != nil {
			accUsage, chunkUsage := completionUsageToModelUsage(acc.acc.Usage), completionUsageToModelUsage(chunk.Usage)
			usage := inverseOpenAISDKAddChunkUsage(accUsage, chunkUsage)
			usage.PromptCacheAccounting = acc.promptCacheAccounting
			usage = m.accumulateChunkUsage(usage, chunkUsage)
			acc.promptCacheAccounting = usage.PromptCacheAccounting
			acc.acc.Usage = modelUsageToCompletionUsage(usage)
		}
	}

	// Aggregate reasoning delta (if any) for final response fallback.
	if len(chunk.Choices) > 0 {
		reasoningContent := extractReasoningContent(chunk.Choices[0].Delta.JSON.ExtraFields)
		if reasoningContent != "" {
			reasoningBuf.WriteString(reasoningContent)
		}
	}
}

// sendPartialResponse creates and sends a partial response from a chunk.
func (m *Model) sendPartialResponse(
	ctx context.Context,
	chunk openai.ChatCompletionChunk,
	responseChan chan<- *model.Response,
) error {
	response := m.createPartialResponse(chunk)
	select {
	case responseChan <- response:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// handleStreamCompleteCallback handles the stream complete callback.
func (m *Model) handleStreamCompleteCallback(
	ctx context.Context,
	chatRequest openai.ChatCompletionNewParams,
	acc openai.ChatCompletionAccumulator,
	streamErr error,
) {
	if m.chatStreamCompleteCallback == nil {
		return
	}
	var callbackAcc *openai.ChatCompletionAccumulator
	if streamErr == nil {
		clonedAcc := cloneChatCompletionAccumulator(acc)
		callbackAcc = &clonedAcc
	}
	defer imodel.RecoverCallbackPanic(ctx, "chat stream complete callback")
	m.chatStreamCompleteCallback(ctx, &chatRequest, callbackAcc, streamErr)
}

func cloneChatCompletionAccumulator(acc openai.ChatCompletionAccumulator) openai.ChatCompletionAccumulator {
	cloned := acc
	cloned.ChatCompletion = cloneChatCompletion(acc.ChatCompletion)
	return cloned
}

func cloneChatCompletion(chatCompletion openai.ChatCompletion) openai.ChatCompletion {
	cloned := chatCompletion
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(chatCompletion.JSON.ExtraFields)
	cloned.Usage = cloneCompletionUsage(chatCompletion.Usage)
	if chatCompletion.Choices != nil {
		cloned.Choices = make([]openai.ChatCompletionChoice, len(chatCompletion.Choices))
		for i, choice := range chatCompletion.Choices {
			cloned.Choices[i] = cloneChatCompletionChoice(choice)
		}
	}
	return cloned
}

func cloneChatCompletionChoice(choice openai.ChatCompletionChoice) openai.ChatCompletionChoice {
	cloned := choice
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(choice.JSON.ExtraFields)
	cloned.Logprobs = cloneChatCompletionChoiceLogprobs(choice.Logprobs)
	cloned.Message = cloneChatCompletionMessage(choice.Message)
	return cloned
}

func cloneChatCompletionChoiceLogprobs(
	logprobs openai.ChatCompletionChoiceLogprobs,
) openai.ChatCompletionChoiceLogprobs {
	cloned := logprobs
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(logprobs.JSON.ExtraFields)
	if logprobs.Content != nil {
		cloned.Content = make([]openai.ChatCompletionTokenLogprob, len(logprobs.Content))
		for i, token := range logprobs.Content {
			cloned.Content[i] = cloneChatCompletionTokenLogprob(token)
		}
	}
	if logprobs.Refusal != nil {
		cloned.Refusal = make([]openai.ChatCompletionTokenLogprob, len(logprobs.Refusal))
		for i, token := range logprobs.Refusal {
			cloned.Refusal[i] = cloneChatCompletionTokenLogprob(token)
		}
	}
	return cloned
}

func cloneChatCompletionTokenLogprob(
	token openai.ChatCompletionTokenLogprob,
) openai.ChatCompletionTokenLogprob {
	cloned := token
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(token.JSON.ExtraFields)
	if token.Bytes != nil {
		cloned.Bytes = append([]int64(nil), token.Bytes...)
	}
	if token.TopLogprobs != nil {
		cloned.TopLogprobs = make([]openai.ChatCompletionTokenLogprobTopLogprob, len(token.TopLogprobs))
		for i, top := range token.TopLogprobs {
			cloned.TopLogprobs[i] = cloneChatCompletionTokenLogprobTopLogprob(top)
		}
	}
	return cloned
}

func cloneChatCompletionTokenLogprobTopLogprob(
	token openai.ChatCompletionTokenLogprobTopLogprob,
) openai.ChatCompletionTokenLogprobTopLogprob {
	cloned := token
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(token.JSON.ExtraFields)
	if token.Bytes != nil {
		cloned.Bytes = append([]int64(nil), token.Bytes...)
	}
	return cloned
}

func cloneChatCompletionMessage(message openai.ChatCompletionMessage) openai.ChatCompletionMessage {
	cloned := message
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(message.JSON.ExtraFields)
	cloned.Audio = cloneChatCompletionAudio(message.Audio)
	cloned.FunctionCall = cloneChatCompletionMessageFunctionCall(message.FunctionCall)
	if message.Annotations != nil {
		cloned.Annotations = make([]openai.ChatCompletionMessageAnnotation, len(message.Annotations))
		for i, annotation := range message.Annotations {
			cloned.Annotations[i] = cloneChatCompletionMessageAnnotation(annotation)
		}
	}
	if message.ToolCalls != nil {
		cloned.ToolCalls = make([]openai.ChatCompletionMessageToolCall, len(message.ToolCalls))
		for i, toolCall := range message.ToolCalls {
			cloned.ToolCalls[i] = cloneChatCompletionMessageToolCall(toolCall)
		}
	}
	return cloned
}

func cloneChatCompletionMessageAnnotation(
	annotation openai.ChatCompletionMessageAnnotation,
) openai.ChatCompletionMessageAnnotation {
	cloned := annotation
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(annotation.JSON.ExtraFields)
	cloned.URLCitation = cloneChatCompletionMessageAnnotationURLCitation(annotation.URLCitation)
	return cloned
}

func cloneChatCompletionMessageAnnotationURLCitation(
	urlCitation openai.ChatCompletionMessageAnnotationURLCitation,
) openai.ChatCompletionMessageAnnotationURLCitation {
	cloned := urlCitation
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(urlCitation.JSON.ExtraFields)
	return cloned
}

func cloneChatCompletionAudio(audio openai.ChatCompletionAudio) openai.ChatCompletionAudio {
	cloned := audio
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(audio.JSON.ExtraFields)
	return cloned
}

func cloneChatCompletionMessageFunctionCall(
	functionCall openai.ChatCompletionMessageFunctionCall,
) openai.ChatCompletionMessageFunctionCall {
	cloned := functionCall
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(functionCall.JSON.ExtraFields)
	return cloned
}

func cloneChatCompletionMessageToolCall(
	toolCall openai.ChatCompletionMessageToolCall,
) openai.ChatCompletionMessageToolCall {
	cloned := toolCall
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(toolCall.JSON.ExtraFields)
	cloned.Function = cloneChatCompletionMessageToolCallFunction(toolCall.Function)
	return cloned
}

func cloneChatCompletionMessageToolCallFunction(
	function openai.ChatCompletionMessageToolCallFunction,
) openai.ChatCompletionMessageToolCallFunction {
	cloned := function
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(function.JSON.ExtraFields)
	return cloned
}

func cloneCompletionUsage(usage openai.CompletionUsage) openai.CompletionUsage {
	cloned := usage
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(usage.JSON.ExtraFields)
	cloned.CompletionTokensDetails = cloneCompletionUsageCompletionTokensDetails(usage.CompletionTokensDetails)
	cloned.PromptTokensDetails = cloneCompletionUsagePromptTokensDetails(usage.PromptTokensDetails)
	return cloned
}

func cloneCompletionUsageCompletionTokensDetails(
	details openai.CompletionUsageCompletionTokensDetails,
) openai.CompletionUsageCompletionTokensDetails {
	cloned := details
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(details.JSON.ExtraFields)
	return cloned
}

func cloneCompletionUsagePromptTokensDetails(
	details openai.CompletionUsagePromptTokensDetails,
) openai.CompletionUsagePromptTokensDetails {
	cloned := details
	cloned.JSON.ExtraFields = cloneRespJSONFieldMap(details.JSON.ExtraFields)
	return cloned
}

func cloneRespJSONFieldMap(fields map[string]respjson.Field) map[string]respjson.Field {
	if fields == nil {
		return nil
	}
	cloned := make(map[string]respjson.Field, len(fields))
	for key, value := range fields {
		cloned[key] = value
	}
	return cloned
}

// shouldSuppressChunk returns true when the chunk contains no meaningful delta
// (no content, no refusal, no non-empty tool calls, and no finish reason).
// This filters out completely empty streaming events that cause noisy logs.
func (m *Model) shouldSuppressChunk(chunk openai.ChatCompletionChunk) bool {
	if len(chunk.Choices) == 0 {
		return true
	}
	// Check for reasoning content - if present, don't suppress.
	if m.hasReasoningContent(chunk.Choices) {
		return false
	}

	choice := chunk.Choices[0]
	delta := choice.Delta

	// Any meaningful payload disables suppression.
	if delta.Content != "" {
		return false
	}

	// If this chunk is a tool_calls delta, optionally suppress emission.
	// By default we only expose tool calls in the final aggregated response
	// to avoid noisy blank chunks. When showToolCallDelta is enabled, treat
	// tool_call chunks as meaningful streaming payload.
	hasToolCall := delta.JSON.ToolCalls.Valid() ||
		len(delta.ToolCalls) > 0
	if hasToolCall {
		return !m.showToolCallDelta
	}

	if choice.FinishReason != "" {
		return false
	}
	return true
}

// shouldSkipEmptyChunk returns true when the chunk contains no meaningful delta.
// This is a defensive check against malformed responses from certain providers
// that may return chunks with valid JSON fields but empty actual content.
//
// The order of checks matters:
// 1. Check reasoning content first - if present, don't skip
// 2. Check content - if valid, don't skip (even if empty string)
// 3. Check refusal - if valid, don't skip
// 4. Check toolcalls - if valid but array is empty, skip (defensive against panic)
// 5. Check usage - if valid, don't skip
// 6. Otherwise, skip
func (m *Model) shouldSkipEmptyChunk(chunk openai.ChatCompletionChunk) bool {
	// Chunks that carry a finish reason are meaningful and should not be
	// skipped, even if they have no content or usage. This ensures that
	// streaming clients can observe termination semantics.
	if len(chunk.Choices) > 0 &&
		chunk.Choices[0].FinishReason != "" {
		return false
	}

	// No choices available, don't skip (let it be processed normally).
	if len(chunk.Choices) == 0 {
		return false
	}

	// Reasoning content is meaningful even if other fields are empty.
	if m.hasReasoningContent(chunk.Choices) {
		return false
	}

	// Extract delta for inspection.
	delta := chunk.Choices[0].Delta

	// Content or refusal indicates meaningful output.
	if delta.JSON.Content.Valid() || delta.JSON.Refusal.Valid() {
		return false
	}

	// Tool calls are only meaningful when the array is non-empty.
	if delta.JSON.ToolCalls.Valid() && len(delta.ToolCalls) > 0 {
		return false
	}

	if hasUsageTokens(completionUsageToModelUsage(chunk.Usage)) {
		return false
	}

	// Otherwise there is no meaningful delta, skip the chunk.
	return true
}

// hasReasoningContent checks if the choices contains reasoning content.
func (m *Model) hasReasoningContent(choices []openai.ChatCompletionChunkChoice) bool {
	if len(choices) == 0 {
		return false
	}
	return extractReasoningContent(choices[0].Delta.JSON.ExtraFields) != ""
}

// extractReasoningContent extracts reasoning content from ExtraFields.
// The extraFields parameter should be a map with values that have a Raw() method.
func extractReasoningContent(extraFields map[string]respjson.Field) string {
	if extraFields == nil {
		return ""
	}
	reasoningField, ok := extraFields[model.ReasoningContentKey]
	if !ok {
		// Ollama and some providers use "reasoning" instead of "reasoning_content".
		reasoningField, ok = extraFields[model.ReasoningContentKeyAlt]
		if !ok {
			return ""
		}
	}
	reasoningStr, err := strconv.Unquote(reasoningField.Raw())
	if err == nil {
		return reasoningStr
	}
	return ""
}

// convertExtraFields converts SDK's respjson.Field map to a generic map[string]any.
// This preserves all extra fields from the API response (e.g., Gemini 3's thought_signature)
// for transparent passthrough to subsequent requests.
func convertExtraFields(extraFields map[string]respjson.Field) map[string]any {
	if len(extraFields) == 0 {
		return nil
	}

	result := make(map[string]any, len(extraFields))
	for key, field := range extraFields {
		var value any
		if err := json.Unmarshal([]byte(field.Raw()), &value); err == nil {
			result[key] = value
		}
	}

	if len(result) == 0 {
		return nil
	}
	return result
}

// createPartialResponse creates a partial response from a chunk.
func (m *Model) createPartialResponse(chunk openai.ChatCompletionChunk) *model.Response {
	response := &model.Response{
		ID: chunk.ID,
		// Normalize object for chunks; upstream may emit empty object for toolcall deltas.
		Object: func() string {
			if chunk.Object != "" {
				return string(chunk.Object)
			}
			return model.ObjectTypeChatCompletionChunk
		}(),
		Created:   chunk.Created,
		Model:     chunk.Model,
		Timestamp: time.Now(),
		Done:      false,
		IsPartial: true,
	}

	// Convert choices for partial responses (content streaming).
	if len(chunk.Choices) > 0 {
		if response.Choices == nil {
			response.Choices = make([]model.Choice, 1)
		}

		reasoningContent := extractReasoningContent(
			chunk.Choices[0].Delta.JSON.ExtraFields)
		var toolCalls []model.ToolCall
		if m.showToolCallDelta &&
			len(chunk.Choices[0].Delta.ToolCalls) > 0 {
			toolCalls = make(
				[]model.ToolCall, 0,
				len(chunk.Choices[0].Delta.ToolCalls))
			for _, toolCall := range chunk.Choices[0].Delta.ToolCalls {
				toolCalls = append(toolCalls, model.ToolCall{
					Type: string(toolCall.Type),
					Function: model.FunctionDefinitionParam{
						Name:      toolCall.Function.Name,
						Arguments: []byte(toolCall.Function.Arguments),
					},
					ID:    toolCall.ID,
					Index: toolCallDeltaIndexPointer(toolCall),
				})
			}
		}

		response.Choices[0].Delta = model.Message{
			Role:             model.RoleAssistant,
			Content:          chunk.Choices[0].Delta.Content,
			ReasoningContent: reasoningContent,
			ToolCalls:        toolCalls,
		}

		// Handle finish reason - FinishReason is a plain string.
		if chunk.Choices[0].FinishReason != "" {
			finishReason := chunk.Choices[0].FinishReason
			response.Choices[0].FinishReason = &finishReason
		}
	}

	return response
}

func toolCallDeltaIndexPointer(toolCall openai.ChatCompletionChunkChoiceDeltaToolCall) *int {
	if toolCall.Index == 0 && !toolCall.JSON.Index.Valid() {
		return nil
	}
	index := int(toolCall.Index)
	return &index
}

// emitStreamingFinalResponse emits the final response with accumulated data.
func (m *Model) emitStreamingFinalResponse(
	ctx context.Context,
	stream *ssestream.Stream[openai.ChatCompletionChunk],
	acc openai.ChatCompletionAccumulator,
	idToIndexMap map[string]int,
	extraFieldsMap map[string]map[string]any,
	aggregatedReasoning string,
	emit responseEmitter,
) {
	if stream.Err() == nil {
		// Check accumulated tool calls (batch processing after streaming is complete).
		var hasToolCall bool
		var accumulatedToolCalls []model.ToolCall

		if len(acc.Choices) > 0 && len(acc.Choices[0].Message.ToolCalls) > 0 {
			hasToolCall = true
			accumulatedToolCalls = m.processAccumulatedToolCalls(acc, idToIndexMap, extraFieldsMap)
		}

		// If accumulator is empty but we have aggregated reasoning, create a response with it.
		if len(acc.Choices) == 0 && aggregatedReasoning != "" {
			emit(&model.Response{
				Object:    model.ObjectTypeChatCompletion,
				ID:        acc.ID,
				Created:   acc.Created,
				Model:     acc.Model,
				Timestamp: time.Now(),
				Done:      true,
				IsPartial: false,
				Choices: []model.Choice{
					{
						Index: 0,
						Message: model.Message{
							Role: model.RoleAssistant,
							Content: m.contentWithReasoningFallback(
								"",
								aggregatedReasoning,
								false,
							),
							ReasoningContent: aggregatedReasoning,
						},
					},
				},
			})
			return
		}
		emit(m.createFinalResponse(acc, hasToolCall, accumulatedToolCalls, aggregatedReasoning))
		return
	}
	// Send error response.
	emit(&model.Response{
		Error: &model.ResponseError{
			Message: stream.Err().Error(),
			Type:    model.ErrorTypeStreamError,
		},
		Timestamp: time.Now(),
		Done:      true,
	})
}

// Call indices restart on each response. Assign an ID only after the
// complete call is available, so streamed fragments keep their original IDs.
func finalToolCallID(id string) string {
	if id != "" {
		return id
	}
	// Encode all 16 bytes without padding so the prefixed ID fits gateways
	// that accept at most 40 characters when tool calls are replayed.
	u := uuid.New()
	return "auto_call_" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(u[:])
}

// processAccumulatedToolCalls processes accumulated tool calls.
func (m *Model) processAccumulatedToolCalls(
	acc openai.ChatCompletionAccumulator,
	idToIndexMap map[string]int,
	extraFieldsMap map[string]map[string]any,
) []model.ToolCall {
	accumulatedToolCalls := make([]model.ToolCall, 0, len(acc.Choices[0].Message.ToolCalls))

	for i, toolCall := range acc.Choices[0].Message.ToolCalls {
		// if openai return function tool call start with index 1 or more
		// ChatCompletionAccumulator will return empty tool call for index like 0, skip it.
		if toolCall.Function.Name == "" && toolCall.ID == "" {
			continue
		}

		// Use the original index from ID->Index mapping if available, otherwise use loop index.
		originalIndex := i
		if toolCall.ID != "" {
			if mappedIndex, exists := idToIndexMap[toolCall.ID]; exists {
				originalIndex = mappedIndex
			}
		}

		// Look up ExtraFields by ID first, then by index.
		var extraFields map[string]any
		if ef, ok := extraFieldsMap[toolCall.ID]; ok {
			extraFields = ef
		} else if ef, ok := extraFieldsMap[fmt.Sprintf("index_%d", originalIndex)]; ok {
			extraFields = ef
		}

		accumulatedToolCalls = append(accumulatedToolCalls, model.ToolCall{
			Index:       func() *int { idx := originalIndex; return &idx }(),
			ID:          finalToolCallID(toolCall.ID),
			Type:        functionToolType, // OpenAI supports function tools for now.
			ExtraFields: extraFields,
			Function: model.FunctionDefinitionParam{
				Name:      toolCall.Function.Name,
				Arguments: []byte(toolCall.Function.Arguments),
			},
		})
	}

	return accumulatedToolCalls
}

// createFinalResponse creates the final response with accumulated data.
func (m *Model) createFinalResponse(
	acc openai.ChatCompletionAccumulator,
	hasToolCall bool,
	accumulatedToolCalls []model.ToolCall,
	aggregatedReasoning string,
) *model.Response {
	usage := completionUsageToModelUsage(acc.Usage)
	finalResponse := &model.Response{
		Object:    model.ObjectTypeChatCompletion,
		ID:        acc.ID,
		Created:   acc.Created,
		Model:     acc.Model,
		Choices:   make([]model.Choice, len(acc.Choices)),
		Timestamp: time.Now(),
		Done:      !hasToolCall,
		IsPartial: false,
	}
	// Only set Usage when there are actual token counts.
	// This is consistent with the non-streaming createResponseFromCompletion
	// path and prevents the Langfuse exporter from seeing zero-valued usage
	// attributes that get filtered out by usageDetails.empty().
	if hasUsageTokens(usage) {
		finalResponse.Usage = &usage
	}

	for i, choice := range acc.Choices {
		// Extract reasoning content from the accumulated message if available.
		reasoningContent := extractReasoningContent(choice.Message.JSON.ExtraFields)
		// Fallback to aggregated streaming deltas if accumulator didn't retain reasoning.
		if reasoningContent == "" && i == 0 && aggregatedReasoning != "" {
			reasoningContent = aggregatedReasoning
		}
		choiceHasToolCalls := hasToolCall && i == 0
		content := m.contentWithReasoningFallback(
			choice.Message.Content,
			reasoningContent,
			choiceHasToolCalls,
		)

		finalResponse.Choices[i] = model.Choice{
			Index:    int(choice.Index),
			Logprobs: convertChatCompletionChoiceLogprobs(choice.Logprobs),
			Message: model.Message{
				Role:             model.RoleAssistant,
				Content:          content,
				ReasoningContent: reasoningContent,
			},
		}

		// If there are tool calls, add them to the final response.
		if hasToolCall && i == 0 { // Usually only the first choice contains tool calls.
			finalResponse.Choices[i].Message.ToolCalls = accumulatedToolCalls
		}

		// Propagate finish reason from the accumulated choice so that the final
		// aggregated response exposes the same termination semantics as the
		// underlying provider.
		if choice.FinishReason != "" {
			finishReason := choice.FinishReason
			finalResponse.Choices[i].FinishReason = &finishReason
		}
	}

	return finalResponse
}

// handleNonStreamingResponseWithEmitter handles non-streaming chat completion responses.
// It returns early when emit returns false.
func (m *Model) handleNonStreamingResponseWithEmitter(
	ctx context.Context,
	chatRequest openai.ChatCompletionNewParams,
	emit responseEmitter,
	opts ...openaiopt.RequestOption,
) {
	chatCompletion, err := m.client.Chat.Completions.New(ctx, chatRequest, opts...)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		emit(&model.Response{
			Error: &model.ResponseError{
				Message: err.Error(),
				Type:    model.ErrorTypeAPIError,
			},
			Timestamp: time.Now(),
			Done:      true,
		})
		return
	}
	// A successful HTTP response containing JSON null decodes to (nil, nil).
	// Reject it before invoking the success callback or dereferencing it.
	if chatCompletion == nil {
		emit(&model.Response{
			Error: &model.ResponseError{
				Message: "openai: received nil chat completion",
				Type:    model.ErrorTypeAPIError,
			},
			Timestamp: time.Now(),
			Done:      true,
		})
		return
	}
	// Some OpenAI-compatible providers return HTTP 200 with an error body
	// instead of a proper 4xx/5xx status code. The SDK does not treat these
	// as errors because it only inspects the HTTP status. However the error
	// payload is still preserved in ChatCompletion.JSON.ExtraFields["error"].
	// Detect this case and convert it into an explicit error response so that
	// downstream consumers see a clear failure instead of an empty completion
	// that can cause silent infinite loops in the agent flow.
	if resp := extractEmbeddedErrorResponse(chatCompletion); resp != nil {
		emit(resp)
		return
	}
	// Call response callback on successful completion.
	// Snapshot effective counts by value: SDK extra-field maps can be mutated
	// in place, and a callback that changes prompt/cache counts may also change
	// their accounting convention.
	usageBeforeCallback := completionUsageToModelUsage(chatCompletion.Usage)
	m.runChatResponseCallback(ctx, &chatRequest, chatCompletion)
	response := m.createResponseFromCompletion(chatCompletion)
	if response.Usage != nil &&
		response.Usage.PromptTokens == usageBeforeCallback.PromptTokens &&
		response.Usage.PromptTokensDetails == usageBeforeCallback.PromptTokensDetails {
		markInclusivePromptCacheAccounting(response)
	}
	emit(response)
}

// createResponseFromCompletion converts a provider response into a model.Response.
func (m *Model) createResponseFromCompletion(chatCompletion *openai.ChatCompletion) *model.Response {
	response := &model.Response{
		ID:        chatCompletion.ID,
		Object:    string(chatCompletion.Object), // Convert constant to string
		Created:   chatCompletion.Created,
		Model:     chatCompletion.Model,
		Timestamp: time.Now(),
		Done:      true,
	}

	// Convert choices.
	if len(chatCompletion.Choices) > 0 {
		response.Choices = make([]model.Choice, len(chatCompletion.Choices))
		for i, choice := range chatCompletion.Choices {
			// Extract reasoning content from the message if available.
			reasoningContent := extractReasoningContent(choice.Message.JSON.ExtraFields)
			content := m.contentWithReasoningFallback(
				choice.Message.Content,
				reasoningContent,
				len(choice.Message.ToolCalls) > 0,
			)

			response.Choices[i] = model.Choice{
				Index:    int(choice.Index),
				Logprobs: convertChatCompletionChoiceLogprobs(choice.Logprobs),
				Message: model.Message{
					Role:             model.RoleAssistant,
					Content:          content,
					ReasoningContent: reasoningContent,
				},
			}

			response.Choices[i].Message.ToolCalls = make([]model.ToolCall, len(choice.Message.ToolCalls))
			for j, toolCall := range choice.Message.ToolCalls {
				response.Choices[i].Message.ToolCalls[j] = model.ToolCall{
					ID:          finalToolCallID(toolCall.ID),
					Type:        string(toolCall.Type),
					ExtraFields: convertExtraFields(toolCall.JSON.ExtraFields),
					Function: model.FunctionDefinitionParam{
						Name:      toolCall.Function.Name,
						Arguments: []byte(toolCall.Function.Arguments),
					},
				}
			}

			// Handle finish reason - FinishReason is a plain string.
			if choice.FinishReason != "" {
				finishReason := choice.FinishReason
				response.Choices[i].FinishReason = &finishReason
			}
		}
	}

	// Convert usage information.
	// Only set Usage when there are actual token counts, consistent with the
	// streaming createFinalResponse path. This prevents the Langfuse exporter
	// from seeing zero-valued usage attributes that get filtered out by
	// usageDetails.empty().
	usage := completionUsageToModelUsage(chatCompletion.Usage)
	if hasUsageTokens(usage) {
		response.Usage = &usage
	}

	// Set system fingerprint if available.
	if chatCompletion.SystemFingerprint != "" {
		response.SystemFingerprint = &chatCompletion.SystemFingerprint
	}

	return response
}

func (m *Model) contentWithReasoningFallback(
	content string,
	reasoningContent string,
	hasToolCall bool,
) string {
	if content != "" || reasoningContent == "" || hasToolCall {
		return content
	}
	if m == nil || !m.variantConfig.reasoningContentAsContentFallback {
		return content
	}
	return reasoningContent
}

func convertChatCompletionChoiceLogprobs(
	logprobs openai.ChatCompletionChoiceLogprobs,
) *model.Logprobs {
	if len(logprobs.Content) == 0 {
		return nil
	}
	converted := &model.Logprobs{
		Content: make([]model.TokenLogprob, len(logprobs.Content)),
	}
	for i, token := range logprobs.Content {
		converted.Content[i] = convertChatCompletionTokenLogprob(token)
	}
	return converted
}

func convertChatCompletionTokenLogprob(
	token openai.ChatCompletionTokenLogprob,
) model.TokenLogprob {
	totalBytes := len(token.Bytes)
	for _, top := range token.TopLogprobs {
		totalBytes += len(top.Bytes)
	}
	bytesArena := make([]int, totalBytes)
	bytesOffset := 0

	converted := model.TokenLogprob{
		Token:       token.Token,
		Logprob:     token.Logprob,
		TopLogprobs: make([]model.TopLogprob, len(token.TopLogprobs)),
	}
	converted.Bytes, bytesOffset = copyLogprobBytes(bytesArena, bytesOffset, token.Bytes)
	for i, top := range token.TopLogprobs {
		converted.TopLogprobs[i] = model.TopLogprob{
			Token:   top.Token,
			Logprob: top.Logprob,
		}
		converted.TopLogprobs[i].Bytes, bytesOffset = copyLogprobBytes(
			bytesArena,
			bytesOffset,
			top.Bytes,
		)
	}
	return converted
}

func copyLogprobBytes(arena []int, offset int, values []int64) ([]int, int) {
	if values == nil {
		return nil, offset
	}
	start := offset
	for i, value := range values {
		arena[start+i] = int(value)
	}
	offset += len(values)
	// Limit capacity so appending to one token's bytes cannot overwrite the
	// adjacent bytes stored in the same arena.
	return arena[start:offset:offset], offset
}

// FileOptions is the options for file operations.
type FileOptions struct {
	// Path for file operations (default: /openapi/v1/files).
	Path string
	// Purpose for file upload (default: openai.FilePurposeUserData).
	Purpose openai.FilePurpose
	// Method for HTTP request (default: based on operation).
	Method string
	// Body for HTTP request (default: auto-generated based on operation).
	Body []byte
	// BaseURL override for this file request.
	BaseURL string
}

// FileOption is the option for file operations.
type FileOption func(*FileOptions)

// WithPath is the option for setting the file operation path.
func WithPath(path string) FileOption {
	return func(options *FileOptions) {
		options.Path = path
	}
}

// WithPurpose is the option for setting the file upload purpose.
func WithPurpose(purpose openai.FilePurpose) FileOption {
	return func(options *FileOptions) {
		options.Purpose = purpose
	}
}

// WithMethod is the option for setting the HTTP method.
func WithMethod(method string) FileOption {
	return func(options *FileOptions) {
		options.Method = method
	}
}

// WithBody is the option for setting the HTTP request body.
func WithBody(body []byte) FileOption {
	return func(options *FileOptions) {
		options.Body = body
	}
}

// WithFileBaseURL sets a per-request base URL override for file operations.
func WithFileBaseURL(url string) FileOption {
	return func(options *FileOptions) {
		options.BaseURL = url
	}
}

func (m *Model) uploadedFileID(file *openai.FileObject) (string, error) {
	if m.variantConfig.fileIDExtractor != nil {
		return m.variantConfig.fileIDExtractor(file)
	}
	if file == nil {
		return "", fmt.Errorf("file upload returned an empty response")
	}
	return file.ID, nil
}

// UploadFile uploads a file to OpenAI and returns the file ID.
// The file can then be referenced in messages using AddFileID().
func (m *Model) UploadFile(ctx context.Context, filePath string, opts ...FileOption) (string, error) {
	fileOpts := &FileOptions{
		Path:    m.variantConfig.fileUploadPath,
		Purpose: m.variantConfig.filePurpose,
	}
	for _, opt := range opts {
		opt(fileOpts)
	}

	// Open the file.
	file, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	// Create middleware to construct multipart form data request.
	middlewareOpt := openaiopt.WithMiddleware(
		func(r *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
			// Set the correct path.
			if fileOpts.Path != "" {
				r.URL.Path = fileOpts.Path
			}

			// Set custom HTTP method if specified.
			if fileOpts.Method != "" {
				r.Method = fileOpts.Method
			}

			// Use custom body if specified, otherwise create multipart form data.
			if fileOpts.Body != nil {
				r.Body = io.NopCloser(bytes.NewReader(fileOpts.Body))
				r.ContentLength = int64(len(fileOpts.Body))
			} else if m.variantConfig.fileUploadRequestConvertor != nil {
				r, err = m.variantConfig.fileUploadRequestConvertor(r, file, fileOpts)
				if err != nil {
					return nil, fmt.Errorf("failed to convert request: %w", err)
				}
			}
			// Continue with the modified request.
			return next(r)
		})

	// Create empty file params since we're handling the file in middleware.
	fileParams := openai.FileNewParams{
		File:    file,
		Purpose: fileOpts.Purpose,
	}

	// Upload the file.
	if fileOpts.BaseURL != "" {
		fileObj, err := m.client.Files.New(ctx, fileParams, middlewareOpt, openaiopt.WithBaseURL(fileOpts.BaseURL))
		if err != nil {
			return "", fmt.Errorf("failed to upload file: %w", err)
		}
		return m.uploadedFileID(fileObj)
	}
	fileObj, err := m.client.Files.New(ctx, fileParams, middlewareOpt)
	if err != nil {
		return "", fmt.Errorf("failed to upload file: %w", err)
	}
	return m.uploadedFileID(fileObj)
}

// UploadFileData uploads file data to OpenAI and returns the file ID.
// This is useful when you have file data in memory rather than a file path.
func (m *Model) UploadFileData(
	ctx context.Context,
	filename string,
	data []byte,
	opts ...FileOption,
) (string, error) {
	// Apply default options based on variant.
	fileOpts := &FileOptions{
		Path:    m.variantConfig.fileUploadPath,
		Purpose: m.variantConfig.filePurpose,
	}
	for _, opt := range opts {
		opt(fileOpts)
	}

	// Create file upload parameters with data reader.
	fileParams := openai.FileNewParams{
		File: nil, // Set to nil to avoid duplicate multipart form construction by SDK.
		// The middleware will handle all request body construction to ensure proper
		// filename preservation and field ordering required by Venus platform.
		Purpose: fileOpts.Purpose,
	}

	// Create middleware to handle custom options.
	middlewareOpt := openaiopt.WithMiddleware(
		func(r *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
			// Set the correct path.
			if fileOpts.Path != "" {
				r.URL.Path = fileOpts.Path
			}
			// Set custom HTTP method if specified.
			if fileOpts.Method != "" {
				r.Method = fileOpts.Method
			}
			// Use custom body if specified.
			if fileOpts.Body != nil {
				r.Body = io.NopCloser(bytes.NewReader(fileOpts.Body))
				r.ContentLength = int64(len(fileOpts.Body))
			} else {
				// Build multipart form to ensure filename suffix is preserved.
				buf := &bytes.Buffer{}
				w := multipart.NewWriter(buf)
				// purpose.
				if err := w.WriteField("purpose", string(fileOpts.Purpose)); err != nil {
					return nil, fmt.Errorf("failed to write purpose field: %w", err)
				}
				// file.
				part, err := w.CreateFormFile("file", filename)
				if err != nil {
					return nil, fmt.Errorf("failed to create form file: %w", err)
				}
				if _, err := part.Write(data); err != nil {
					return nil, fmt.Errorf("failed to write file data: %w", err)
				}
				if err := w.Close(); err != nil {
					return nil, fmt.Errorf("failed to close multipart writer: %w", err)
				}
				r.Body = io.NopCloser(buf)
				r.Header.Set("Content-Type", w.FormDataContentType())
				r.ContentLength = int64(buf.Len())
			}
			return next(r)
		})

	// Upload the file.
	if fileOpts.BaseURL != "" {
		fileObj, err := m.client.Files.New(ctx, fileParams, middlewareOpt, openaiopt.WithBaseURL(fileOpts.BaseURL))
		if err != nil {
			return "", fmt.Errorf("failed to upload file data: %w", err)
		}
		return m.uploadedFileID(fileObj)
	}
	fileObj, err := m.client.Files.New(ctx, fileParams, middlewareOpt)
	if err != nil {
		return "", fmt.Errorf("failed to upload file data: %w", err)
	}
	return m.uploadedFileID(fileObj)
}

// DeleteFile deletes a file from OpenAI.
func (m *Model) DeleteFile(ctx context.Context, fileID string, opts ...FileOption) error {
	fileOpts := &FileOptions{
		Path:    m.variantConfig.fileDeletionPath,
		Purpose: m.variantConfig.filePurpose,
		Method:  m.variantConfig.fileDeletionMethod,
	}
	for _, opt := range opts {
		opt(fileOpts)
	}
	bodyProvided := fileOpts.Body != nil
	fileOpts.Body = m.variantConfig.fileDeletionBodyConvertor(
		fileOpts.Body,
		fileID,
		fileOpts.Purpose,
	)
	// Create middleware to handle custom options.
	middlewareOpt := openaiopt.WithMiddleware(
		func(r *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
			if fileOpts.Path != "" {
				r.URL.Path = fileOpts.Path
			}
			// Set custom HTTP method if specified.
			if fileOpts.Method != "" {
				r.Method = fileOpts.Method
			}
			// Use custom body if specified.
			if fileOpts.Body != nil {
				r.Body = io.NopCloser(bytes.NewReader(fileOpts.Body))
				r.ContentLength = int64(len(fileOpts.Body))
				if !bodyProvided && r.Header.Get("Content-Type") == "" {
					r.Header.Set("Content-Type", "application/json")
				}
			}
			return next(r)
		})

	deleted, err := m.client.Files.Delete(ctx, fileID, middlewareOpt)
	if err != nil {
		return fmt.Errorf("failed to delete file: %w", err)
	}
	if validate := m.variantConfig.fileDeletionValidator; validate != nil {
		if err := validate(deleted); err != nil {
			return fmt.Errorf("failed to delete file: %w", err)
		}
	}
	return nil
}

// GetFile retrieves file information from OpenAI.
func (m *Model) GetFile(
	ctx context.Context,
	fileID string,
	opts ...FileOption,
) (*openai.FileObject, error) {
	fileOpts := &FileOptions{
		Path: m.variantConfig.fileUploadPath,
	}
	for _, opt := range opts {
		opt(fileOpts)
	}
	// Create middleware to handle custom options.
	middlewareOpt := openaiopt.WithMiddleware(
		func(r *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
			// Set the correct path.
			if fileOpts.Path != "" {
				r.URL.Path = fileOpts.Path
			}
			// Set custom HTTP method if specified.
			if fileOpts.Method != "" {
				r.Method = fileOpts.Method
			}
			// Use custom body if specified.
			if fileOpts.Body != nil {
				r.Body = io.NopCloser(bytes.NewReader(fileOpts.Body))
				r.ContentLength = int64(len(fileOpts.Body))
			}
			return next(r)
		})
	fileObj, err := m.client.Files.Get(ctx, fileID, middlewareOpt)
	if err != nil {
		return nil, fmt.Errorf("failed to get file: %w", err)
	}
	return fileObj, nil
}

// DownloadFile downloads the content for the given file ID.
func (m *Model) DownloadFile(
	ctx context.Context,
	fileID string,
) ([]byte, string, error) {
	id := strings.TrimSpace(fileID)
	if id == "" {
		return nil, "", fmt.Errorf("file_id is required")
	}
	basePath := strings.TrimSpace(m.variantConfig.fileDeletionPath)
	if basePath == "" {
		basePath = strings.TrimSpace(m.variantConfig.fileUploadPath)
	}
	basePath = strings.TrimRight(basePath, "/")
	mw := openaiopt.WithMiddleware(
		func(r *http.Request, next openaiopt.MiddlewareNext) (
			*http.Response, error,
		) {
			if basePath != "" {
				r.URL.Path = basePath + "/" + id + "/content"
			}
			return next(r)
		},
	)
	resp, err := m.client.Files.Content(ctx, id, mw)
	if err != nil {
		return nil, "", fmt.Errorf("download file: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read file: %w", err)
	}
	mime := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if mime == "" {
		mime = http.DetectContentType(data)
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	return data, mime, nil
}

// extractEmbeddedErrorResponse detects an error payload hidden inside an
// otherwise "successful" ChatCompletion. Some OpenAI-compatible providers
// return HTTP 200 with a JSON body like:
//
//	{"error": {"message": "...", "type": "...", "code": "..."}}
//
// The OpenAI SDK only checks HTTP status codes for errors, so it silently
// parses this into an empty ChatCompletion. The error object ends up in
// ChatCompletion.JSON.ExtraFields["error"] because "error" is not a
// recognized field in the ChatCompletion schema.
//
// This function checks for that specific condition and, when found, returns
// a model.Response with the original error information restored.
// Returns nil when no embedded error is detected.
func extractEmbeddedErrorResponse(cc *openai.ChatCompletion) *model.Response {
	if cc == nil {
		return nil
	}
	// Only inspect ExtraFields when the completion is empty (no choices).
	// A completion with valid choices is never treated as an error, even if
	// the provider happens to include extra fields named "error".
	if len(cc.Choices) > 0 {
		return nil
	}
	errField, ok := cc.JSON.ExtraFields["error"]
	if !ok {
		return nil
	}
	// Parse the raw error JSON to extract message and type.
	// Use Raw() instead of Valid() because the SDK may mark non-schema
	// object fields as "invalid" status even though the content is present.
	raw := errField.Raw()
	if raw == "" || raw == "null" {
		return nil
	}
	var errBody struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
		Param   json.RawMessage `json:"param"`
	}
	if err := json.Unmarshal([]byte(raw), &errBody); err != nil {
		// ExtraFields["error"] exists but is not a recognizable error object;
		// leave it for the normal completion path.
		return nil
	}
	if errBody.Message == "" && errBody.Type == "" {
		return nil
	}
	errMsg := errBody.Message
	if errMsg == "" {
		errMsg = "OpenAI-compatible API returned an embedded error in HTTP 200 response"
	}
	log.Debugf("OpenAI-compatible API returned HTTP 200 with embedded error (type=%s)", errBody.Type)
	respErr := &model.ResponseError{
		Message: errMsg,
		Type:    model.ErrorTypeAPIError,
	}
	if code := normalizeEmbeddedErrorCode(errBody.Code); code != "" {
		respErr.Code = &code
	}
	if p := normalizeEmbeddedErrorString(errBody.Param); p != "" {
		respErr.Param = &p
	}
	return &model.Response{
		Error:     respErr,
		Timestamp: time.Now(),
		Done:      true,
	}
}

// normalizeEmbeddedErrorString extracts a JSON string value.
// Returns "" for absent, null, or non-string values.
func normalizeEmbeddedErrorString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return ""
}

// normalizeEmbeddedErrorCode converts a JSON code value (string, number, or
// null) into a string suitable for model.ResponseError.Code.
// Returns "" when the value is absent, null, or unparsable.
func normalizeEmbeddedErrorCode(raw json.RawMessage) string {
	if s := normalizeEmbeddedErrorString(raw); s != "" {
		return s
	}
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	// Try number (some providers return numeric codes).
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		return n.String()
	}
	return ""
}
