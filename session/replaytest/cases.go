//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package replaytest

import (
	"encoding/json"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const (
	customSummaryFilterKey    = "agent/custom"
	unrelatedSummaryFilterKey = "agent/unrelated"
)

var caseEpoch = time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)

// PublicCases returns fresh instances of the standard replay matrix.
func PublicCases() []Case {
	return []Case{
		singleTurnCase(),
		multiTurnCase(),
		toolCallCase(),
		stateCRUDCase(),
		stateClearCase(),
		sessionReloadCase(),
		memoryCase(),
		memorySearchCase(),
		memoryRetryRecoveryCase(),
		summaryGenerationCase(),
		summaryUpdateCase(),
		summaryTruncationCase(),
		summaryFilterKeyCase(),
		trackCase(),
		eventPageCase(),
		sessionTTLCase(),
		concurrentCase(),
		concurrentStateCase(),
		concurrentMemoryCase(),
		concurrentSummaryCase(),
		concurrentTrackCase(),
	}
}

func sessionTTLCase() Case {
	return Case{
		Name:        "session_ttl",
		Description: "a backend-configured session TTL makes the session unobservable after its deadline",
		Requires:    []Capability{CapabilitySession, CapabilitySessionTTL},
		Steps: []Step{{
			Name: "session-expired", Kind: StepObserveSessionExpiration,
			Expiration: &ExpirationInput{Wait: 50 * time.Millisecond},
		}},
	}
}

func eventPageCase() Case {
	return Case{
		Name:        "event_page",
		Description: "offset pagination returns the requested chronological slice of recent events",
		Requires:    []Capability{CapabilitySession, CapabilityEventPage},
		Steps: []Step{
			messageStep("page-event-1", "page-event-1", 1, "user", model.RoleUser, "one", ""),
			messageStep("page-event-2", "page-event-2", 2, "assistant", model.RoleAssistant, "two", ""),
			messageStep("page-event-3", "page-event-3", 3, "user", model.RoleUser, "three", ""),
			messageStep("page-event-4", "page-event-4", 4, "assistant", model.RoleAssistant, "four", ""),
			messageStep("page-event-5", "page-event-5", 5, "user", model.RoleUser, "five", ""),
			{Name: "middle-page", Kind: StepGetEventPage, EventPage: &EventPageInput{Offset: 1, Limit: 2}},
		},
	}
}

func summaryGenerationCase() Case {
	return Case{
		Name:        "summary_generation",
		Description: "a newly generated full-session summary is persisted after the source events",
		Requires:    []Capability{CapabilitySession, CapabilitySummary},
		Steps: []Step{
			messageStep("summary-generation-user", "summary-generation-user", 1, "user", model.RoleUser, "alpha", ""),
			messageStep("summary-generation-assistant", "summary-generation-assistant", 2, "assistant", model.RoleAssistant, "beta", ""),
			{Name: "summary-generate", Kind: StepCreateSummary, Summary: &SummaryInput{Force: true}},
		},
	}
}

func sessionReloadCase() Case {
	return Case{
		Name:        "session_reload_continuity",
		Description: "events and state survive explicit reloads before later writes",
		Requires:    []Capability{CapabilitySession, CapabilitySessionState},
		Steps: []Step{
			messageStep("reload-user", "reload-user", 1, "user", model.RoleUser, "start", ""),
			stateStep("reload-state-initial", StateScopeSession, session.StateMap{"phase": []byte(`1`)}, nil),
			{Name: "reload-after-first-turn", Kind: StepReloadSession, Expect: &ReloadExpectation{
				Messages: []ExpectedMessage{{LogicalID: "reload-user", Text: "start", Role: model.RoleUser}},
				State:    session.StateMap{"phase": []byte("1")},
			}},
			messageStep("reload-assistant", "reload-assistant", 2, "assistant", model.RoleAssistant, "continued", ""),
			stateStep("reload-state-advanced", StateScopeSession, session.StateMap{"phase": []byte(`2`)}, nil),
			{Name: "reload-after-second-turn", Kind: StepReloadSession, Expect: &ReloadExpectation{
				Messages: []ExpectedMessage{{LogicalID: "reload-user", Text: "start", Role: model.RoleUser}, {LogicalID: "reload-assistant", Text: "continued", Role: model.RoleAssistant}},
				State:    session.StateMap{"phase": []byte("2")},
			}},
		},
	}
}

func singleTurnCase() Case {
	return Case{
		Name:        "single_turn_text",
		Description: "one user message and one assistant response",
		Requires:    []Capability{CapabilitySession},
		Steps: []Step{
			messageStep("append-user", "single-user", 1, "user", model.RoleUser, "hello", ""),
			messageStep("append-assistant", "single-assistant", 2, "assistant", model.RoleAssistant, "hello back", ""),
			{Name: "check-transcript", Kind: StepReloadSession, Expect: &ReloadExpectation{
				Messages: []ExpectedMessage{{LogicalID: "single-user", Text: "hello", Role: model.RoleUser}, {LogicalID: "single-assistant", Text: "hello back", Role: model.RoleAssistant}},
			}},
		},
	}
}

func multiTurnCase() Case {
	return Case{
		Name:        "multi_turn_order",
		Description: "three conversation turns preserve global event order",
		Requires:    []Capability{CapabilitySession},
		Steps: []Step{
			messageStep("turn-1-user", "turn-1-user", 1, "user", model.RoleUser, "first", ""),
			messageStep("turn-1-assistant", "turn-1-assistant", 2, "assistant", model.RoleAssistant, "one", ""),
			messageStep("turn-2-user", "turn-2-user", 3, "user", model.RoleUser, "second", ""),
			messageStep("turn-2-assistant", "turn-2-assistant", 4, "assistant", model.RoleAssistant, "two", ""),
			messageStep("turn-3-user", "turn-3-user", 5, "user", model.RoleUser, "third", ""),
			messageStep("turn-3-assistant", "turn-3-assistant", 6, "assistant", model.RoleAssistant, "three", ""),
		},
	}
}

func toolCallCase() Case {
	call := model.ToolCall{
		Type: "function",
		ID:   "call-weather-1",
		Function: model.FunctionDefinitionParam{
			Name:      "weather",
			Arguments: []byte(`{"city":"Shenzhen","units":"c"}`),
		},
	}
	toolEvent := responseEvent("tool-call", 2, "assistant", model.Response{
		ID:     "tool-call-response",
		Object: model.ObjectTypeChatCompletion,
		Model:  "replay-model",
		Done:   true,
		Choices: []model.Choice{{
			Index:   0,
			Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{call}},
		}},
	})
	toolEvent.Event.Event.Tag = "tool"
	toolResult := responseEvent("tool-result", 3, "tool", model.Response{
		ID:     "tool-result-response",
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Index: 0,
			Message: model.Message{
				Role:     model.RoleTool,
				Content:  `{"temperature":31}`,
				ToolID:   call.ID,
				ToolName: call.Function.Name,
			},
		}},
	})
	if err := event.SetExtension(toolResult.Event.Event, event.ToolCallArgsExtensionKey, map[string]json.RawMessage{
		call.ID: json.RawMessage(call.Function.Arguments),
	}); err != nil {
		panic(err)
	}
	return Case{
		Name:        "tool_call_roundtrip",
		Description: "tool call, response, arguments extension, tag, and role survive persistence",
		Requires:    []Capability{CapabilitySession},
		Steps: []Step{
			messageStep("tool-user", "tool-user", 1, "user", model.RoleUser, "weather?", ""),
			toolEvent,
			toolResult,
			messageStep("tool-assistant", "tool-assistant", 4, "assistant", model.RoleAssistant, "31 C", ""),
		},
	}
}

func stateCRUDCase() Case {
	stateEvent := messageStep("state-event", "state-event", 2, "assistant", model.RoleAssistant, "state updated", "")
	stateEvent.Event.Event.StateDelta = session.StateMap{
		"event_counter":      []byte(`1`),
		"app:event_counter":  []byte(`2`),
		"user:event_counter": []byte(`3`),
	}
	return Case{
		Name:         "state_crud",
		Description:  "app, user, session, and event-delta state obey overwrite and delete semantics",
		InitialState: session.StateMap{"seed": []byte(`{"ready":true}`)},
		Requires: []Capability{
			CapabilitySession,
			CapabilityAppState,
			CapabilityUserState,
			CapabilitySessionState,
		},
		Steps: []Step{
			messageStep("state-user", "state-user", 1, "user", model.RoleUser, "update state", ""),
			stateStep("app-initial", StateScopeApp, session.StateMap{"theme": []byte(`"light"`), "obsolete": []byte(`true`)}, nil),
			stateStep("app-overwrite-delete", StateScopeApp, session.StateMap{"theme": []byte(`"dark"`)}, []string{"obsolete"}),
			stateStep("user-initial", StateScopeUser, session.StateMap{"locale": []byte(`"zh-CN"`), "temporary": []byte(`1`)}, nil),
			stateStep("user-overwrite-delete", StateScopeUser, session.StateMap{"locale": []byte(`"en-US"`)}, []string{"temporary"}),
			stateStep("session-initial", StateScopeSession, session.StateMap{"draft": []byte(`{"step":1}`)}, nil),
			stateStep("session-overwrite", StateScopeSession, session.StateMap{"draft": []byte(`{"step":2}`)}, nil),
			stateEvent,
		},
	}
}

func stateClearCase() Case {
	return Case{
		Name:        "state_clear",
		Description: "app and user clear operations remove prior keys while preserving later writes",
		Requires: []Capability{
			CapabilitySession,
			CapabilityAppState,
			CapabilityUserState,
		},
		Steps: []Step{
			stateStep("app-before-clear", StateScopeApp, session.StateMap{"obsolete": []byte(`true`)}, nil),
			{Name: "app-clear", Kind: StepUpdateState, State: &StateInput{Scope: StateScopeApp, Clear: true}},
			stateStep("app-after-clear", StateScopeApp, session.StateMap{"after_clear": []byte(`"app"`)}, nil),
			stateStep("user-before-clear", StateScopeUser, session.StateMap{"obsolete": []byte(`true`)}, nil),
			{Name: "user-clear", Kind: StepUpdateState, State: &StateInput{Scope: StateScopeUser, Clear: true}},
			stateStep("user-after-clear", StateScopeUser, session.StateMap{"after_clear": []byte(`"user"`)}, nil),
		},
	}
}

func memoryCase() Case {
	eventTime := caseEpoch.Add(-24 * time.Hour)
	preference := &MemoryInput{
		Memory: "User prefers concise technical answers.",
		Topics: []string{"preference", "communication"},
		Metadata: &memory.Metadata{
			Kind: memory.KindFact,
		},
	}
	return Case{
		Name:        "memory_write_read",
		Description: "fact and episodic memories preserve content and metadata",
		Requires:    []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{
			{Name: "add-preference", Kind: StepAddMemory, Memory: preference},
			{
				Name: "add-episode",
				Kind: StepAddMemory,
				Memory: &MemoryInput{
					Memory: "User shipped the replay harness.",
					Topics: []string{"task", "experience"},
					Metadata: &memory.Metadata{
						Kind:         memory.KindEpisode,
						EventTime:    &eventTime,
						Participants: []string{"user", "reviewer"},
						Location:     "remote",
					},
				},
			},
		},
	}
}

func memoryRetryRecoveryCase() Case {
	retryable := &MemoryInput{
		Memory: "User prefers deterministic replay reports.",
		Topics: []string{"preference", "replay"},
		Metadata: &memory.Metadata{
			Kind: memory.KindFact,
		},
	}
	return Case{
		Name:                "memory_retry_recovery",
		ExpectedMemoryTexts: []string{retryable.Memory},
		Description:         "recovering from a pre-commit failure and repeating the memory write produces one durable entry",
		Requires:            []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{
			{
				Name: "initial-memory-write", Kind: StepAddMemory, Memory: retryable,
				Recovery: RecoveryRetryIdempotent, FailBeforeWrite: true,
			},
			{Name: "retry-memory-write", Kind: StepAddMemory, Memory: retryable},
		},
	}
}

func memorySearchCase() Case {
	return Case{
		Name:        "memory_search_ranking",
		Description: "memory search preserves ranked identities and similarity scores",
		Requires: []Capability{
			CapabilitySession,
			CapabilityMemory,
			CapabilityMemorySearch,
		},
		Steps: []Step{
			{
				Name: "add-primary-search-memory",
				Kind: StepAddMemory,
				Memory: &MemoryInput{
					Memory: "User prefers concise replay reports.",
					Topics: []string{"replay", "reports"},
				},
			},
			{
				Name: "add-secondary-search-memory",
				Kind: StepAddMemory,
				Memory: &MemoryInput{
					Memory: "User reviews replay documentation.",
					Topics: []string{"replay", "documentation"},
				},
			},
			{
				Name: "rank-replay-reports",
				Kind: StepSearchMemory,
				MemorySearch: &MemorySearchInput{
					Query: "replay reports",
					Options: memory.SearchOptions{
						MaxResults: 2,
					},
				},
			},
		},
		AllowedDiffs: []AllowedDiff{{
			BackendA: "*",
			BackendB: "*",
			Path:     "/memory_searches/*/*/score",
			Rule:     AllowedWithinDelta,
			Delta:    1e-9,
			Reason:   "memory similarity implementations may differ by floating-point rounding",
		}},
	}
}

func summaryUpdateCase() Case {
	return Case{
		Name:        "summary_update",
		Description: "a full-session summary is generated, persisted, and replaced after new events",
		Requires:    []Capability{CapabilitySession, CapabilitySummary},
		Steps: []Step{
			messageStep("summary-user-1", "summary-user-1", 1, "user", model.RoleUser, "alpha", ""),
			messageStep("summary-assistant-1", "summary-assistant-1", 2, "assistant", model.RoleAssistant, "beta", ""),
			{Name: "summary-create", Kind: StepCreateSummary, Summary: &SummaryInput{Force: true}},
			messageStep("summary-user-2", "summary-user-2", 3, "user", model.RoleUser, "gamma", ""),
			{Name: "summary-update", Kind: StepCreateSummary, Summary: &SummaryInput{Force: true}},
		},
	}
}

func summaryTruncationCase() Case {
	return Case{
		Name:        "summary_retained_tail",
		Description: "summary boundary plus post-summary events reconstruct the current context",
		Requires:    []Capability{CapabilitySession, CapabilitySummary},
		Steps: []Step{
			messageStep("history-user", "history-user", 1, "user", model.RoleUser, "old question", ""),
			messageStep("history-assistant", "history-assistant", 2, "assistant", model.RoleAssistant, "old answer", ""),
			{Name: "history-summary", Kind: StepCreateSummary, Summary: &SummaryInput{Force: true}},
			messageStep("tail-user", "tail-user", 3, "user", model.RoleUser, "new question", ""),
			messageStep("tail-assistant", "tail-assistant", 4, "assistant", model.RoleAssistant, "new answer", ""),
		},
	}
}

func summaryFilterKeyCase() Case {
	return Case{
		Name:        "summary_filter_key",
		Description: "branch summary ownership and boundary filter key remain distinct",
		Requires:    []Capability{CapabilitySession, CapabilitySummary},
		Steps: []Step{
			messageStep("custom-user", "custom-user", 1, "user", model.RoleUser, "question", customSummaryFilterKey),
			messageStep("custom-assistant", "custom-assistant", 2, "assistant", model.RoleAssistant, "answer", customSummaryFilterKey),
			messageStep("unrelated-assistant", "unrelated-assistant", 3, "assistant", model.RoleAssistant, "unrelated", unrelatedSummaryFilterKey),
			{Name: "custom-summary", Kind: StepCreateSummary, Summary: &SummaryInput{FilterKey: customSummaryFilterKey, Force: true}},
		},
	}
}

func trackCase() Case {
	return Case{
		Name:        "track_events",
		Description: "track name, type, invocation, status, error, and order survive persistence",
		Requires:    []Capability{CapabilitySession, CapabilityTrack},
		Steps: []Step{
			trackStep("tool-start", "tool/weather", 1, map[string]any{"type": "start", "invocation_id": "inv-tool", "status": "running"}),
			trackStep("tool-finish", "tool/weather", 2, map[string]any{"type": "finish", "invocation_id": "inv-tool", "status": "ok", "duration_ms": 12.4}),
			trackStep("subtask-error", "subtask/research", 3, map[string]any{"type": "error", "invocation_id": "inv-subtask", "status": "failed", "error": "timeout", "latency_ms": 99}),
		},
	}
}

func concurrentCase() Case {
	branchA := concurrentToolSteps("branch-a", 2, 4, "branch/a")
	branchB := concurrentToolSteps("branch-b", 3, 5, "branch/b")
	return Case{
		Name:        "concurrent_interleaving",
		Description: "parallel tool calls and responses may interleave globally but preserve branch-local causal order",
		Requires:    []Capability{CapabilitySession, CapabilityConcurrent},
		EventOrder:  EventOrderCausal,
		Steps: []Step{
			messageStep("parallel-user", "parallel-user", 1, "user", model.RoleUser, "run both tools", ""),
			{
				Name: "parallel-tools",
				Kind: StepConcurrent,
				Concurrent: [][]Step{
					branchA,
					branchB,
				},
			},
		},
	}
}

func concurrentToolSteps(prefix string, callOrdinal, resultOrdinal int, filterKey string) []Step {
	callID := "call-" + prefix
	toolName := "tool-" + prefix
	arguments := []byte(`{"branch":"` + prefix + `"}`)
	call := model.ToolCall{
		Type: "function",
		ID:   callID,
		Function: model.FunctionDefinitionParam{
			Name:      toolName,
			Arguments: arguments,
		},
	}
	callStep := responseEvent(prefix+"-1", callOrdinal, "assistant", model.Response{
		ID:        "response-" + prefix + "-call",
		Object:    model.ObjectTypeChatCompletion,
		Created:   caseEpoch.Add(time.Duration(callOrdinal) * time.Second).Unix(),
		Model:     "replay-model",
		Timestamp: caseEpoch.Add(time.Duration(callOrdinal) * time.Second),
		Done:      true,
		Choices: []model.Choice{{
			Index:   0,
			Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{call}},
		}},
	})
	event.WithBranch(filterKey)(callStep.Event.Event)
	callStep.Event.Event.FilterKey = filterKey
	callStep.Event.Event.Tag = "tool"

	resultStep := responseEvent(prefix+"-2", resultOrdinal, "tool", model.Response{
		ID:        "response-" + prefix + "-result",
		Object:    model.ObjectTypeToolResponse,
		Created:   caseEpoch.Add(time.Duration(resultOrdinal) * time.Second).Unix(),
		Timestamp: caseEpoch.Add(time.Duration(resultOrdinal) * time.Second),
		Done:      true,
		Choices: []model.Choice{{
			Index: 0,
			Message: model.Message{
				Role:     model.RoleTool,
				Content:  `{"branch":"` + prefix + `","status":"ok"}`,
				ToolID:   callID,
				ToolName: toolName,
			},
		}},
	})
	event.WithBranch(filterKey)(resultStep.Event.Event)
	resultStep.Event.Event.FilterKey = filterKey
	if err := event.SetExtension(resultStep.Event.Event, event.ToolCallArgsExtensionKey, map[string]json.RawMessage{
		callID: json.RawMessage(arguments),
	}); err != nil {
		panic(err)
	}
	return []Step{callStep, resultStep}
}

func concurrentStateCase() Case {
	return Case{
		Name:        "concurrent_state_writes",
		Description: "disjoint session state keys remain durable across concurrent updates",
		Requires: []Capability{
			CapabilitySession,
			CapabilitySessionState,
			CapabilityConcurrent,
			CapabilityConcurrentState,
		},
		Steps: []Step{{
			Name: "parallel-state",
			Kind: StepConcurrent,
			Concurrent: [][]Step{
				{stateStep("left-state", StateScopeSession, session.StateMap{"left": []byte("1")}, nil)},
				{stateStep("right-state", StateScopeSession, session.StateMap{"right": []byte("1")}, nil)},
			},
		}},
	}
}

func concurrentMemoryCase() Case {
	return Case{
		Name:                "concurrent_memory_writes",
		ExpectedMemoryTexts: []string{"left memory", "right memory"},
		Description:         "distinct memories remain durable across concurrent idempotent writes",
		Requires: []Capability{
			CapabilitySession,
			CapabilityMemory,
			CapabilityConcurrent,
			CapabilityConcurrentMemory,
		},
		Steps: []Step{{
			Name: "parallel-memory",
			Kind: StepConcurrent,
			Concurrent: [][]Step{
				{{Name: "left-memory", Kind: StepAddMemory, Memory: &MemoryInput{Memory: "left memory"}}},
				{{Name: "right-memory", Kind: StepAddMemory, Memory: &MemoryInput{Memory: "right memory"}}},
			},
		}},
	}
}

func concurrentSummaryCase() Case {
	return Case{
		Name:        "concurrent_summary_writes",
		Description: "disjoint filter-key summaries remain isolated across concurrent updates",
		Requires: []Capability{
			CapabilitySession,
			CapabilitySummary,
			CapabilityConcurrent,
			CapabilityConcurrentSummary,
		},
		Steps: []Step{
			messageStep("summary-user", "summary-user", 1, "user", model.RoleUser, "start", ""),
			messageStep("left-source", "left-source", 2, "assistant", model.RoleAssistant, "left", "summary/left"),
			messageStep("right-source", "right-source", 3, "assistant", model.RoleAssistant, "right", "summary/right"),
			{
				Name: "parallel-summary",
				Kind: StepConcurrent,
				Concurrent: [][]Step{
					{{Name: "left-summary", Kind: StepCreateSummary, Summary: &SummaryInput{FilterKey: "summary/left", Force: true}}},
					{{Name: "right-summary", Kind: StepCreateSummary, Summary: &SummaryInput{FilterKey: "summary/right", Force: true}}},
				},
			},
		},
	}
}

func concurrentTrackCase() Case {
	return Case{
		Name:        "concurrent_track_writes",
		Description: "distinct tracks retain their events across concurrent appends",
		Requires: []Capability{
			CapabilitySession,
			CapabilityTrack,
			CapabilityConcurrent,
			CapabilityConcurrentTrack,
		},
		Steps: []Step{{
			Name: "parallel-track",
			Kind: StepConcurrent,
			Concurrent: [][]Step{
				{trackStep("left-track", "track/left", 1, map[string]any{"side": "left"})},
				{trackStep("right-track", "track/right", 2, map[string]any{"side": "right"})},
			},
		}},
	}
}

func messageStep(
	name string,
	logicalID string,
	ordinal int,
	author string,
	role model.Role,
	content string,
	filterKey string,
) Step {
	step := responseEvent(logicalID, ordinal, author, model.Response{
		ID:        "response-" + logicalID,
		Object:    model.ObjectTypeChatCompletion,
		Created:   caseEpoch.Add(time.Duration(ordinal) * time.Second).Unix(),
		Model:     "replay-model",
		Timestamp: caseEpoch.Add(time.Duration(ordinal) * time.Second),
		Done:      true,
		Choices: []model.Choice{{
			Index:   0,
			Message: model.Message{Role: role, Content: content},
		}},
	})
	event.WithBranch(filterKey)(step.Event.Event)
	step.Event.Event.FilterKey = filterKey
	step.Name = name
	return step
}

func responseEvent(logicalID string, ordinal int, author string, response model.Response) Step {
	evt := event.NewResponseEvent("invocation-"+logicalID, author, &response)
	evt.Timestamp = caseEpoch.Add(time.Duration(ordinal) * time.Second)
	return Step{
		Name: logicalID,
		Kind: StepAppendEvent,
		Event: &EventInput{
			LogicalID: logicalID,
			Event:     evt,
			Offset:    time.Duration(ordinal) * time.Second,
		},
	}
}

func stateStep(name string, scope StateScope, values session.StateMap, deletes []string) Step {
	return Step{
		Name: name,
		Kind: StepUpdateState,
		State: &StateInput{
			Scope:      scope,
			Values:     values,
			DeleteKeys: deletes,
		},
	}
}

func trackStep(name, track string, ordinal int, payload map[string]any) Step {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return Step{
		Name: name,
		Kind: StepAppendTrack,
		Track: &TrackInput{
			Event: &session.TrackEvent{
				Track:     session.Track(track),
				Payload:   raw,
				Timestamp: caseEpoch.Add(time.Duration(ordinal) * time.Second),
			},
			Offset: time.Duration(ordinal) * time.Second,
		},
	}
}
