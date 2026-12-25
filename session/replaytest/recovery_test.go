//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package replaytest

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestRecoveryVerifiesCommittedWrites(t *testing.T) {
	tests := []struct {
		name   string
		build  func() Case
		setup  func(*committedErrorSessionService)
		assert func(*testing.T, Snapshot)
	}{
		{
			name: "event",
			build: func() Case {
				step := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
				step.Recovery = RecoveryVerify
				return Case{Name: "recover-event", Requires: []Capability{CapabilitySession}, Steps: []Step{step}}
			},
			setup: func(service *committedErrorSessionService) { service.failAfterAppendEvent = true },
			assert: func(t *testing.T, snapshot Snapshot) {
				if len(snapshot.Events) != 1 {
					t.Fatalf("events = %d, want 1", len(snapshot.Events))
				}
			},
		},
		{
			name: "state",
			build: func() Case {
				step := stateStep("state", StateScopeSession, session.StateMap{"key": []byte("value")}, nil)
				step.Recovery = RecoveryVerify
				return Case{
					Name:     "recover-state",
					Requires: []Capability{CapabilitySession, CapabilitySessionState},
					Steps:    []Step{step},
				}
			},
			setup: func(service *committedErrorSessionService) { service.failAfterUpdateSessionState = true },
			assert: func(t *testing.T, snapshot Snapshot) {
				if _, ok := snapshot.State["session"]["key"]; !ok {
					t.Fatalf("state key missing: %#v", snapshot.State["session"])
				}
			},
		},
		{
			name: "track",
			build: func() Case {
				step := trackStep("track", "tools", 1, map[string]any{"status": "ok"})
				step.Recovery = RecoveryVerify
				return Case{
					Name:     "recover-track",
					Requires: []Capability{CapabilitySession, CapabilityTrack},
					Steps:    []Step{step},
				}
			},
			setup: func(service *committedErrorSessionService) { service.failAfterAppendTrack = true },
			assert: func(t *testing.T, snapshot Snapshot) {
				if len(snapshot.Tracks["tools"]) != 1 {
					t.Fatalf("track events = %#v, want one", snapshot.Tracks["tools"])
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			backend := committedErrorBackend(test.setup, nil)
			snapshot, err := Replay(context.Background(), test.build(), backend)
			if err != nil {
				t.Fatalf("Replay() error = %v", err)
			}
			test.assert(t, snapshot)
		})
	}
}

func TestSummaryRecoveryRequiresANewMatchingPersistedBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, text, anchor        string
		repeat, before, uncertain bool
	}{
		{"committed", "summary[user:user:hello]", "user", false, false, false},
		{"wrong content", "other", "user", false, false, true},
		{"wrong cutoff", "summary[user:user:hello]", "other", false, false, true},
		{"already present", "summary[user:user:hello]", "user", true, false, true},
		{"before commit", "summary[user:user:hello]", "user", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := Step{Name: "summary", Kind: StepCreateSummary, Recovery: RecoveryVerify, FailBeforeWrite: tc.before, Summary: &SummaryInput{Force: true, Expected: &SummaryExpectation{Text: tc.text, LastLogicalEventID: tc.anchor}}}
			steps := []Step{messageStep("user", "user", 1, "user", model.RoleUser, "hello", "")}
			if tc.repeat {
				steps = append(steps, Step{Name: "seed", Kind: StepCreateSummary, Recovery: RecoveryVerify, Summary: step.Summary})
			}
			steps = append(steps, step)
			service := committedErrorBackend(func(s *committedErrorSessionService) { s.failAfterCreateSummary = true; s.ackFirstSummary = tc.repeat }, nil)
			_, err := Replay(context.Background(), Case{Name: "summary-witness", Requires: []Capability{CapabilitySession, CapabilitySummary}, Steps: steps}, service)
			if tc.uncertain {
				if !errors.Is(err, ErrUncertainCommit) {
					t.Fatalf("want uncertain commit, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecoveryRejectsUnverifiableSummary(t *testing.T) {
	step := Step{
		Name:     "summary",
		Kind:     StepCreateSummary,
		Recovery: RecoveryVerify,
		Summary:  &SummaryInput{Force: true},
	}
	_, err := Replay(context.Background(), Case{
		Name:     "unverifiable-summary",
		Requires: []Capability{CapabilitySession, CapabilitySummary},
		Steps: []Step{
			messageStep("user", "user", 1, "user", model.RoleUser, "hello", ""),
			step,
		},
	}, InMemoryBackend())
	if err == nil || !strings.Contains(err.Error(), "cannot verify summary recovery") {
		t.Fatalf("Replay() error = %v, want unverifiable summary recovery rejection", err)
	}
}

func TestInMemoryBackendDoesNotInterpretCaseNames(t *testing.T) {
	for _, name := range []string{"custom-memory-case", "memory_retry_recovery"} {
		t.Run(name, func(t *testing.T) {
			snapshot, err := Replay(context.Background(), Case{
				Name: name, Requires: []Capability{CapabilitySession, CapabilityMemory},
				Steps: []Step{{Name: "write", Kind: StepAddMemory, Memory: &MemoryInput{Memory: "remember once"}}},
			}, InMemoryBackend())
			if err != nil {
				t.Fatalf("Replay() error = %v", err)
			}
			if len(snapshot.Memories) != 1 {
				t.Fatalf("memories = %d, want 1", len(snapshot.Memories))
			}
		})
	}
}

func TestPreCommitFailureInjection(t *testing.T) {
	for _, mode := range []RecoveryMode{RecoveryVerify, RecoveryRetryIdempotent} {
		t.Run(string(mode), func(t *testing.T) {
			var service *committedErrorMemoryService
			backend := committedErrorBackend(nil, func(s *committedErrorMemoryService) { service = s })
			snapshot, err := Replay(context.Background(), Case{
				Name: "explicit-failure", Requires: []Capability{CapabilitySession, CapabilityMemory},
				Steps: []Step{{
					Name: "write", Kind: StepAddMemory, Recovery: mode, FailBeforeWrite: true,
					Memory: &MemoryInput{Memory: "remember once"},
				}},
			}, backend)
			wantCalls := 0
			if mode == RecoveryVerify {
				if !errors.Is(err, ErrUncertainCommit) {
					t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
				}
			} else {
				wantCalls = 1
				if err != nil || len(snapshot.Memories) != 1 {
					t.Fatalf("Replay() memories = %d, error = %v, want one memory", len(snapshot.Memories), err)
				}
			}
			if service == nil || service.addMemoryCalls != wantCalls {
				t.Fatalf("memory service = %#v, want %d writes", service, wantCalls)
			}
		})
	}
}

func TestPreCommitFailureInjectionIsBranchLocal(t *testing.T) {
	var service *countingMemoryReadService
	backend := InMemoryBackend()
	open := backend.Open
	backend.Open = func(ctx context.Context, name string) (*Services, error) {
		services, err := open(ctx, name)
		if err == nil {
			service = &countingMemoryReadService{Service: services.Memory}
			services.Memory = service
		}
		return services, err
	}
	step := func(name string) Step {
		return Step{
			Name: name, Kind: StepAddMemory, Recovery: RecoveryRetryIdempotent, FailBeforeWrite: true,
			Memory: &MemoryInput{Memory: name},
		}
	}
	snapshot, err := Replay(context.Background(), Case{
		Name: "memory_retry_recovery",
		Requires: []Capability{
			CapabilitySession, CapabilityMemory, CapabilityConcurrent, CapabilityConcurrentMemory,
		},
		Steps: []Step{{Name: "concurrent", Kind: StepConcurrent, Concurrent: [][]Step{{step("first")}, {step("second")}}}},
	}, backend)
	if err != nil || len(snapshot.Memories) != 2 {
		t.Fatalf("Replay() memories = %d, error = %v, want two memories", len(snapshot.Memories), err)
	}
	// Each branch verifies its failed write before retrying; the final snapshot
	// performs the third read. Skipping injection in either branch loses a read.
	if service.reads.Load() != 3 {
		t.Fatalf("memory reads = %d, want both recovery reads and the final snapshot", service.reads.Load())
	}
}

type countingMemoryReadService struct {
	memory.Service
	reads atomic.Int64
}

func (s *countingMemoryReadService) ReadMemories(ctx context.Context, key memory.UserKey, limit int) ([]*memory.Entry, error) {
	s.reads.Add(1)
	return s.Service.ReadMemories(ctx, key, limit)
}

func TestRecoveryRetriesIdempotentMemoryWrite(t *testing.T) {
	backend := committedErrorBackend(nil, func(service *committedErrorMemoryService) {
		service.failBeforeAddMemory = true
	})
	replayCase := Case{
		Name:     "retry-memory",
		Requires: []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{{
			Name:     "memory",
			Kind:     StepAddMemory,
			Recovery: RecoveryRetryIdempotent,
			Memory:   &MemoryInput{Memory: "remember me", Topics: []string{"recovery"}},
		}},
	}
	snapshot, err := Replay(context.Background(), replayCase, backend)
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	if len(snapshot.Memories) != 1 {
		t.Fatalf("memories = %d, want 1", len(snapshot.Memories))
	}
}

func TestRecoveryVerifiesCommittedMemoryMetadata(t *testing.T) {
	eventTime := time.Date(2026, time.August, 2, 9, 30, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	backend := committedErrorBackend(nil, func(service *committedErrorMemoryService) {
		service.failAfterAddMemory = true
	})
	snapshot, err := Replay(context.Background(), Case{
		Name:     "verify-memory-metadata",
		Requires: []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{{
			Name:     "memory",
			Kind:     StepAddMemory,
			Recovery: RecoveryVerify,
			Memory: &MemoryInput{
				Memory: "remember the review",
				Topics: []string{"recovery", "review"},
				Metadata: &memory.Metadata{
					Kind:         memory.KindEpisode,
					EventTime:    &eventTime,
					Participants: []string{" Reviewer ", "user", "reviewer", ""},
					Location:     " remote ",
				},
			},
		}},
	}, backend)
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	if len(snapshot.Memories) != 1 {
		t.Fatalf("memories = %d, want 1", len(snapshot.Memories))
	}
}

func TestRecoveryRetriesIdempotentStateWrite(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.failBeforeUpdateSessionState = true
	}, nil)
	step := stateStep("state", StateScopeSession, session.StateMap{"key": []byte("value")}, nil)
	step.Recovery = RecoveryRetryIdempotent
	snapshot, err := Replay(context.Background(), Case{
		Name:     "retry-state",
		Requires: []Capability{CapabilitySession, CapabilitySessionState},
		Steps:    []Step{step},
	}, backend)
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	if _, ok := snapshot.State["session"]["key"]; !ok {
		t.Fatalf("state key missing after retry: %#v", snapshot.State["session"])
	}
}

func TestRecoveryDoesNotRetryObservedMemoryCommit(t *testing.T) {
	var memoryService *committedErrorMemoryService
	backend := committedErrorBackend(nil, func(service *committedErrorMemoryService) {
		memoryService = service
		service.failAfterAddMemory = true
	})
	snapshot, err := Replay(context.Background(), Case{
		Name:     "verify-memory",
		Requires: []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{{
			Name:     "memory",
			Kind:     StepAddMemory,
			Recovery: RecoveryRetryIdempotent,
			Memory:   &MemoryInput{Memory: "remember once"},
		}},
	}, backend)
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	if memoryService == nil {
		t.Fatal("memory service was not opened")
	}
	if memoryService.addMemoryCalls != 1 {
		t.Fatalf("AddMemory calls = %d, want 1", memoryService.addMemoryCalls)
	}
	if len(snapshot.Memories) != 1 {
		t.Fatalf("memories = %d, want 1", len(snapshot.Memories))
	}
}

func TestRecoveryVerifiesCommitAfterRetryError(t *testing.T) {
	var memoryService *committedErrorMemoryService
	backend := committedErrorBackend(nil, func(service *committedErrorMemoryService) {
		memoryService = service
		service.failBeforeAddMemory = true
		service.failAfterAddMemory = true
	})
	snapshot, err := Replay(context.Background(), Case{
		Name:     "verify-retry-memory",
		Requires: []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{{
			Name:     "memory",
			Kind:     StepAddMemory,
			Recovery: RecoveryRetryIdempotent,
			Memory:   &MemoryInput{Memory: "remember after retry"},
		}},
	}, backend)
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	if memoryService == nil {
		t.Fatal("memory service was not opened")
	}
	if memoryService.addMemoryCalls != 2 {
		t.Fatalf("AddMemory calls = %d, want 2", memoryService.addMemoryCalls)
	}
	if len(snapshot.Memories) != 1 {
		t.Fatalf("memories = %d, want 1", len(snapshot.Memories))
	}
}

func TestRecoveryVerifiesCommittedNilTrackPayload(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.failAfterAppendTrack = true
	}, nil)
	snapshot, err := Replay(context.Background(), Case{
		Name:     "verify-nil-track-payload",
		Requires: []Capability{CapabilitySession, CapabilityTrack},
		Steps: []Step{{
			Name:     "track",
			Kind:     StepAppendTrack,
			Recovery: RecoveryVerify,
			Track: &TrackInput{Event: &session.TrackEvent{
				Track: session.Track("tools"),
			}},
		}},
	}, backend)
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	events := snapshot.Tracks["tools"]
	if len(events) != 1 || events[0]["track"] != "tools" || events[0]["payload"] != nil {
		t.Fatalf("track events = %#v, want one tools event with nil payload", events)
	}
}

func TestRecoveryRejectsNilCommittedSummary(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.failAfterCreateSummary = true
		service.returnNilSummary = true
	}, nil)
	_, err := Replay(context.Background(), Case{
		Name:     "nil-committed-summary",
		Requires: []Capability{CapabilitySession, CapabilitySummary},
		Steps: []Step{
			messageStep("user", "user", 1, "user", model.RoleUser, "hello", ""),
			{
				Name:     "summary",
				Kind:     StepCreateSummary,
				Recovery: RecoveryVerify,
				Summary:  &SummaryInput{Force: true},
			},
		},
	}, backend)
	if err == nil || !strings.Contains(err.Error(), "cannot verify summary recovery") {
		t.Fatalf("Replay() error = %v, want unverifiable summary recovery rejection", err)
	}
}

func TestRecoveryReportsUnobservedNonIdempotentWrite(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.failBeforeAppendEvent = true
	}, nil)
	step := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
	step.Recovery = RecoveryVerify
	_, err := Replay(context.Background(), Case{
		Name:     "uncertain-event",
		Requires: []Capability{CapabilitySession},
		Steps:    []Step{step},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
}

func TestRecoveryRejectsCorruptedCommittedEvent(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.corruptAppendEvent = true
		service.failAfterAppendEvent = true
	}, nil)
	step := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
	step.Recovery = RecoveryVerify
	_, err := Replay(context.Background(), Case{
		Name:     "corrupt-committed-event",
		Requires: []Capability{CapabilitySession},
		Steps:    []Step{step},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
}

func TestRecoveryRejectsCommittedEventWithoutPhysicalID(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.clearAppendEventID = true
		service.failAfterAppendEvent = true
	}, nil)
	step := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
	step.Recovery = RecoveryVerify
	_, err := Replay(context.Background(), Case{
		Name:     "committed-event-without-physical-id",
		Requires: []Capability{CapabilitySession},
		Steps:    []Step{step},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
	if !strings.Contains(err.Error(), "has no physical id") {
		t.Fatalf("Replay() error = %v, want invalid event identity", err)
	}
}

func TestRecoveryRejectsWrongMemoryOwnership(t *testing.T) {
	backend := committedErrorBackend(nil, func(service *committedErrorMemoryService) {
		service.failAfterAddMemory = true
		service.returnWrongOwnership = true
	})
	_, err := Replay(context.Background(), Case{
		Name:     "wrong-memory-ownership",
		Requires: []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{{
			Name:     "memory",
			Kind:     StepAddMemory,
			Recovery: RecoveryVerify,
			Memory:   &MemoryInput{Memory: "remember ownership"},
		}},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
}

func TestRecoveryRejectsTransientMixedOwnerCatalog(t *testing.T) {
	var service *committedErrorMemoryService
	backend := committedErrorBackend(nil, func(s *committedErrorMemoryService) {
		service = s
		s.failAfterAddMemory = true
		s.mixOwnerOnce = true
	})
	_, err := Replay(context.Background(), Case{
		Name:     "mixed-recovery-catalog",
		Requires: []Capability{CapabilitySession, CapabilityMemory},
		Steps:    []Step{{Name: "remember", Kind: StepAddMemory, Recovery: RecoveryRetryIdempotent, Memory: &MemoryInput{Memory: "own entry"}}},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) || !strings.Contains(err.Error(), "belongs to") || service.addMemoryCalls != 1 {
		t.Fatalf("writes=%d, error=%v", service.addMemoryCalls, err)
	}
}

func TestRecoveryRejectsAmbiguousMemoryEvidence(t *testing.T) {
	backend := committedErrorBackend(nil, func(service *committedErrorMemoryService) {
		service.failAfterAddMemory = true
		service.returnDuplicateEntries = true
	})
	_, err := Replay(context.Background(), Case{
		Name:     "ambiguous-memory-evidence",
		Requires: []Capability{CapabilitySession, CapabilityMemory},
		Steps: []Step{{
			Name:     "memory",
			Kind:     StepAddMemory,
			Recovery: RecoveryVerify,
			Memory:   &MemoryInput{Memory: "remember once"},
		}},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
	if !strings.Contains(err.Error(), "duplicate normalized memory entry") {
		t.Fatalf("Replay() error = %v, want ambiguous memory evidence", err)
	}
}

func TestRecoveryRejectsWrongSessionIdentity(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.failAfterUpdateSessionState = true
		service.returnWrongSessionIdentity = true
	}, nil)
	step := stateStep("state", StateScopeSession, session.StateMap{"phase": []byte(`1`)}, nil)
	step.Recovery = RecoveryVerify
	_, err := Replay(context.Background(), Case{
		Name:     "wrong-session-identity",
		Requires: []Capability{CapabilitySession, CapabilitySessionState},
		Steps:    []Step{step},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
	if !strings.Contains(err.Error(), "backend returned session") {
		t.Fatalf("Replay() error = %v, want session identity rejection", err)
	}
}

func TestRecoveryReportsVerificationFailureAsUncertain(t *testing.T) {
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.failBeforeAppendEvent = true
		service.failGetSessionCall = 2
	}, nil)
	step := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
	step.Recovery = RecoveryVerify
	_, err := Replay(context.Background(), Case{
		Name:     "failed-recovery-read",
		Requires: []Capability{CapabilitySession},
		Steps:    []Step{step},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
	if !strings.Contains(err.Error(), "injected recovery read failure") {
		t.Fatalf("Replay() error = %v, want recovery read failure", err)
	}
}

func TestRecoveryPreservesCancellationAsUncertain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	backend := committedErrorBackend(func(service *committedErrorSessionService) {
		service.cancelOnAppendEvent = cancel
	}, nil)
	step := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
	step.Recovery = RecoveryVerify
	_, err := Replay(ctx, Case{
		Name:     "canceled-recovery",
		Requires: []Capability{CapabilitySession},
		Steps:    []Step{step},
	}, backend)
	if !errors.Is(err, ErrUncertainCommit) {
		t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Replay() error = %v, want context.Canceled", err)
	}
}

func TestStateRecoveryDoesNotRetryAfterCanceledRead(t *testing.T) {
	tests := []struct {
		name       string
		scope      StateScope
		capability Capability
	}{
		{
			name:       "app",
			scope:      StateScopeApp,
			capability: CapabilityAppState,
		},
		{
			name:       "user",
			scope:      StateScopeUser,
			capability: CapabilityUserState,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			var service *committedErrorSessionService
			backend := committedErrorBackend(func(candidate *committedErrorSessionService) {
				service = candidate
				candidate.failBeforeStateUpdate = true
				candidate.cancelOnListState = cancel
			}, nil)
			step := stateStep("state", test.scope, session.StateMap{"phase": []byte(`1`)}, nil)
			step.Recovery = RecoveryRetryIdempotent
			_, err := Replay(ctx, Case{
				Name:     "canceled-" + test.name + "-state-recovery",
				Requires: []Capability{CapabilitySession, test.capability},
				Steps:    []Step{step},
			}, backend)
			if !errors.Is(err, ErrUncertainCommit) {
				t.Fatalf("Replay() error = %v, want ErrUncertainCommit", err)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Replay() error = %v, want context.Canceled", err)
			}
			if service.stateUpdateCalls != 1 {
				t.Fatalf("state update calls = %d, want 1", service.stateUpdateCalls)
			}
		})
	}
}

func TestStateRecoveryPostconditions(t *testing.T) {
	ctx := context.Background()
	services, err := InMemoryBackend().Open(ctx, "state-recovery-postconditions")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := services.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	key := session.Key{AppName: "replaytest", UserID: "user-1", SessionID: "state-recovery-postconditions"}
	sess, err := services.Session.CreateSession(ctx, key, session.StateMap{
		"json-null": []byte("null"),
	})
	if err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}
	if err := services.Session.UpdateAppState(ctx, key.AppName, session.StateMap{"empty": {}, "present": []byte("1")}); err != nil {
		t.Fatalf("UpdateAppState() error = %v", err)
	}
	userKey := session.UserKey{AppName: key.AppName, UserID: key.UserID}
	if err := services.Session.UpdateUserState(ctx, userKey, session.StateMap{"locale": []byte(`"en-US"`)}); err != nil {
		t.Fatalf("UpdateUserState() error = %v", err)
	}
	exec := execution{services: services, key: key, session: sess}
	tests := []struct {
		name    string
		input   *StateInput
		matches bool
		wantErr bool
	}{
		{
			name:    "app empty",
			input:   &StateInput{Scope: StateScopeApp, Values: session.StateMap{"empty": {}}},
			matches: true,
		},
		{
			name:  "app nil differs from empty",
			input: &StateInput{Scope: StateScopeApp, Values: session.StateMap{"empty": nil}},
		},
		{
			name:    "app absent delete",
			input:   &StateInput{Scope: StateScopeApp, DeleteKeys: []string{"missing"}},
			matches: true,
		},
		{
			name: "app delete wins over update",
			input: &StateInput{
				Scope:      StateScopeApp,
				Values:     session.StateMap{"missing": []byte("value")},
				DeleteKeys: []string{"missing", "missing"},
			},
			matches: true,
		},
		{
			name:  "app present delete",
			input: &StateInput{Scope: StateScopeApp, DeleteKeys: []string{"present"}},
		},
		{
			name:    "user value",
			input:   &StateInput{Scope: StateScopeUser, Values: session.StateMap{"locale": []byte(`"en-US"`)}},
			matches: true,
		},
		{
			name:  "session nil differs from json null",
			input: &StateInput{Scope: StateScopeSession, Values: session.StateMap{"json-null": nil}},
		},
		{
			name:    "unknown scope",
			input:   &StateInput{Scope: StateScope("unknown")},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			matches, err := exec.stateWriteMatches(ctx, test.input)
			if (err != nil) != test.wantErr {
				t.Fatalf("stateWriteMatches() error = %v, wantErr %v", err, test.wantErr)
			}
			if matches != test.matches {
				t.Fatalf("stateWriteMatches() = %v, want %v", matches, test.matches)
			}
		})
	}
}

func TestRecoveryValidationRejectsInvalidModes(t *testing.T) {
	unknown := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
	unknown.Recovery = RecoveryMode("future")
	retryEvent := messageStep("event", "event", 1, "user", model.RoleUser, "hello", "")
	retryEvent.Recovery = RecoveryRetryIdempotent
	nonPersistedEvent := messageStep("non-persisted", "non-persisted", 1, "user", model.RoleUser, "hello", "")
	nonPersistedEvent.Event.Event.Response = nil
	nonPersistedEvent.Recovery = RecoveryVerify
	statefulEvent := messageStep("stateful", "stateful", 1, "user", model.RoleUser, "hello", "")
	statefulEvent.Event.Event.StateDelta = session.StateMap{"key": []byte("value")}
	statefulEvent.Recovery = RecoveryVerify
	tests := []struct {
		name string
		step Step
		want string
	}{
		{
			name: "injection without recovery",
			step: Step{
				Name: "write", Kind: StepAddMemory, FailBeforeWrite: true,
				Memory: &MemoryInput{Memory: "value"},
			},
			want: "pre-commit failure requires recovery",
		},
		{name: "unknown", step: unknown, want: "unknown recovery mode"},
		{
			name: "verify read",
			step: Step{
				Name:         "search",
				Kind:         StepSearchMemory,
				Recovery:     RecoveryVerify,
				MemorySearch: &MemorySearchInput{Query: "query"},
			},
			want: "cannot verify recovery",
		},
		{
			name: "verify summary",
			step: Step{
				Name: "summary", Kind: StepCreateSummary, Recovery: RecoveryVerify,
				Summary: &SummaryInput{Force: true},
			},
			want: "cannot verify summary recovery",
		},
		{name: "retry append", step: retryEvent, want: "cannot idempotently retry"},
		{name: "non-persisted event", step: nonPersistedEvent, want: "persisted events without state delta"},
		{name: "stateful event", step: statefulEvent, want: "persisted events without state delta"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateCase(Case{
				Name:     "invalid-recovery",
				Requires: []Capability{CapabilitySession, CapabilityMemory, CapabilityMemorySearch},
				Steps:    []Step{test.step},
			})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateCase() error = %v, want %q", err, test.want)
			}
		})
	}
}

type committedErrorSessionService struct {
	session.Service
	cancelOnAppendEvent          context.CancelFunc
	cancelOnListState            context.CancelFunc
	failBeforeAppendEvent        bool
	failAfterAppendEvent         bool
	corruptAppendEvent           bool
	clearAppendEventID           bool
	failBeforeStateUpdate        bool
	failBeforeUpdateSessionState bool
	failAfterUpdateSessionState  bool
	failAfterCreateSummary       bool
	ackFirstSummary              bool
	failAfterAppendTrack         bool
	failGetSessionCall           int
	getSessionCalls              int
	stateUpdateCalls             int
	returnNilSummary             bool
	returnWrongSessionIdentity   bool
}

func (s *committedErrorSessionService) GetSession(
	ctx context.Context,
	key session.Key,
	options ...session.Option,
) (*session.Session, error) {
	s.getSessionCalls++
	if s.getSessionCalls == s.failGetSessionCall {
		return nil, errors.New("injected recovery read failure")
	}
	sess, err := s.Service.GetSession(ctx, key, options...)
	if err != nil || sess == nil {
		return sess, err
	}
	if s.returnNilSummary {
		sess.SummariesMu.Lock()
		if _, ok := sess.Summaries[""]; ok {
			sess.Summaries[""] = nil
		}
		sess.SummariesMu.Unlock()
	}
	if s.returnWrongSessionIdentity {
		sess = wrongSessionIdentity(sess)
	}
	return sess, nil
}

func (s *committedErrorSessionService) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	evt *event.Event,
	options ...session.Option,
) error {
	if s.cancelOnAppendEvent != nil {
		s.cancelOnAppendEvent()
		s.cancelOnAppendEvent = nil
		return errors.New("injected canceled event failure")
	}
	if s.failBeforeAppendEvent {
		s.failBeforeAppendEvent = false
		return errors.New("injected pre-commit event failure")
	}
	if s.corruptAppendEvent {
		s.corruptAppendEvent = false
		evt = evt.Clone()
		evt.Author += "-corrupted"
	}
	if s.clearAppendEventID {
		s.clearAppendEventID = false
		evt = evt.Clone()
		evt.ID = ""
	}
	if err := s.Service.AppendEvent(ctx, sess, evt, options...); err != nil {
		return err
	}
	if s.failAfterAppendEvent {
		s.failAfterAppendEvent = false
		return errors.New("injected committed event failure")
	}
	return nil
}

func (s *committedErrorSessionService) UpdateAppState(
	ctx context.Context,
	appName string,
	state session.StateMap,
) error {
	s.stateUpdateCalls++
	if s.failBeforeStateUpdate {
		s.failBeforeStateUpdate = false
		return errors.New("injected pre-commit app state failure")
	}
	return s.Service.UpdateAppState(ctx, appName, state)
}

func (s *committedErrorSessionService) ListAppStates(
	ctx context.Context,
	appName string,
) (session.StateMap, error) {
	state, err := s.Service.ListAppStates(ctx, appName)
	s.cancelStateRead(err)
	return state, err
}

func (s *committedErrorSessionService) UpdateUserState(
	ctx context.Context,
	key session.UserKey,
	state session.StateMap,
) error {
	s.stateUpdateCalls++
	if s.failBeforeStateUpdate {
		s.failBeforeStateUpdate = false
		return errors.New("injected pre-commit user state failure")
	}
	return s.Service.UpdateUserState(ctx, key, state)
}

func (s *committedErrorSessionService) ListUserStates(
	ctx context.Context,
	key session.UserKey,
) (session.StateMap, error) {
	state, err := s.Service.ListUserStates(ctx, key)
	s.cancelStateRead(err)
	return state, err
}

func (s *committedErrorSessionService) cancelStateRead(err error) {
	if err == nil && s.cancelOnListState != nil {
		s.cancelOnListState()
		s.cancelOnListState = nil
	}
}

func (s *committedErrorSessionService) UpdateSessionState(
	ctx context.Context,
	key session.Key,
	state session.StateMap,
) error {
	if s.failBeforeUpdateSessionState {
		s.failBeforeUpdateSessionState = false
		return errors.New("injected pre-commit state failure")
	}
	if err := s.Service.UpdateSessionState(ctx, key, state); err != nil {
		return err
	}
	if s.failAfterUpdateSessionState {
		s.failAfterUpdateSessionState = false
		return errors.New("injected committed state failure")
	}
	return nil
}

func (s *committedErrorSessionService) CreateSessionSummary(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
) error {
	if err := s.Service.CreateSessionSummary(ctx, sess, filterKey, force); err != nil {
		return err
	}
	if s.ackFirstSummary {
		s.ackFirstSummary = false
		return nil
	}
	if s.failAfterCreateSummary {
		s.failAfterCreateSummary = false
		return errors.New("injected committed summary failure")
	}
	return nil
}

func (s *committedErrorSessionService) AppendTrackEvent(
	ctx context.Context,
	sess *session.Session,
	evt *session.TrackEvent,
	options ...session.Option,
) error {
	trackService, ok := s.Service.(session.TrackService)
	if !ok {
		return errors.New("wrapped service does not implement session.TrackService")
	}
	if err := trackService.AppendTrackEvent(ctx, sess, evt, options...); err != nil {
		return err
	}
	if s.failAfterAppendTrack {
		s.failAfterAppendTrack = false
		return errors.New("injected committed track failure")
	}
	return nil
}

type committedErrorMemoryService struct {
	memory.Service
	failBeforeAddMemory    bool
	failAfterAddMemory     bool
	returnDuplicateEntries bool
	mixOwnerOnce           bool
	returnWrongOwnership   bool
	addMemoryCalls         int
}

func (s *committedErrorMemoryService) ReadMemories(
	ctx context.Context,
	userKey memory.UserKey,
	limit int,
) ([]*memory.Entry, error) {
	entries, err := s.Service.ReadMemories(ctx, userKey, limit)
	if err == nil && s.mixOwnerOnce && len(entries) > 0 {
		s.mixOwnerOnce = false
		foreign := cloneMemoryEntries(entries[:1])[0]
		foreign.ID += "-foreign"
		foreign.UserID += "-foreign"
		return append(entries, foreign), nil
	}
	if err != nil || (!s.returnWrongOwnership && !s.returnDuplicateEntries) {
		return entries, err
	}
	entries = cloneMemoryEntries(entries)
	if s.returnWrongOwnership {
		for _, entry := range entries {
			if entry != nil {
				entry.UserID += "-wrong"
			}
		}
	}
	if s.returnDuplicateEntries && len(entries) > 0 && entries[0] != nil {
		duplicate := cloneMemoryEntries(entries[:1])[0]
		duplicate.ID += "-duplicate"
		entries = append(entries, duplicate)
	}
	return entries, nil
}

func (s *committedErrorMemoryService) AddMemory(
	ctx context.Context,
	key memory.UserKey,
	value string,
	topics []string,
	options ...memory.AddOption,
) error {
	s.addMemoryCalls++
	if s.failBeforeAddMemory {
		s.failBeforeAddMemory = false
		return errors.New("injected pre-commit memory failure")
	}
	if err := s.Service.AddMemory(ctx, key, value, topics, options...); err != nil {
		return err
	}
	if s.failAfterAddMemory {
		s.failAfterAddMemory = false
		return errors.New("injected committed memory failure")
	}
	return nil
}

func committedErrorBackend(
	setupSession func(*committedErrorSessionService),
	setupMemory func(*committedErrorMemoryService),
) Backend {
	backend := InMemoryBackend()
	backend.Name = "recovery"
	open := backend.Open
	backend.Open = func(ctx context.Context, caseName string) (*Services, error) {
		services, err := open(ctx, caseName)
		if err != nil {
			return nil, err
		}
		sessionService := &committedErrorSessionService{Service: services.Session}
		memoryService := &committedErrorMemoryService{Service: services.Memory}
		if setupSession != nil {
			setupSession(sessionService)
		}
		if setupMemory != nil {
			setupMemory(memoryService)
		}
		services.Session = sessionService
		services.Memory = memoryService
		return services, nil
	}
	return backend
}

func TestInjectedFailureWithExistingMemory(t *testing.T) {
	for _, mode := range []RecoveryMode{RecoveryVerify, RecoveryRetryIdempotent} {
		t.Run(string(mode), func(t *testing.T) {
			var svc *committedErrorMemoryService
			b := committedErrorBackend(nil, func(s *committedErrorMemoryService) { svc = s })
			input := &MemoryInput{Memory: "existing value"}
			_, err := Replay(context.Background(), Case{Name: "preexisting", Requires: []Capability{CapabilitySession, CapabilityMemory}, Steps: []Step{
				{Name: "seed", Kind: StepAddMemory, Memory: input},
				{Name: "repeat", Kind: StepAddMemory, Memory: input, Recovery: mode, FailBeforeWrite: true},
			}}, b)
			if mode == RecoveryVerify {
				if !errors.Is(err, ErrUncertainCommit) || svc.addMemoryCalls != 1 {
					t.Fatalf("calls=%d err=%v", svc.addMemoryCalls, err)
				}
				return
			}
			if err != nil || svc.addMemoryCalls != 2 {
				t.Fatalf("calls=%d err=%v", svc.addMemoryCalls, err)
			}
		})
	}
}

type discardMemoryWrite struct{ memory.Service }

func (discardMemoryWrite) AddMemory(context.Context, memory.UserKey, string, []string, ...memory.AddOption) error {
	return nil
}
func TestMemoryRecoveryCaseDetectsAcknowledgedDataLoss(t *testing.T) {
	for _, mode := range []ComparisonMode{ComparisonReference, ComparisonConsensus} {
		a, b := InMemoryBackend(), InMemoryBackend()
		b.Name = "shadow"
		backends := []Backend{a, b}
		for i := range backends {
			open := backends[i].Open
			backends[i].Open = func(ctx context.Context, name string) (*Services, error) {
				s, err := open(ctx, name)
				if err == nil {
					s.Memory = discardMemoryWrite{s.Memory}
				}
				return s, err
			}
		}
		report, err := (Runner{Mode: mode}).Run(context.Background(), []Case{memoryRetryRecoveryCase()}, backends)
		if err != nil || report.FailedCases != 1 || report.BlockingDiffs != 2 {
			t.Fatalf("mode=%s failed=%d blocking=%d err=%v", mode, report.FailedCases, report.BlockingDiffs, err)
		}
	}
}

func TestFinalMemoryTextContract(t *testing.T) {
	base := Case{Name: "memory-text-contract", Requires: []Capability{CapabilitySession, CapabilityMemory}, Steps: []Step{
		{Name: "a", Kind: StepAddMemory, Memory: &MemoryInput{Memory: "alpha"}},
		{Name: "b", Kind: StepAddMemory, Memory: &MemoryInput{Memory: "beta"}},
	}}
	for _, tc := range []struct {
		name     string
		expected []string
		valid    bool
	}{
		{"undeclared", nil, true}, {"unordered", []string{"beta", "alpha"}, true}, {"empty", []string{}, false}, {"same count wrong multiplicity", []string{"alpha", "alpha"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.ExpectedMemoryTexts = tc.expected
			_, err := Replay(context.Background(), c, InMemoryBackend())
			if (err == nil) != tc.valid {
				t.Fatalf("expected valid=%t, err=%v", tc.valid, err)
			}
		})
	}
	c := singleTurnCase()
	c.ExpectedMemoryTexts = []string{}
	if err := validateCase(c); err == nil {
		t.Error("accepted memory expectation without memory capability")
	}
}
