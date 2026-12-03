//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package modelrequest

import "trpc.group/trpc-go/trpc-agent-go/model"

type interruptedToolResultSupport interface {
	SupportsInterruptedToolResults() bool
}

// SupportsInterruptedToolResults reports whether m supports request-only
// projection of interrupted tool results (currently OpenAI Chat Completions).
func SupportsInterruptedToolResults(m model.Model) bool {
	if m == nil {
		return false
	}
	s, ok := m.(interruptedToolResultSupport)
	return ok && s.SupportsInterruptedToolResults()
}

// CandidatesSupportInterruptedToolResults reports whether every routing
// candidate in candidates supports request-only interrupted tool results.
func CandidatesSupportInterruptedToolResults(candidates []model.Model) bool {
	if len(candidates) == 0 {
		return false
	}
	for _, candidate := range candidates {
		if !SupportsInterruptedToolResults(candidate) {
			return false
		}
	}
	return true
}
