//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveContextWindow(t *testing.T) {
	tests := []struct {
		name      string
		modelName string
		expected  int
	}{
		{
			name:      "empty model name",
			modelName: "",
			expected:  128000,
		},
		{
			name:      "exact match - GPT-4",
			modelName: "gpt-4",
			expected:  8192,
		},
		{
			name:      "exact match - GPT-4o",
			modelName: "gpt-4o",
			expected:  128000,
		},
		{
			name:      "exact match - Claude-3-Opus",
			modelName: "claude-3-opus",
			expected:  200000,
		},
		{
			name:      "exact match - GPT-5.2",
			modelName: "gpt-5.2",
			expected:  400000,
		},
		{
			name:      "exact match - GPT-5.6 alias",
			modelName: "gpt-5.6",
			expected:  1047576,
		},
		{
			name:      "exact match - GPT-5.6 Terra",
			modelName: "gpt-5.6-terra",
			expected:  1047576,
		},
		{
			name:      "exact match - GPT-5.4",
			modelName: "gpt-5.4",
			expected:  1047576,
		},
		{
			name:      "exact match - GPT-5.4-pro",
			modelName: "gpt-5.4-pro",
			expected:  1047576,
		},
		{
			name:      "exact match - GPT-5.5",
			modelName: "gpt-5.5",
			expected:  1047576,
		},
		{
			name:      "exact match - GPT-5.5-pro",
			modelName: "gpt-5.5-pro",
			expected:  1047576,
		},
		{
			name:      "exact match - GPT-5.3-Codex",
			modelName: "gpt-5.3-codex",
			expected:  400000,
		},
		{
			name:      "exact match - GPT-5.2-codex",
			modelName: "gpt-5.2-codex",
			expected:  400000,
		},
		{
			name:      "exact match - GPT-5.2-chat-latest",
			modelName: "gpt-5.2-chat-latest",
			expected:  128000,
		},
		{
			name:      "exact match - GPT-5.1-chat-latest",
			modelName: "gpt-5.1-chat-latest",
			expected:  128000,
		},
		{
			name:      "exact match - GPT-5.1-codex-mini",
			modelName: "gpt-5.1-codex-mini",
			expected:  400000,
		},
		{
			name:      "exact match - GPT-5-pro",
			modelName: "gpt-5-pro",
			expected:  400000,
		},
		{
			name:      "exact match - GPT-5-chat-latest",
			modelName: "gpt-5-chat-latest",
			expected:  128000,
		},
		{
			name:      "exact match - Claude Sonnet 4.6",
			modelName: "claude-sonnet-4-6",
			expected:  1000000,
		},
		{
			name:      "exact match - Claude Fable 5",
			modelName: "claude-fable-5",
			expected:  1000000,
		},
		{
			name:      "exact match - Claude Mythos 5",
			modelName: "claude-mythos-5",
			expected:  1000000,
		},
		{
			name:      "exact match - Claude Opus 5",
			modelName: "claude-opus-5",
			expected:  1000000,
		},
		{
			name:      "exact match - Claude Sonnet 5",
			modelName: "claude-sonnet-5",
			expected:  1000000,
		},
		{
			name:      "exact match - Claude Opus 4.8 alias",
			modelName: "claude-opus-4-8",
			expected:  1000000,
		},
		{
			name:      "exact match - Claude Opus 4.5 alias",
			modelName: "claude-opus-4-5",
			expected:  200000,
		},
		{
			name:      "exact match - Claude Sonnet 4.5 alias",
			modelName: "claude-sonnet-4-5",
			expected:  200000,
		},
		{
			name:      "exact match - Claude Haiku 4.5 alias",
			modelName: "claude-haiku-4-5",
			expected:  200000,
		},
		{
			name:      "exact match - GLM-5",
			modelName: "glm-5",
			expected:  200000,
		},
		{
			name:      "exact match - GLM-5 Hugging Face repo",
			modelName: "zai-org/glm-5",
			expected:  200000,
		},
		{
			name:      "exact match - GLM-4.5-Air Hugging Face repo",
			modelName: "zai-org/glm-4.5-air",
			expected:  128000,
		},
		{
			name:      "exact match - GLM-5.1",
			modelName: "glm-5.1",
			expected:  200000,
		},
		{
			name:      "exact match - GLM-5-Turbo",
			modelName: "glm-5-turbo",
			expected:  200000,
		},
		{
			name:      "exact match - GLM-4.5-Air",
			modelName: "glm-4.5-air",
			expected:  128000,
		},
		{
			name:      "exact match - Qwen3-Max",
			modelName: "qwen3-max",
			expected:  262144,
		},
		{
			name:      "exact match - Qwen3.5-Plus",
			modelName: "qwen3.5-plus",
			expected:  1000000,
		},
		{
			name:      "exact match - Qwen-Max",
			modelName: "qwen-max",
			expected:  32768,
		},
		{
			name:      "exact match - Qwen-Max-Latest",
			modelName: "qwen-max-latest",
			expected:  131072,
		},
		{
			name:      "exact match - Qwen-Plus",
			modelName: "qwen-plus",
			expected:  1000000,
		},
		{
			name:      "exact match - DeepSeek chat",
			modelName: "deepseek-chat",
			expected:  131072,
		},
		{
			name:      "exact match - DeepSeek v4 pro",
			modelName: "deepseek-v4-pro",
			expected:  1048576,
		},
		{
			name:      "exact match - DeepSeek v4 flash",
			modelName: "deepseek-v4-flash",
			expected:  1048576,
		},
		{
			name:      "exact match - Qwen2.5 72B Instruct (model-card full window)",
			modelName: "qwen2.5-72b-instruct",
			expected:  131072,
		},
		{
			name:      "exact match - Qwen2 72B Instruct (model-card full window)",
			modelName: "qwen2-72b-instruct",
			expected:  131072,
		},
		{
			name:      "exact match - Kimi K2.5",
			modelName: "kimi-k2.5",
			expected:  256000,
		},
		{
			name:      "exact match - Kimi K2.6",
			modelName: "kimi-k2.6",
			expected:  256000,
		},
		{
			name:      "exact match - Kimi K2.7 Code",
			modelName: "kimi-k2.7-code",
			expected:  256000,
		},
		{
			name:      "exact match - Kimi K2.7 Code HighSpeed",
			modelName: "kimi-k2.7-code-highspeed",
			expected:  256000,
		},
		{
			name:      "exact match - Moonshot V1 128k",
			modelName: "moonshot-v1-128k",
			expected:  131072,
		},
		{
			name:      "exact match - Kimi K2 legacy preview",
			modelName: "kimi-k2-0711-preview",
			expected:  128000,
		},
		{
			name:      "exact match - MiniMax M4",
			modelName: "MiniMax-M4",
			expected:  1000000,
		},
		{
			name:      "exact match - MiniMax M3",
			modelName: "minimax-m3",
			expected:  1000000,
		},
		{
			name:      "exact match - MiniMax M3.1 Flash",
			modelName: "minimax-m3.1-flash",
			expected:  1000000,
		},
		{
			name:      "exact match - MiniMax M2.7",
			modelName: "minimax-m2.7",
			expected:  204800,
		},
		{
			name:      "case insensitive match",
			modelName: "GPT-4O",
			expected:  128000,
		},
		{
			name:      "case insensitive match uppercase",
			modelName: "CLAUDE-3-OPUS",
			expected:  200000,
		},
		{
			name:      "prefix match - Gemini prefix",
			modelName: "gemini-1.5-pro",
			expected:  2097152,
		},
		{
			name:      "exact match - Gemini 3 Pro official preview ID",
			modelName: "gemini-3-pro-preview",
			expected:  1048576,
		},
		{
			name:      "exact match - Gemini 3.1 Pro preview",
			modelName: "gemini-3.1-pro-preview",
			expected:  1048576,
		},
		{
			name:      "exact match - Gemini 3.5 Flash stable",
			modelName: "gemini-3.5-flash",
			expected:  1048576,
		},
		{
			name:      "exact match - Mistral Large 3 API ID",
			modelName: "mistral-large-2512",
			expected:  262144,
		},
		{
			name:      "exact match - Mistral Large 3 latest alias",
			modelName: "mistral-large-latest",
			expected:  262144,
		},
		{
			name:      "exact match - Mistral Medium 3.5 API ID",
			modelName: "mistral-medium-3-5",
			expected:  262144,
		},
		{
			name:      "exact match - Mistral Small 4 API ID",
			modelName: "mistral-small-2603",
			expected:  262144,
		},
		{
			name:      "exact match - Pixtral 12B first-party snapshot",
			modelName: "pixtral-12b-2409",
			expected:  131072,
		},
		{
			name:      "longest prefix match - GPT-5.4 snapshot",
			modelName: "gpt-5.4-2026-03-05",
			expected:  1047576,
		},
		{
			name:      "longest prefix match - GPT-5.5 snapshot",
			modelName: "gpt-5.5-2026-04-23",
			expected:  1047576,
		},
		{
			name:      "longest prefix match - GPT-5.6 snapshot",
			modelName: "gpt-5.6-sol-2026-07-09",
			expected:  1047576,
		},
		{
			name:      "longest prefix match - GPT-5.4 mini snapshot",
			modelName: "gpt-5.4-mini-2026-03-17",
			expected:  400000,
		},
		{
			name:      "prefix match - Claude alias snapshot with at separator",
			modelName: "claude-opus-4-5@20251101",
			expected:  200000,
		},
		{
			name:      "no prefix match without separator boundary",
			modelName: "gpt-5.4x",
			expected:  128000,
		},
		{
			name:      "unknown model fallback",
			modelName: "unknown-model",
			expected:  128000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ResolveContextWindow(tt.modelName)
			assert.Equal(t, tt.expected, result, "ResolveContextWindow(%q) should return expected value", tt.modelName)
		})
	}
}

func TestLookupContextWindow(t *testing.T) {
	tests := []struct {
		name      string
		modelName string
		expected  int
		ok        bool
	}{
		{
			name:      "exact match",
			modelName: "gpt-4o",
			expected:  128000,
			ok:        true,
		},
		{
			name:      "case insensitive match",
			modelName: "GPT-4O",
			expected:  128000,
			ok:        true,
		},
		{
			name:      "prefix match",
			modelName: "gpt-4o-mini-preview",
			expected:  128000,
			ok:        true,
		},
		{
			name:      "new provider exact match",
			modelName: "minimax-m2.5-highspeed",
			expected:  204800,
			ok:        true,
		},
		{
			name:      "separator boundary prefix match",
			modelName: "glm-5@latest",
			expected:  200000,
			ok:        true,
		},
		{
			name:      "qwen snapshot prefix match",
			modelName: "qwen-max-2025-01-25",
			expected:  32768,
			ok:        true,
		},
		{
			name:      "OpenAI chat-latest exact match avoids broader prefix",
			modelName: "gpt-5.2-chat-latest",
			expected:  128000,
			ok:        true,
		},
		{
			name:      "Gemini replacement exact match",
			modelName: "gemini-3.1-pro-preview",
			expected:  1048576,
			ok:        true,
		},
		{
			name:      "Gemini 3.5 Flash stable exact match",
			modelName: "gemini-3.5-flash",
			expected:  1048576,
			ok:        true,
		},
		{
			name:      "Mistral Large 3 latest alias exact match",
			modelName: "mistral-large-latest",
			expected:  262144,
			ok:        true,
		},
		{
			name:      "Mistral Large 3 OpenRouter slug exact match",
			modelName: "mistralai/mistral-large-2512",
			expected:  262144,
			ok:        true,
		},
		{
			name:      "Mistral Medium 3.5 OpenRouter slug exact match",
			modelName: "mistralai/mistral-medium-3-5",
			expected:  262144,
			ok:        true,
		},
		{
			name:      "Mistral Small 4 OpenRouter slug exact match",
			modelName: "mistralai/mistral-small-2603",
			expected:  262144,
			ok:        true,
		},
		{
			name:      "Pixtral 12B exact match avoids OpenRouter cap prefix",
			modelName: "pixtral-12b-2409",
			expected:  131072,
			ok:        true,
		},
		{
			name:      "Pixtral 12B Hugging Face repo exact match",
			modelName: "mistralai/pixtral-12b-2409",
			expected:  131072,
			ok:        true,
		},
		{
			name:      "hugging face repo exact match",
			modelName: "zai-org/glm-4.7-flash",
			expected:  200000,
			ok:        true,
		},
		{
			name:      "no boundary prefix match",
			modelName: "glm-5x",
			expected:  0,
			ok:        false,
		},
		{
			name:      "unknown model",
			modelName: "unknown-model",
			expected:  0,
			ok:        false,
		},
		{
			name:      "empty model",
			modelName: "",
			expected:  0,
			ok:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, ok := LookupContextWindow(tt.modelName)
			assert.Equal(t, tt.expected, result)
			assert.Equal(t, tt.ok, ok)
		})
	}
}

func TestIsModelPrefixMatch(t *testing.T) {
	tests := []struct {
		name      string
		modelName string
		prefix    string
		expected  bool
	}{
		{
			name:      "exact match",
			modelName: "glm-5",
			prefix:    "glm-5",
			expected:  true,
		},
		{
			name:      "hyphen separator match",
			modelName: "qwen-max-2025-01-25",
			prefix:    "qwen-max",
			expected:  true,
		},
		{
			name:      "at separator match",
			modelName: "claude-opus-4-5@20251101",
			prefix:    "claude-opus-4-5",
			expected:  true,
		},
		{
			name:      "colon separator match",
			modelName: "glm-5:latest",
			prefix:    "glm-5",
			expected:  true,
		},
		{
			name:      "prefix without valid separator",
			modelName: "gpt-5.4x",
			prefix:    "gpt-5.4",
			expected:  false,
		},
		{
			name:      "no prefix match",
			modelName: "kimi-k2.5",
			prefix:    "glm-5",
			expected:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isModelPrefixMatch(tt.modelName, tt.prefix))
		})
	}
}

func TestGetAllModelContextWindows(t *testing.T) {
	// Test that GetAllModelContextWindows returns a copy
	original := GetAllModelContextWindows()

	require.NotNil(t, original, "GetAllModelContextWindows should not return nil")
	assert.NotEmpty(t, original, "GetAllModelContextWindows should not return empty map")

	// Test that modifying the returned map doesn't affect the original
	original["test-model"] = 12345
	after := GetAllModelContextWindows()

	assert.NotContains(t, after, "test-model", "Modifying returned map should not affect the original")
}

func TestConcurrentResolveContextWindow(t *testing.T) {
	// Test concurrent access to ResolveContextWindow
	done := make(chan bool, 10)

	for i := 0; i < 10; i++ {
		go func() {
			defer func() { done <- true }()

			// Test various model names concurrently
			models := []string{"GPT-4", "GPT-4o", "Claude-3-Opus", "Gemini-1.5-Pro", "unknown-model"}
			for _, model := range models {
				result := ResolveContextWindow(model)
				assert.Positive(t, result, "ResolveContextWindow(%q) should return positive value", model)
			}
		}()
	}

	// Wait for all goroutines to complete
	for i := 0; i < 10; i++ {
		<-done
	}
}

func TestResolveMaxOutputTokens(t *testing.T) {
	tests := []struct {
		name      string
		modelName string
		expected  int
	}{
		{name: "empty model name", modelName: "", expected: 0},
		{name: "exact gpt-4o", modelName: "gpt-4o", expected: 16384},
		{name: "prefix gpt-4o-mini", modelName: "gpt-4o-mini", expected: 16384},
		{name: "prefix o1-mini snapshot", modelName: "o1-mini-2024-09-12", expected: 65536},
		{name: "exact gpt-5.2", modelName: "gpt-5.2", expected: 128000},
		{name: "exact gpt-5.2 chat latest", modelName: "gpt-5.2-chat-latest", expected: 16384},
		{name: "exact gpt-5.6 alias", modelName: "gpt-5.6", expected: 128000},
		{name: "exact gpt-5.6 Luna", modelName: "gpt-5.6-luna", expected: 128000},
		{name: "exact gpt-5.3 Codex", modelName: "gpt-5.3-codex", expected: 128000},
		{name: "gpt-5.4 mini", modelName: "gpt-5.4-mini", expected: 128000},
		{name: "claude fable 5", modelName: "claude-fable-5", expected: 128000},
		{name: "claude mythos 5", modelName: "claude-mythos-5", expected: 128000},
		{name: "claude opus 5", modelName: "claude-opus-5", expected: 128000},
		{name: "claude sonnet 5", modelName: "claude-sonnet-5", expected: 128000},
		{name: "claude opus 4.8", modelName: "claude-opus-4-8", expected: 128000},
		{name: "claude sonnet 4.6", modelName: "claude-sonnet-4-6", expected: 128000},
		{name: "claude 3.7 sonnet", modelName: "claude-3-7-sonnet-20250219", expected: 64000},
		{name: "claude prefix", modelName: "claude-3-5-sonnet-20241022", expected: 8192},
		{name: "gemini flash", modelName: "gemini-2.5-flash", expected: 65536},
		{name: "deepseek reasoner", modelName: "deepseek-reasoner", expected: 393216},
		{name: "deepseek v4 pro", modelName: "deepseek-v4-pro", expected: 393216},
		{name: "minimax m4", modelName: "MiniMax-M4", expected: 262144},
		{name: "minimax m3.1 flash", modelName: "MiniMax-M3.1-Flash", expected: 524288},
		{name: "minimax m3", modelName: "MiniMax-M3", expected: 32768},
		{name: "unknown model", modelName: "not-a-real-model", expected: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, ResolveMaxOutputTokens(tt.modelName))
		})
	}
}
