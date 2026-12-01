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
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestFullCapabilitiesMatchesPortableCapabilities(t *testing.T) {
	if got, want := FullCapabilities(), PortableCapabilities(); !reflect.DeepEqual(got, want) {
		t.Fatalf("FullCapabilities() = %#v, want %#v", got, want)
	}
}

func TestNormalizeSnapshotRejectsMalformedBackendOutput(t *testing.T) {
	tests := []struct {
		name         string
		required     Capabilities
		appState     session.StateMap
		userState    session.StateMap
		memories     []*memory.Entry
		searches     map[string][]*memory.Entry
		observations []snapshotObservations
		mutate       func(*session.Session)
		want         string
	}{
		{
			name:     "app normalized value expansion",
			required: Capabilities{CapabilityAppState: true},
			appState: session.StateMap{"binary": []byte(strings.Repeat("\xff", maxReplayStateValueSize))},
			want:     "app state key \"binary\" normalized output exceeds",
		},
		{
			name:      "user normalized value expansion",
			required:  Capabilities{CapabilityUserState: true},
			userState: session.StateMap{"binary": []byte(strings.Repeat("\xff", maxReplayStateValueSize))},
			want:      "user state key \"binary\" normalized output exceeds",
		},
		{
			name:     "session normalized value expansion",
			required: Capabilities{CapabilitySessionState: true},
			mutate: func(sess *session.Session) {
				sess.State["binary"] = []byte(strings.Repeat("\xff", maxReplayStateValueSize))
			},
			want: "session state key \"binary\" normalized output exceeds",
		},
		{
			name:     "event identity",
			required: Capabilities{},
			mutate: func(sess *session.Session) {
				sess.Events = []event.Event{{ID: "physical-without-logical"}}
			},
			want: "has no logical id",
		},
		{
			name:     "nil memory",
			required: Capabilities{CapabilityMemory: true},
			memories: []*memory.Entry{nil},
			want:     "memory 0 is nil",
		},
		{
			name:     "unnamed memory search",
			required: Capabilities{CapabilityMemorySearch: true},
			searches: map[string][]*memory.Entry{"": nil},
			want:     "memory search has no name",
		},
		{
			name:     "oversized summary key",
			required: Capabilities{CapabilitySummary: true},
			mutate: func(sess *session.Session) {
				sess.Summaries[strings.Repeat("s", maxReplaySummaryKeySize+1)] = nil
			},
			want: "summary filter key",
		},
		{
			name:     "oversized track name",
			required: Capabilities{CapabilityTrack: true},
			mutate: func(sess *session.Session) {
				name := session.Track(strings.Repeat("t", maxReplayTrackNameSize+1))
				sess.Tracks[name] = nil
			},
			want: "track name",
		},
		{
			name:     "unnamed event page",
			required: Capabilities{CapabilityEventPage: true},
			observations: []snapshotObservations{{
				eventPages: map[string][]event.Event{"": nil},
			}},
			want: "event page has an empty name",
		},
		{
			name:     "unnamed expiration check",
			required: Capabilities{CapabilitySessionTTL: true},
			observations: []snapshotObservations{{
				expirationChecks: map[string]bool{"": true},
			}},
			want: "expiration check has an empty name",
		},
		{
			name:     "invalid expiration check name",
			required: Capabilities{CapabilitySessionTTL: true},
			observations: []snapshotObservations{{
				expirationChecks: map[string]bool{string([]byte{0xff}): true},
			}},
			want: "expiration check name contains invalid UTF-8",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sess := replayTestSession()
			if test.mutate != nil {
				test.mutate(sess)
			}
			_, err := normalizeSnapshot(
				"backend", "case", EventOrderGlobal, nil, test.required, nil,
				sess, test.appState, test.userState, test.memories, test.searches,
				test.observations...,
			)
			requireReplayErrorContains(t, err, test.want)
		})
	}
}

func TestNormalizationResourceAndIdentityDefenses(t *testing.T) {
	t.Run("normalized state marshal", func(t *testing.T) {
		err := validateNormalizedStateOutput("state", CanonicalMap{"bad": math.Inf(1)})
		requireReplayErrorContains(t, err, "cannot be encoded")
	})

	t.Run("normalized state key count", func(t *testing.T) {
		state := make(CanonicalMap, maxReplayStateKeyCount+1)
		for index := 0; index <= maxReplayStateKeyCount; index++ {
			state[strconv.Itoa(index)] = nil
		}
		err := validateNormalizedStateOutput("state", state)
		requireReplayErrorContains(t, err, "contains")
	})

	t.Run("normalized state total bytes", func(t *testing.T) {
		state := make(CanonicalMap)
		value := strings.Repeat("v", maxReplayStateValueSize-2)
		for index := 0; index < maxReplayStateTotalSize/maxReplayStateValueSize+1; index++ {
			state[string(rune('a'+index))] = value
		}
		err := validateNormalizedStateOutput("state", state)
		requireReplayErrorContains(t, err, "normalized output exceeds")
	})

	t.Run("memory catalog count", func(t *testing.T) {
		_, _, err := normalizeMemoryCatalog(make([]*memory.Entry, maxReplayMemories+1))
		requireReplayErrorContains(t, err, "memory catalog contains")
	})

	t.Run("duplicate physical memory id", func(t *testing.T) {
		entries := []*memory.Entry{
			replayTestMemory("same", "first"),
			replayTestMemory("same", "second"),
		}
		_, _, err := normalizeMemoryCatalog(entries)
		requireReplayErrorContains(t, err, "duplicate memory id")
	})

	t.Run("duplicate normalized memory", func(t *testing.T) {
		entries := []*memory.Entry{
			replayTestMemory("first", "same"),
			replayTestMemory("second", "same"),
		}
		_, _, err := normalizeMemoryCatalog(entries)
		requireReplayErrorContains(t, err, "duplicate normalized memory entry")
	})

	t.Run("memory metadata size", func(t *testing.T) {
		entry := replayTestMemory(strings.Repeat("i", maxReplayMemorySize+1), "content")
		_, err := normalizeMemoryEntry(entry, "memory")
		requireReplayErrorContains(t, err, "metadata exceeds")
	})

	t.Run("memory encoded size", func(t *testing.T) {
		entry := replayTestMemory("id", strings.Repeat("\n", maxReplayMemorySize/2+1))
		_, err := normalizeMemoryEntry(entry, "memory")
		requireReplayErrorContains(t, err, "memory exceeds")
	})

	t.Run("invalid memory topic", func(t *testing.T) {
		entry := replayTestMemory("id", "content")
		entry.Memory.Topics = []string{string([]byte{0xff})}
		_, err := normalizeMemoryEntry(entry, "memory")
		requireReplayErrorContains(t, err, "topic 0 contains invalid UTF-8")
	})

	t.Run("invalid memory participant", func(t *testing.T) {
		entry := replayTestMemory("id", "content")
		entry.Memory.Participants = []string{string([]byte{0xff})}
		_, err := normalizeMemoryEntry(entry, "memory")
		requireReplayErrorContains(t, err, "participant 0 contains invalid UTF-8")
	})

	t.Run("memory search name size", func(t *testing.T) {
		_, err := normalizeMemorySearches(
			map[string][]*memory.Entry{strings.Repeat("q", maxReplayMemorySearchNameSize+1): nil},
			nil,
		)
		requireReplayErrorContains(t, err, "memory search name")
	})

	t.Run("memory search duplicate id", func(t *testing.T) {
		entry := replayTestMemory("id", "content")
		_, identities, err := normalizeMemoryCatalog([]*memory.Entry{entry})
		if err != nil {
			t.Fatalf("normalizeMemoryCatalog() error = %v", err)
		}
		_, err = normalizeMemorySearches(
			map[string][]*memory.Entry{"query": {entry, entry}},
			identities,
		)
		requireReplayErrorContains(t, err, "repeats id")
	})

	t.Run("memory search missing reference", func(t *testing.T) {
		entry := replayTestMemory("id", "content")
		_, identities, err := normalizeMemoryCatalog([]*memory.Entry{entry})
		if err != nil {
			t.Fatalf("normalizeMemoryCatalog() error = %v", err)
		}
		_, err = normalizeMemorySearches(
			map[string][]*memory.Entry{"query": {entry}},
			identities,
			map[string]map[string]string{"query": {}},
		)
		requireReplayErrorContains(t, err, "has no search-time reference")
	})

	t.Run("summary encoded size", func(t *testing.T) {
		sess := replayTestSession()
		sess.Summaries[""] = &session.Summary{
			Summary: strings.Repeat("s", maxReplaySummarySize-1),
		}
		_, err := normalizeSummaries(sess, nil, nil)
		requireReplayErrorContains(t, err, "normalized summary")
	})

	t.Run("track payload size", func(t *testing.T) {
		sess := replayTestSession()
		sess.Tracks["audit"] = &session.TrackEvents{
			Track: "audit",
			Events: []session.TrackEvent{{
				Track:   "audit",
				Payload: json.RawMessage(strconv.Quote(strings.Repeat("x", maxReplayTrackPayload+1))),
			}},
		}
		_, err := normalizeTracks(sess, sess.CreatedAt)
		requireReplayErrorContains(t, err, "payload exceeds")
	})

	t.Run("multiple JSON values", func(t *testing.T) {
		var value any
		err := decodeJSON([]byte(`{} {}`), &value)
		requireReplayErrorContains(t, err, "multiple JSON values")
	})

	t.Run("retained event fallback identity", func(t *testing.T) {
		evt := event.Event{ID: "physical", Timestamp: time.Unix(2, 0)}
		got := retainedEventIDs(
			[]event.Event{evt},
			&session.Summary{Boundary: session.NewSummaryBoundary("", time.Unix(1, 0))},
			"",
			nil,
		)
		if !reflect.DeepEqual(got, []string{"event-0"}) {
			t.Fatalf("retainedEventIDs() = %#v, want fallback event id", got)
		}
	})

	if got := normalizeTimestampPresence(json.Number("0")); got != nil {
		t.Fatalf("normalizeTimestampPresence(json.Number(0)) = %#v, want nil", got)
	}
}

func TestRecoveryDefenses(t *testing.T) {
	t.Run("canceled recovery read", func(t *testing.T) {
		exec := newRecoveryTestExecution(t)
		ctx, cancel := context.WithCancel(context.Background())
		exec.services.Session = &recoveryGetSessionService{
			Service: exec.services.Session,
			cancel:  cancel,
		}
		_, err := exec.loadRecoverySession(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("loadRecoverySession() error = %v, want context.Canceled", err)
		}
	})

	t.Run("nil recovery session", func(t *testing.T) {
		exec := newRecoveryTestExecution(t)
		exec.services.Session = &recoveryGetSessionService{
			Service:   exec.services.Session,
			returnNil: true,
		}
		_, err := exec.loadRecoverySession(context.Background())
		requireReplayErrorContains(t, err, "backend returned nil session")
	})

	t.Run("recovery read error", func(t *testing.T) {
		exec := newRecoveryTestExecution(t)
		want := errors.New("read failed")
		exec.services.Session = &recoveryGetSessionService{
			Service: exec.services.Session,
			err:     want,
		}
		_, err := exec.loadRecoverySession(context.Background())
		if !errors.Is(err, want) {
			t.Fatalf("loadRecoverySession() error = %v, want %v", err, want)
		}
	})

	t.Run("unsupported recovery kinds", func(t *testing.T) {
		exec := newRecoveryTestExecution(t)
		committed, err := exec.verifyRecoveredCommit(
			context.Background(), Step{Kind: StepCreateSummary}, recoveryWitness{},
		)
		if committed {
			t.Fatal("summary recovery committed = true, want false")
		}
		requireReplayErrorContains(t, err, "no portable expected value")

		committed, err = exec.verifyRecoveredCommit(
			context.Background(), Step{Kind: StepReloadSession}, recoveryWitness{},
		)
		if committed {
			t.Fatal("read-step recovery committed = true, want false")
		}
		requireReplayErrorContains(t, err, "recovery is unsupported")
	})

	t.Run("event counting skips other identities", func(t *testing.T) {
		base := time.Unix(1, 0)
		wanted := causalEvent(t, "wanted", "", "wanted")
		wanted.Timestamp = base.Add(time.Second)
		other := causalEvent(t, "other", "", "other")
		other.Timestamp = base.Add(2 * time.Second)
		sess := replayTestSession()
		sess.Events = []event.Event{other, wanted}
		count, matches, err := countRecoveryEvents(sess, "wanted", "not-the-fingerprint", base)
		if err != nil {
			t.Fatalf("countRecoveryEvents() error = %v", err)
		}
		if count != 1 || matches != 0 {
			t.Fatalf("countRecoveryEvents() = (%d, %d), want (1, 0)", count, matches)
		}
	})

	t.Run("event fingerprint rejects invalid strings", func(t *testing.T) {
		evt := causalEvent(t, "event", "", "content")
		evt.Author = string([]byte{0xff})
		_, err := recoveryEventFingerprint(&evt, "event", time.Time{})
		requireReplayErrorContains(t, err, "invalid UTF-8")
	})

	t.Run("nil track witness", func(t *testing.T) {
		_, err := countMatchingTrackEvents(replayTestSession(), nil)
		requireReplayErrorContains(t, err, "track recovery witness is nil")
	})

	t.Run("invalid track witness payload", func(t *testing.T) {
		_, err := countMatchingTrackEvents(replayTestSession(), &session.TrackEvent{
			Track:   "audit",
			Payload: json.RawMessage(`{"duplicate":1,"duplicate":2}`),
		})
		requireReplayErrorContains(t, err, "duplicate json object key")
	})

	t.Run("invalid stored track payload", func(t *testing.T) {
		instant := time.Unix(1, 0)
		sess := replayTestSession()
		sess.Tracks["audit"] = &session.TrackEvents{
			Track: "audit",
			Events: []session.TrackEvent{
				{Track: "other", Timestamp: instant, Payload: json.RawMessage(`{}`)},
				{Track: "audit", Timestamp: instant, Payload: json.RawMessage(`{`)},
			},
		}
		_, err := countMatchingTrackEvents(sess, &session.TrackEvent{
			Track: "audit", Timestamp: instant, Payload: json.RawMessage(`{}`),
		})
		requireReplayErrorContains(t, err, "track \"audit\" event 1 payload")
	})

	t.Run("memory metadata defaults", func(t *testing.T) {
		entry := replayTestMemory("id", "content")
		entry.Memory.Kind = memory.KindFact
		entry.Memory.Participants = []string{"ALICE", "bob"}
		entry.Memory.Location = "office"
		input := &MemoryInput{
			Memory: "content",
			Metadata: &memory.Metadata{
				Participants: []string{" bob ", "ALICE", "alice"},
				Location:     " office ",
			},
		}
		if !memoryEntryMatchesInput(entry, input, "app", "user") {
			t.Fatal("memoryEntryMatchesInput() = false, want normalized metadata match")
		}
		input.Topics = []string{"topic"}
		if memoryEntryMatchesInput(entry, input, "app", "user") {
			t.Fatal("memoryEntryMatchesInput() accepted mismatched topics")
		}
	})
}

func replayTestSession() *session.Session {
	instant := time.Unix(1, 0).UTC()
	return &session.Session{
		ID:        "session",
		AppName:   "app",
		UserID:    "user",
		State:     make(session.StateMap),
		Tracks:    make(map[session.Track]*session.TrackEvents),
		Summaries: make(map[string]*session.Summary),
		CreatedAt: instant,
		UpdatedAt: instant,
	}
}

func replayTestMemory(id, content string) *memory.Entry {
	return &memory.Entry{
		ID:      id,
		AppName: "app",
		UserID:  "user",
		Memory:  &memory.Memory{Memory: content},
	}
}

func newRecoveryTestExecution(t *testing.T) *execution {
	t.Helper()
	ctx := context.Background()
	services, err := InMemoryBackend().Open(ctx, "recovery-contract")
	if err != nil {
		t.Fatalf("open in-memory backend: %v", err)
	}
	t.Cleanup(func() {
		if err := services.Close(); err != nil {
			t.Errorf("close in-memory backend: %v", err)
		}
	})
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	sess, err := services.Session.CreateSession(ctx, key, nil)
	if err != nil {
		t.Fatalf("create recovery session: %v", err)
	}
	return &execution{services: services, key: key, session: sess}
}

func requireReplayErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want substring %q", err, want)
	}
}

type recoveryGetSessionService struct {
	session.Service
	cancel    context.CancelFunc
	returnNil bool
	err       error
}

func (s *recoveryGetSessionService) GetSession(
	ctx context.Context,
	key session.Key,
	options ...session.Option,
) (*session.Session, error) {
	if s.err != nil {
		return nil, s.err
	}
	sess, err := s.Service.GetSession(ctx, key, options...)
	if s.cancel != nil {
		s.cancel()
	}
	if s.returnNil {
		return nil, err
	}
	return sess, err
}
