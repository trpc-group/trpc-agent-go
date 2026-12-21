//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package trace defines trace name constants following OpenTelemetry semantic conventions.
package trace

// Telemetry attributes constants for tracing spans.
// Reference: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/gen-ai/gen-ai-agent-spans.md#spans
const (
	// ResourceServiceNamespace defines the service namespace for trpc-go-agent.
	ResourceServiceNamespace = "trpc-go-agent"
	// ResourceServiceName defines the service name for telemetry.
	ResourceServiceName = "telemetry"
	// ResourceServiceVersion defines the version of the telemetry service.
	ResourceServiceVersion = "v0.1.0"

	// KeyEventID is the attribute key for event ID.
	KeyEventID = "trpc.go.agent.event_id"
	// KeyInvocationID is the attribute key for invocation ID.
	KeyInvocationID = "trpc.go.agent.invocation_id"
	// KeyLLMRequest is the attribute key for LLM request payload.
	KeyLLMRequest = "trpc.go.agent.llm_request"
	// KeyLLMResponse is the attribute key for LLM response payload.
	KeyLLMResponse = "trpc.go.agent.llm_response"

	// KeyRunnerName is the attribute key for runner name.
	KeyRunnerName = "trpc.go.agent.runner.name"
	// KeyRunnerUserID is the attribute key for runner user ID.
	KeyRunnerUserID = "trpc.go.agent.runner.user_id"
	// KeyRunnerSessionID is the attribute key for runner session ID.
	KeyRunnerSessionID = "trpc.go.agent.runner.session_id"
	// KeyRunnerInput is the attribute key for runner input.
	KeyRunnerInput = "trpc.go.agent.runner.input"
	// KeyRunnerOutput is the attribute key for runner output.
	KeyRunnerOutput = "trpc.go.agent.runner.output"

	// KeyTRPCAgentGoAppName is the attribute key for application name.
	KeyTRPCAgentGoAppName = "trpc_go_agent.app.name"
	// KeyTRPCAgentGoUserID is the attribute key for user ID.
	KeyTRPCAgentGoUserID = "trpc_go_agent.user.id"
	// KeyTRPCAgentGoClientTimeToFirstToken is the attribute key for time to first token metric.
	KeyTRPCAgentGoClientTimeToFirstToken = "trpc_agent_go.client.time_to_first_token" // #nosec G101 - this is a metric key name, not a credential.

	// KeyGenAIAppName is the attribute key for GenAI application name.
	KeyGenAIAppName = "gen_ai.app.name"
	// KeyGenAIUserID is the attribute key for GenAI user ID.
	KeyGenAIUserID = "gen_ai.user.id"
	// KeyGenAIOperationName is the attribute key for GenAI operation name.
	KeyGenAIOperationName = "gen_ai.operation.name"
	// KeyGenAISystem is the attribute key for GenAI system identifier.
	KeyGenAISystem = "gen_ai.system"

	// KeyGenAIRequestModel is the attribute key for the model used in the request.
	KeyGenAIRequestModel = "gen_ai.request.model"
	// KeyGenAIRequestIsStream is the attribute key for whether the request is streaming.
	KeyGenAIRequestIsStream = "gen_ai.request.is_stream"
	// KeyGenAIRequestChoiceCount is the attribute key for the number of choices in the request.
	KeyGenAIRequestChoiceCount = "gen_ai.request.choice.count"
	// KeyGenAIInputMessages is the deprecated compatibility attribute key for
	// framework-shaped input messages. New integrations should prefer
	// KeyGenAIInputMessagesOTel.
	KeyGenAIInputMessages = "gen_ai.input.messages"
	// KeyGenAIInputMessagesOTel is the attribute key for OpenTelemetry-aligned
	// input messages encoded with role+parts.
	KeyGenAIInputMessagesOTel = "gen_ai.input.messages.otel"
	// KeyGenAIOutputMessages is the deprecated compatibility attribute key for
	// framework-shaped output messages. New integrations should prefer
	// KeyGenAIOutputMessagesOTel.
	KeyGenAIOutputMessages = "gen_ai.output.messages"
	// KeyGenAIOutputMessagesOTel is the attribute key for OpenTelemetry-aligned
	// output messages encoded with role+parts.
	KeyGenAIOutputMessagesOTel = "gen_ai.output.messages.otel"
	// KeyGenAIAgentName is the attribute key for agent name.
	KeyGenAIAgentName = "gen_ai.agent.name"
	// KeyGenAIAgentID is the attribute key for agent ID.
	KeyGenAIAgentID = "gen_ai.agent.id"
	// KeyGenAIConversationID is the attribute key for conversation ID.
	KeyGenAIConversationID = "gen_ai.conversation.id"
	// KeyGenAIUsageOutputTokens is the attribute key for output token count.
	KeyGenAIUsageOutputTokens = "gen_ai.usage.output_tokens" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageInputTokens is the attribute key for input token count.
	KeyGenAIUsageInputTokens = "gen_ai.usage.input_tokens" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageTotalTokens is the attribute key for provider-reported total
	// token count. It is only set when the model response includes a non-zero
	// TotalTokens value.
	// Note: This is an extension field; it is not part of the upstream GenAI
	// semantic conventions yet.
	KeyGenAIUsageTotalTokens = "gen_ai.usage.total_tokens" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageInputTokensCached is the attribute key for cached input token count.
	// Note: This is an extension field used to report prompt cache tokens; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageInputTokensCached = "gen_ai.usage.input_tokens.cached" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageInputTokensCacheRead is the attribute key for tokens read from cache (Anthropic).
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageInputTokensCacheRead = "gen_ai.usage.input_tokens.cache_read" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageInputTokensCacheCreation is the attribute key for tokens written to prompt cache.
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageInputTokensCacheCreation = "gen_ai.usage.input_tokens.cache_creation" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageInputTokensCacheAccounting describes whether input_tokens includes
	// ("inclusive") or excludes ("exclusive") prompt cache read/creation counts.
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageInputTokensCacheAccounting = "gen_ai.usage.input_tokens.cache_accounting" // #nosec G101 - this is a metric key name, not a credential.
	// ValueGenAIUsageInputTokensCacheAccountingInclusive indicates input_tokens includes prompt cache read/creation counts.
	ValueGenAIUsageInputTokensCacheAccountingInclusive = "inclusive" // #nosec G101 - this is an attribute value, not a credential.
	// ValueGenAIUsageInputTokensCacheAccountingExclusive indicates input_tokens excludes prompt cache read/creation counts.
	ValueGenAIUsageInputTokensCacheAccountingExclusive = "exclusive" // #nosec G101 - this is an attribute value, not a credential.
	// KeyGenAIUsageContextWindowLimit is the attribute key for the model context window limit in tokens.
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowLimit = "gen_ai.usage.context_window.limit" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageContextWindowUsedTokens is the attribute key for the tokens
	// occupying the context window. It uses normalized input tokens when the
	// provider reported usage and falls back to the local estimate otherwise.
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowUsedTokens = "gen_ai.usage.context_window.used_tokens" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageContextWindowEstimatedTokens is the attribute key for the local
	// estimate of the complete request (messages plus visible tool declarations).
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowEstimatedTokens = "gen_ai.usage.context_window.estimated_tokens" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageContextWindowInputTokenDelta is the attribute key for provider
	// input tokens minus the local estimate. It can include protocol, tokenizer,
	// and provider-side tailoring effects.
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowInputTokenDelta = "gen_ai.usage.context_window.input_token_delta" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageContextWindowUsageRatio is the attribute key for the context
	// window occupancy ratio (used tokens divided by the window limit).
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowUsageRatio = "gen_ai.usage.context_window.usage_ratio" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageContextWindowSegments is the attribute key for the JSON array
	// of context window segment estimates (category, source, name, tokens, ratio).
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowSegments = "gen_ai.usage.context_window.segments" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageContextWindowIncomplete is the attribute key for whether the
	// breakdown has known attribution gaps or counting errors.
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowIncomplete = "gen_ai.usage.context_window.incomplete" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIUsageContextWindowTailored is the attribute key for whether a model
	// adapter reported provider-side request transformation.
	// Note: This is an extension field; it is not part of the upstream GenAI semantic conventions yet.
	KeyGenAIUsageContextWindowTailored = "gen_ai.usage.context_window.tailored" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIProviderName is the attribute key for provider name.
	KeyGenAIProviderName = "gen_ai.provider.name"
	// KeyGenAIAgentDescription is the attribute key for agent description.
	KeyGenAIAgentDescription = "gen_ai.agent.description"
	// KeyGenAIResponseFinishReasons is the attribute key for response finish reasons.
	KeyGenAIResponseFinishReasons = "gen_ai.response.finish_reasons"
	// KeyGenAIResponseID is the attribute key for response ID.
	KeyGenAIResponseID = "gen_ai.response.id"
	// KeyGenAIResponseModel is the attribute key for the model used in the response.
	KeyGenAIResponseModel = "gen_ai.response.model"
	// KeyGenAIRequestStopSequences is the attribute key for stop sequences in the request.
	KeyGenAIRequestStopSequences = "gen_ai.request.stop_sequences"
	// KeyGenAIRequestFrequencyPenalty is the attribute key for frequency penalty parameter.
	KeyGenAIRequestFrequencyPenalty = "gen_ai.request.frequency_penalty"
	// KeyGenAIRequestMaxTokens is the attribute key for maximum tokens parameter.
	KeyGenAIRequestMaxTokens = "gen_ai.request.max_tokens" // #nosec G101 - this is a metric key name, not a credential.
	// KeyGenAIRequestPresencePenalty is the attribute key for presence penalty parameter.
	KeyGenAIRequestPresencePenalty = "gen_ai.request.presence_penalty"
	// KeyGenAIRequestTemperature is the attribute key for temperature parameter.
	KeyGenAIRequestTemperature = "gen_ai.request.temperature"
	// KeyGenAIRequestTopP is the attribute key for top-p sampling parameter.
	KeyGenAIRequestTopP = "gen_ai.request.top_p"

	// KeyGenAIRequestThinkingEnabled is the attribute key for thinking enabled parameter.
	// Note: This is a custom attribute not defined in OpenTelemetry semantic conventions for GenAI.
	KeyGenAIRequestThinkingEnabled = "gen_ai.request.thinking_enabled"

	// KeyGenAISystemInstructions is the attribute key for system instructions.
	KeyGenAISystemInstructions = "gen_ai.system_instructions"
	// KeyGenAITokenType is the attribute key for token type.
	KeyGenAITokenType = "gen_ai.token.type" // #nosec G101 - this is a metric key name, not a credential.

	// KeyGenAIToolName is the attribute key for tool name.
	KeyGenAIToolName = "gen_ai.tool.name"
	// KeyGenAIToolDescription is the attribute key for tool description.
	KeyGenAIToolDescription = "gen_ai.tool.description"
	// KeyGenAIToolCallID is the attribute key for tool call ID.
	KeyGenAIToolCallID = "gen_ai.tool.call.id"
	// KeyGenAIToolCallArguments is the attribute key for tool call arguments.
	KeyGenAIToolCallArguments = "gen_ai.tool.call.arguments"
	// KeyGenAIToolCallResult is the attribute key for tool call result.
	KeyGenAIToolCallResult = "gen_ai.tool.call.result"
	// KeyGenAIRequestToolDefinitions is the attribute key for tool definitions.
	KeyGenAIRequestToolDefinitions = "gen_ai.request.tool.definitions"

	// KeyErrorType is the attribute key for error type.
	// Reference: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/recording-errors.md#recording-errors-on-spans
	KeyErrorType = "error.type"
	// KeyErrorMessage is the attribute key for error message.
	// Reference: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/recording-errors.md#recording-errors-on-spans
	KeyErrorMessage = "error.message"
	// ValueDefaultErrorType is the default error type value for unknown errors.
	ValueDefaultErrorType = "_OTHER"

	// SystemTRPCGoAgent is the system identifier for trpc-go-agent.
	SystemTRPCGoAgent = "trpc.go.agent"

	KeyGenAITaskType = "gen_ai.task_type"
)
