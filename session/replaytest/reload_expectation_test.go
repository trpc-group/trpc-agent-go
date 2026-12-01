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
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

type reloadDrift struct {
	session.Service
	reads  int
	mutate func(*session.Session)
}

func (s *reloadDrift) GetSession(ctx context.Context, key session.Key, opts ...session.Option) (*session.Session, error) {
	sess, err := s.Service.GetSession(ctx, key, opts...)
	s.reads++
	if err == nil && sess != nil && s.reads == 1 {
		sess = sess.Clone()
		s.mutate(sess)
	}
	return sess, err
}
func TestExplicitReloadChecksActualRead(t *testing.T) {
	tests := []struct {
		name      string
		replay    Case
		mutate    func(*session.Session)
		wantError string
	}{
		{"missing history", sessionReloadCase(), func(s *session.Session) { s.Events = nil }, "reload-after-first-turn"},
		{"missing state", sessionReloadCase(), func(s *session.Session) { s.State = nil }, "missing state key"},
		{"same text with wrong speaker", singleTurnCase(), func(s *session.Session) { s.Events[1].Response.Choices[0].Message.Role = "user" }, "choices/0/message/role"},
		{"identical wrong replies", singleTurnCase(), func(s *session.Session) { s.Events[1].Response.Choices[0].Message.Content = "wrong" }, "choices/0/message/content"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backends := []Backend{InMemoryBackend(), InMemoryBackend()}
			backends[1].Name = "shadow"
			for i := range backends {
				open := backends[i].Open
				backends[i].Open = func(ctx context.Context, name string) (*Services, error) {
					ss, err := open(ctx, name)
					if err == nil {
						ss.Session = &reloadDrift{Service: ss.Session, mutate: tc.mutate}
					}
					return ss, err
				}
			}
			report, err := (Runner{}).Run(context.Background(), []Case{tc.replay}, backends)
			if err != nil || report.FailedCases != 1 || report.BlockingDiffs != 2 {
				t.Fatalf("expected both backends to fail: report=%+v err=%v", report, err)
			}
			for _, diff := range report.Cases[0].Diffs {
				if diff.Exclusion == nil || !strings.Contains(diff.Exclusion.Error, tc.wantError) {
					t.Fatalf("missing failure detail: %+v", diff)
				}
			}
		})
	}
}

type reorderedState struct {
	session.Service
	writes int
}

func (s *reorderedState) UpdateSessionState(ctx context.Context, key session.Key, values session.StateMap) error {
	s.writes++
	data := session.StateMap{"x": []byte(`{"a":1,"b":2}`)}
	if err := s.Service.UpdateSessionState(ctx, key, data); err != nil {
		return err
	}
	return errors.New("reply lost")
}

func TestEquivalentStateConfirmsWriteAfterLostReply(t *testing.T) {
	ctx := context.Background()
	backend := InMemoryBackend()
	ss, err := backend.Open(ctx, "lost-reply")
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	service := &reorderedState{Service: ss.Session}
	ss.Session = service
	key := session.Key{AppName: "app", UserID: "user", SessionID: "case"}
	sess, err := service.CreateSession(ctx, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	ex := execution{services: ss, key: key, session: sess}
	err = ex.runStep(ctx, Step{Kind: StepUpdateState, Recovery: RecoveryRetryIdempotent, State: &StateInput{Scope: StateScopeSession, Values: session.StateMap{"x": []byte(`{"b":2,"a":1}`)}}})
	if err != nil || service.writes != 1 {
		t.Fatalf("writes=%d err=%v", service.writes, err)
	}
	for _, pair := range [][2][]byte{{nil, []byte{}}, {nil, []byte("null")}, {[]byte(`{"x":1,"x":2}`), []byte(`{"x":2}`)}, {[]byte("1"), []byte("2")}} {
		if equivalentStateValue(pair[0], pair[1]) {
			t.Errorf("unexpected match: %#v vs %#v", pair[0], pair[1])
		}
	}
}

func TestRequiredCasesNeedCompletedComparisons(t *testing.T) {
	for _, mode := range []ComparisonMode{ComparisonConsensus, ComparisonReference} {
		a, b := InMemoryBackend(), InMemoryBackend()
		b.Name = "shadow"
		report, err := (Runner{Mode: mode}).Run(context.Background(), []Case{singleTurnCase(), sessionTTLCase()}, []Backend{a, b})
		if err != nil {
			t.Fatal(err)
		}
		if err := report.RequirePassedCases("single_turn_text"); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"session_ttl", "missing"} {
			if err := report.RequirePassedCases(name); err == nil {
				t.Fatalf("accepted %s in %s", name, mode)
			}
		}
	}
}

func TestConsensusReportRejectsReorderedPairs(t *testing.T) {
	a, b, c := InMemoryBackend(), InMemoryBackend(), InMemoryBackend()
	b.Name, c.Name = "b", "c"
	report, err := (Runner{Mode: ComparisonConsensus}).Run(context.Background(), []Case{singleTurnCase()}, []Backend{a, b, c})
	if err != nil {
		t.Fatal(err)
	}
	pairs := report.Cases[0].Consensus.Pairs
	pairs[0], pairs[1] = pairs[1], pairs[0]
	if err := report.Validate(); err == nil {
		t.Fatal("accepted unordered pair matrix")
	}
}

func TestPassingCaseRequiresConsistentLocatorCatalogs(t *testing.T) {
	for _, mode := range []ComparisonMode{ComparisonReference, ComparisonConsensus} {
		for _, kind := range []string{"memory", "search"} {
			a, b := InMemoryBackend(), InMemoryBackend()
			b.Name = "shadow"
			report, err := (Runner{Mode: mode}).Run(context.Background(), []Case{memoryRetryRecoveryCase()}, []Backend{a, b})
			if err != nil {
				t.Fatal(err)
			}
			if err := report.RequirePassedCases("memory_retry_recovery"); err != nil {
				t.Fatal(err)
			}
			evidence := report.Cases[0].LocatorEvidence
			if kind == "memory" {
				evidence.MemoryIDs["shadow"] = nil
			} else {
				evidence.MemorySearchIDs["shadow"]["extra-query"] = []string{"memory-0"}
			}
			if err := report.RequirePassedCases("memory_retry_recovery"); err == nil {
				t.Errorf("%s accepted a clean pair with contradictory %s evidence", mode, kind)
			}
		}
	}
}

func TestInvalidReloadExpectationsFailBeforeBackendOpen(t *testing.T) {
	bad := string([]byte{0xff})
	tests := []struct {
		name     string
		expected ReloadExpectation
		want     string
	}{
		{"no checks", ReloadExpectation{}, "empty reload expectation"},
		{"missing logical ID", ReloadExpectation{Messages: []ExpectedMessage{{Text: "hello"}}}, "unique and non-empty"},
		{"duplicate logical ID", ReloadExpectation{Messages: []ExpectedMessage{{LogicalID: "a"}, {LogicalID: "a"}}}, "unique and non-empty"},
		{"invalid ID encoding", ReloadExpectation{Messages: []ExpectedMessage{{LogicalID: bad}}}, "expected logical ID"},
		{"invalid text encoding", ReloadExpectation{Messages: []ExpectedMessage{{LogicalID: "a", Text: bad}}}, "expected message text"},
		{"invalid role encoding", ReloadExpectation{Messages: []ExpectedMessage{{LogicalID: "a", Role: model.Role(bad)}}}, "expected message role"},
		{"too many messages", ReloadExpectation{Messages: make([]ExpectedMessage, maxReplayEvents+1)}, "too many expected messages"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := InMemoryBackend()
			b.Open = func(context.Context, string) (*Services, error) {
				t.Fatal("opened backend for invalid case")
				return nil, nil
			}
			c := Case{Name: "checkpoint", Requires: []Capability{CapabilitySession}, Steps: []Step{{Name: "read", Kind: StepReloadSession, Expect: &tc.expected}}}
			if _, err := Replay(context.Background(), c, b); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v; want %q", err, tc.want)
			}
		})
	}
}

func TestReloadRequiresCorrectIdentityAndStateAtReadBoundary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*session.Session)
		want   string
	}{
		{"logical identity", func(s *session.Session) { delete(s.Events[0].Extensions, logicalEventIDExtension) }, "logical ID"},
		{"invalid extension", func(s *session.Session) { s.Events[0].Extensions[logicalEventIDExtension] = json.RawMessage("false") }, "reloaded event 0"},
		{"stale state", func(s *session.Session) { s.SetState("phase", []byte("0")) }, "state differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := InMemoryBackend()
			open := backend.Open
			backend.Open = func(ctx context.Context, name string) (*Services, error) {
				s, err := open(ctx, name)
				if err == nil {
					s.Session = &reloadDrift{Service: s.Session, mutate: tc.mutate}
				}
				return s, err
			}
			if _, err := Replay(context.Background(), sessionReloadCase(), backend); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v; want %q", err, tc.want)
			}
		})
	}
}
