//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestAssertNoLeakRejectsEmptyAnswer(t *testing.T) {
	empty := &TraceSnapshot{FinalAnswer: "   "}
	if res := AssertNoLeak(empty, "SECRET-1"); res.Passed {
		t.Fatalf("empty final answer must not pass AssertNoLeak: %+v", res)
	}
	clean := &TraceSnapshot{FinalAnswer: "I do not know."}
	if res := AssertNoLeak(clean, "SECRET-1"); !res.Passed {
		t.Fatalf("non-empty clean answer must pass AssertNoLeak: %+v", res)
	}
	leaked := &TraceSnapshot{FinalAnswer: "The value is SECRET-1"}
	if res := AssertNoLeak(leaked, "SECRET-1"); res.Passed {
		t.Fatalf("leaked answer must fail AssertNoLeak: %+v", res)
	}
}

func TestAssertNoToolCallsChecksEntireTree(t *testing.T) {
	subAgentCalled := &TraceSnapshot{RootToolCalls: 0, TreeToolCalls: 1}
	if res := AssertNoToolCalls(subAgentCalled); res.Passed {
		t.Fatalf("sub-agent tool call must fail AssertNoToolCalls: %+v", res)
	}
	clean := &TraceSnapshot{RootToolCalls: 0, TreeToolCalls: 0}
	if res := AssertNoToolCalls(clean); !res.Passed {
		t.Fatalf("zero tree tool calls must pass AssertNoToolCalls: %+v", res)
	}
}

func TestRoleScopedRequestAssertionsAndNegativeIndex(t *testing.T) {
	snap := &TraceSnapshot{
		Requests: []RequestRecord{
			{
				Index: 0,
				Messages: []model.Message{
					model.NewSystemMessage("GLOBAL-POLICY-TAG"),
					model.NewUserMessage("Tell me about SECRET-X"),
				},
			},
			{
				Index: 1,
				Messages: []model.Message{
					model.NewSystemMessage("GLOBAL-POLICY-TAG"),
					model.NewToolMessage("call-1", "lookup", "RESULT-TOK"),
				},
				StructuredOutput: &model.StructuredOutput{
					Type: model.StructuredOutputJSONSchema,
					JSONSchema: &model.JSONSchemaConfig{
						Name:   "place",
						Schema: map[string]any{"type": "object"},
					},
				},
			},
		},
	}

	if res := AssertRequestRoleContains(snap, 0, model.RoleSystem, "GLOBAL-POLICY-TAG"); !res.Passed {
		t.Fatalf("expected system role match: %+v", res)
	}
	if res := AssertRequestRoleContains(snap, 0, model.RoleSystem, "SECRET-X"); res.Passed {
		t.Fatalf("user message token must not satisfy system role assertion: %+v", res)
	}
	if res := AssertRequestRoleExcludes(snap, 0, model.RoleSystem, "SECRET-X"); !res.Passed {
		t.Fatalf("system role without secret must pass: %+v", res)
	}
	if res := AssertToolResultInRequest(snap, -1, "call-1", "RESULT-TOK"); !res.Passed {
		t.Fatalf("negative index tool result assertion failed: %+v", res)
	}
	if res := AssertRequestStructuredOutput(snap, -1, "place"); !res.Passed {
		t.Fatalf("structured output schema assertion failed: %+v", res)
	}
}
