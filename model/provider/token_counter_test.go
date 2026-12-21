//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package provider

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/gemini"
	"trpc.group/trpc-go/trpc-agent-go/model/huggingface"
)

func TestConfiguredTokenCounter(t *testing.T) {
	for _, name := range []string{"openai", "anthropic", "gemini", "ollama", "hunyuan", "huggingface"} {
		t.Run(name, func(t *testing.T) {
			build := func(counter model.TokenCounter) (model.Model, error) {
				if name == "huggingface" {
					return huggingface.New("test", huggingface.WithAPIKey("offline"),
						huggingface.WithTokenCounter(counter))
				}
				// Avoid model discovery and external credentials in constructor tests.
				const window = 8192
				return Model(name, "test", WithContextWindow(window), WithTokenCounter(counter),
					WithGeminiOption(gemini.WithGeminiClientConfig(&genai.ClientConfig{
						APIKey: "offline", Backend: genai.BackendGeminiAPI,
					})))
			}
			m, err := build(nil)
			require.NoError(t, err)
			require.Nil(t, m.(model.TokenCounterProvider).TokenCounter())

			// Even an explicitly supplied SimpleTokenCounter must override the
			// process default, independent of whether tailoring is enabled.
			counter := model.NewSimpleTokenCounter()
			m, err = build(counter)
			require.NoError(t, err)
			require.Same(t, counter, m.(model.TokenCounterProvider).TokenCounter())
		})
	}
}
