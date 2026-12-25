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
	"math"
	"strings"
	"testing"
	"time"
)

func TestRunnerRejectsInvalidComparisonMetadata(t *testing.T) {
	left := InMemoryBackend()
	left.Name = "left"
	right := InMemoryBackend()
	right.Name = "right"
	backends := []Backend{left, right}
	cases := PublicCases()[:1]

	tests := []struct {
		name   string
		runner Runner
		want   string
	}{
		{
			name:   "comparison mode is not UTF-8",
			runner: Runner{Mode: ComparisonMode("\xff")},
			want:   "comparison mode contains invalid UTF-8",
		},
		{
			name:   "reference backend is not UTF-8",
			runner: Runner{Reference: "\xff"},
			want:   "reference backend contains invalid UTF-8",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.runner.Run(context.Background(), cases, backends)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestRunnerUsesConfiguredReportClock(t *testing.T) {
	left := InMemoryBackend()
	left.Name = "left"
	right := InMemoryBackend()
	right.Name = "right"
	want := time.Date(2026, time.September, 20, 8, 30, 0, 0, time.FixedZone("UTC+8", 8*60*60))

	report, err := (Runner{Now: func() time.Time { return want }}).Run(
		context.Background(),
		PublicCases()[:1],
		[]Backend{left, right},
	)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got := report.GeneratedAt; !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("GeneratedAt = %v (%v), want %v in UTC", got, got.Location(), want.UTC())
	}
}

func TestReferenceComparisonRejectsUnverifiableSnapshots(t *testing.T) {
	validLeft := comparisonTestSnapshot("left", "case")
	validRight := comparisonTestSnapshot("right", "case")
	backends := []Backend{{Name: "left"}, {Name: "right"}}

	tests := []struct {
		name    string
		caseDef Case
		outcome replayOutcome
		want    string
	}{
		{
			name: "invalid allowed-diff policy",
			caseDef: Case{Name: "case", AllowedDiffs: []AllowedDiff{{
				BackendA: "left",
				BackendB: "right",
				Path:     "/session/id",
				Rule:     AllowedIgnore,
			}}},
			outcome: replayOutcome{snapshots: map[string]Snapshot{"left": validLeft, "right": validRight}},
			want:    "requires backend_a, backend_b, path, and reason",
		},
		{
			name:    "reference has no result or exclusion",
			caseDef: Case{Name: "case"},
			outcome: replayOutcome{snapshots: map[string]Snapshot{"right": validRight}},
			want:    "produced neither a snapshot nor exclusion evidence",
		},
		{
			name:    "reference snapshot is not JSON encodable",
			caseDef: Case{Name: "case"},
			outcome: replayOutcome{snapshots: map[string]Snapshot{
				"left":  comparisonTestSnapshotWithValue("left", "case", math.NaN()),
				"right": validRight,
			}},
			want: "encode baseline snapshot",
		},
		{
			name:    "snapshot case does not match comparison",
			caseDef: Case{Name: "case"},
			outcome: replayOutcome{snapshots: map[string]Snapshot{
				"left":  validLeft,
				"right": comparisonTestSnapshot("right", "other-case"),
			}},
			want: "does not match snapshots",
		},
		{
			name:    "compared snapshot is not JSON encodable",
			caseDef: Case{Name: "case"},
			outcome: replayOutcome{snapshots: map[string]Snapshot{
				"left":  validLeft,
				"right": comparisonTestSnapshotWithValue("right", "case", math.NaN()),
			}},
			want: "encode actual snapshot",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := compareReferenceSnapshots(test.caseDef, backends, "left", test.outcome)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("compareReferenceSnapshots() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestConsensusComparisonRejectsInvalidInputs(t *testing.T) {
	validLeft := comparisonTestSnapshot("left", "case")
	validRight := comparisonTestSnapshot("right", "case")

	tests := []struct {
		name      string
		snapshots map[string]Snapshot
		allowed   []AllowedDiff
		want      string
	}{
		{
			name:      "invalid allowed-diff policy",
			snapshots: map[string]Snapshot{"left": validLeft, "right": validRight},
			allowed:   []AllowedDiff{{BackendA: "left"}},
			want:      "requires backend_a, backend_b, path, and reason",
		},
		{
			name: "snapshot is not JSON encodable",
			snapshots: map[string]Snapshot{
				"left":  comparisonTestSnapshotWithValue("left", "case", math.NaN()),
				"right": validRight,
			},
			want: "encode snapshot for backend",
		},
		{
			name: "snapshot metadata does not match",
			snapshots: map[string]Snapshot{
				"left":  validLeft,
				"right": comparisonTestSnapshot("right", "other-case"),
			},
			want: "does not match snapshots",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := compareByConsensus("case", test.snapshots, test.allowed)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("compareByConsensus() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestConsensusValidationRejectsForgedEvidenceDetails(t *testing.T) {
	validResult := func() ConsensusResult {
		return ConsensusResult{
			Verdict:            ConsensusUnanimous,
			ComparableBackends: []string{"left", "right"},
			Pairs:              []PairComparison{{BackendA: "left", BackendB: "right"}},
		}
	}
	executionEvidence := func(backend string) Diff {
		return Diff{
			BackendA: backend,
			BackendB: backend,
			Path:     "/execution",
			Exclusion: &ExclusionEvidence{
				Backend: backend,
				Kind:    ExclusionExecutionFailure,
				Error:   "backend failed",
			},
		}
	}
	capabilityEvidence := func(backend string) Diff {
		return Diff{
			BackendA: backend,
			BackendB: backend,
			Path:     "/capabilities/memory",
			Allowed:  true,
			Exclusion: &ExclusionEvidence{
				Backend:    backend,
				Kind:       ExclusionUnsupportedCapability,
				Capability: CapabilityMemory,
			},
		}
	}

	tests := []struct {
		name   string
		result ConsensusResult
		diffs  []Diff
		known  map[string]struct{}
		want   string
	}{
		{
			name: "pair names unavailable first backend",
			result: ConsensusResult{
				Verdict:            ConsensusUnanimous,
				ComparableBackends: []string{"left", "right"},
				Pairs:              []PairComparison{{BackendA: "absent", BackendB: "left"}},
			},
			known: map[string]struct{}{"left": {}, "right": {}},
			want:  "names unavailable backend",
		},
		{
			name:   "unknown outlier",
			result: func() ConsensusResult { r := validResult(); r.Outliers = []string{"absent"}; return r }(),
			known:  map[string]struct{}{"left": {}, "right": {}},
			want:   "names unknown outlier",
		},
		{
			name:   "duplicate exclusion evidence",
			result: validResult(),
			diffs:  []Diff{capabilityEvidence("excluded"), capabilityEvidence("excluded")},
			known:  map[string]struct{}{"left": {}, "right": {}, "excluded": {}},
			want:   "repeats exclusion evidence",
		},
		{
			name:   "non-self exclusion evidence",
			result: func() ConsensusResult { r := validResult(); r.Pairs[0].BlockingDiffs = 1; return r }(),
			diffs: []Diff{{
				BackendA: "left", BackendB: "right", Path: "/state/session/value",
				Exclusion: &ExclusionEvidence{Backend: "right", Kind: ExclusionExecutionFailure, Error: "failed"},
			}},
			known: map[string]struct{}{"left": {}, "right": {}},
			want:  "uses non-self exclusion evidence",
		},
		{
			name:   "unknown exclusion backend",
			result: validResult(),
			diffs:  []Diff{executionEvidence("unknown")},
			known:  map[string]struct{}{"left": {}, "right": {}},
			want:   "exclusion names unknown backend",
		},
		{
			name:   "invalid execution evidence",
			result: validResult(),
			diffs: func() []Diff {
				diff := executionEvidence("excluded")
				diff.Allowed = true
				return []Diff{diff}
			}(),
			known: map[string]struct{}{"left": {}, "right": {}, "excluded": {}},
			want:  "invalid execution exclusion evidence",
		},
		{
			name:   "invalid capability evidence",
			result: validResult(),
			diffs: func() []Diff {
				diff := capabilityEvidence("excluded")
				diff.Exclusion.Capability = CapabilitySummary
				return []Diff{diff}
			}(),
			known: map[string]struct{}{"left": {}, "right": {}, "excluded": {}},
			want:  "invalid capability exclusion evidence",
		},
		{
			name:   "unknown exclusion kind",
			result: validResult(),
			diffs: []Diff{{
				BackendA: "excluded", BackendB: "excluded", Path: "/execution",
				Exclusion: &ExclusionEvidence{Backend: "excluded", Kind: "forged"},
			}},
			known: map[string]struct{}{"left": {}, "right": {}, "excluded": {}},
			want:  "unknown exclusion kind",
		},
		{
			name:   "reserved evidence path in pair",
			result: func() ConsensusResult { r := validResult(); r.Pairs[0].BlockingDiffs = 1; return r }(),
			diffs:  []Diff{{BackendA: "left", BackendB: "right", Path: "/execution"}},
			known:  map[string]struct{}{"left": {}, "right": {}},
			want:   "uses reserved evidence path",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateConsensusResult("case", test.result, test.diffs, test.known)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateConsensusResult() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestLocatorEvidenceRejectsAmbiguousMemoryIdentity(t *testing.T) {
	tests := []struct {
		name     string
		snapshot Snapshot
		want     string
	}{
		{
			name:     "memory without string id",
			snapshot: Snapshot{Memories: []CanonicalMap{{"id": 7}}},
			want:     "has no normalized id",
		},
		{
			name:     "memory with invalid UTF-8 id",
			snapshot: Snapshot{Memories: []CanonicalMap{{"id": "\xff"}}},
			want:     "locator memory id contains invalid UTF-8",
		},
		{
			name:     "duplicate memory id",
			snapshot: Snapshot{Memories: []CanonicalMap{{"id": "same"}, {"id": "same"}}},
			want:     "repeats normalized memory id",
		},
		{
			name:     "empty search name",
			snapshot: Snapshot{MemorySearches: map[string][]CanonicalMap{"": nil}},
			want:     "empty memory search name",
		},
		{
			name:     "search name is not UTF-8",
			snapshot: Snapshot{MemorySearches: map[string][]CanonicalMap{"\xff": nil}},
			want:     "locator memory search name contains invalid UTF-8",
		},
		{
			name: "search result without string id",
			snapshot: Snapshot{
				Memories:       []CanonicalMap{{"id": "memory-1"}},
				MemorySearches: map[string][]CanonicalMap{"query": {{"id": 7}}},
			},
			want: "has no normalized id",
		},
		{
			name: "search result absent from catalog",
			snapshot: Snapshot{
				Memories:       []CanonicalMap{{"id": "memory-1"}},
				MemorySearches: map[string][]CanonicalMap{"query": {{"id": "memory-2"}}},
			},
			want: "is absent from memory catalog",
		},
		{
			name: "duplicate search result id",
			snapshot: Snapshot{
				Memories: []CanonicalMap{{"id": "memory-1"}},
				MemorySearches: map[string][]CanonicalMap{
					"query": {{"id": "memory-1"}, {"id": "memory-1"}},
				},
			},
			want: "repeats memory id",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := buildLocatorEvidence(map[string]Snapshot{"backend": test.snapshot})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("buildLocatorEvidence() error = %v, want %q", err, test.want)
			}
		})
	}
}

func comparisonTestSnapshot(backend, caseName string) Snapshot {
	return comparisonTestSnapshotWithValue(backend, caseName, "value")
}

func comparisonTestSnapshotWithValue(backend, caseName string, value any) Snapshot {
	return Snapshot{
		Backend: backend,
		Case:    caseName,
		Session: CanonicalMap{"id": "session", "value": value},
		State: map[string]CanonicalMap{
			"app": {}, "user": {}, "session": {},
		},
		EventOrder:       map[string][]string{},
		MemorySearches:   map[string][]CanonicalMap{},
		Summaries:        map[string]CanonicalMap{},
		Tracks:           map[string][]CanonicalMap{},
		EventPages:       map[string][]CanonicalMap{},
		ExpirationChecks: map[string]bool{},
	}
}
