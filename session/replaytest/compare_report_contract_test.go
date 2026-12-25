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
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestComparePopulatesDomainLocators(t *testing.T) {
	newSnapshot := func(backend string) Snapshot {
		return Snapshot{
			Backend: backend,
			Case:    "locator-contract",
			Session: CanonicalMap{"id": "session-1"},
		}
	}
	tests := []struct {
		name   string
		mutate func(*Snapshot, *Snapshot)
		check  func(*testing.T, Diff)
	}{
		{
			name: "event index",
			mutate: func(left, right *Snapshot) {
				left.Events = []CanonicalMap{{"author": "left"}}
				right.Events = []CanonicalMap{{"author": "right"}}
			},
			check: func(t *testing.T, diff Diff) {
				if diff.EventIndex == nil || *diff.EventIndex != 0 {
					t.Fatalf("event index = %v, want 0", diff.EventIndex)
				}
			},
		},
		{
			name: "event page index",
			mutate: func(left, right *Snapshot) {
				left.EventPages = map[string][]CanonicalMap{"first": {{"author": "left"}}}
				right.EventPages = map[string][]CanonicalMap{"first": {{"author": "right"}}}
			},
			check: func(t *testing.T, diff Diff) {
				if diff.EventIndex == nil || *diff.EventIndex != 0 {
					t.Fatalf("event-page index = %v, want 0", diff.EventIndex)
				}
			},
		},
		{
			name: "summary filter key",
			mutate: func(left, right *Snapshot) {
				left.Summaries = map[string]CanonicalMap{"topic": {"text": "left"}}
				right.Summaries = map[string]CanonicalMap{"topic": {"text": "right"}}
			},
			check: func(t *testing.T, diff Diff) {
				if diff.SummaryFilterKey == nil || *diff.SummaryFilterKey != "topic" {
					t.Fatalf("summary filter key = %v, want topic", diff.SummaryFilterKey)
				}
			},
		},
		{
			name: "track name",
			mutate: func(left, right *Snapshot) {
				left.Tracks = map[string][]CanonicalMap{"tools": {{"track": "left"}}}
				right.Tracks = map[string][]CanonicalMap{"tools": {{"track": "right"}}}
			},
			check: func(t *testing.T, diff Diff) {
				if diff.TrackName != "tools" {
					t.Fatalf("track name = %q, want tools", diff.TrackName)
				}
			},
		},
		{
			name: "memory id",
			mutate: func(left, right *Snapshot) {
				left.Memories = []CanonicalMap{{"id": "memory-1", "content": "left"}}
				right.Memories = []CanonicalMap{{"id": "memory-1", "content": "right"}}
			},
			check: func(t *testing.T, diff Diff) {
				if diff.MemoryID != "memory-1" {
					t.Fatalf("memory id = %q, want memory-1", diff.MemoryID)
				}
			},
		},
		{
			name: "memory search id",
			mutate: func(left, right *Snapshot) {
				left.MemorySearches = map[string][]CanonicalMap{"query": {{"id": "memory-1", "score": 0.8}}}
				right.MemorySearches = map[string][]CanonicalMap{"query": {{"id": "memory-1", "score": 0.7}}}
			},
			check: func(t *testing.T, diff Diff) {
				if diff.MemoryID != "memory-1" {
					t.Fatalf("memory-search id = %q, want memory-1", diff.MemoryID)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			left, right := newSnapshot("left"), newSnapshot("right")
			test.mutate(&left, &right)
			diffs, err := Compare("locator-contract", left, right, nil)
			if err != nil {
				t.Fatalf("Compare() error = %v", err)
			}
			if len(diffs) != 1 {
				t.Fatalf("Compare() produced %d diffs, want 1: %+v", len(diffs), diffs)
			}
			if diffs[0].SessionID != "session-1" {
				t.Fatalf("session id = %q, want session-1", diffs[0].SessionID)
			}
			test.check(t, diffs[0])
		})
	}
}

func TestCompareRejectsUnencodableSnapshotsAndReportsStructuralChanges(t *testing.T) {
	newSnapshot := func(backend string) Snapshot {
		return Snapshot{
			Backend: backend,
			Case:    "structure-contract",
			Session: CanonicalMap{"id": "session-1"},
		}
	}
	left, right := newSnapshot("left"), newSnapshot("right")
	left.Session["value"] = make(chan int)
	if _, err := Compare("structure-contract", left, right, nil); err == nil ||
		!strings.Contains(err.Error(), "encode baseline snapshot") {
		t.Fatalf("Compare() baseline error = %v, want encoding rejection", err)
	}

	left, right = newSnapshot("left"), newSnapshot("right")
	right.Session["value"] = make(chan int)
	if _, err := Compare("structure-contract", left, right, nil); err == nil ||
		!strings.Contains(err.Error(), "encode actual snapshot") {
		t.Fatalf("Compare() actual error = %v, want encoding rejection", err)
	}

	left, right = newSnapshot("left"), newSnapshot("right")
	left.Session["value"] = CanonicalMap{"nested": true}
	right.Session["value"] = "scalar"
	left.Session["items"] = []any{"one"}
	right.Session["items"] = []any{"one", "two"}
	diffs, err := Compare("structure-contract", left, right, nil)
	if err != nil {
		t.Fatalf("Compare() error = %v", err)
	}
	wantPaths := map[string]struct{}{
		"/session/items/length": {},
		"/session/items/1":      {},
		"/session/value":        {},
	}
	if len(diffs) != len(wantPaths) {
		t.Fatalf("Compare() produced %d diffs, want %d: %+v", len(diffs), len(wantPaths), diffs)
	}
	seen := make(map[string]struct{}, len(diffs))
	for _, diff := range diffs {
		if _, ok := wantPaths[diff.Path]; !ok {
			t.Fatalf("Compare() reported unexpected structural path %q: %+v", diff.Path, diffs)
		}
		if _, duplicate := seen[diff.Path]; duplicate {
			t.Fatalf("Compare() reported structural path %q more than once: %+v", diff.Path, diffs)
		}
		seen[diff.Path] = struct{}{}
	}
	for path := range wantPaths {
		if _, found := seen[path]; !found {
			t.Errorf("Compare() did not report structural path %q: %+v", path, diffs)
		}
	}
	if _, err := Compare("", left, right, nil); err == nil || !strings.Contains(err.Error(), "case name") {
		t.Fatalf("Compare() empty-case error = %v, want case-name rejection", err)
	}
}

func TestNormalizedSnapshotPathGrammar(t *testing.T) {
	valid := []string{
		"/events", "/events/length", "/events/*/extensions/",
		"/events/*/stateDelta/key/json/", "/events/*/choices/0/message/tool_calls/0/extra_fields/",
		"/event_pages", "/event_pages/page", "/event_pages/page/length",
		"/expiration_checks", "/event_order", "/event_order/lane", "/event_order/lane/length",
		"/state", "/state/*", "/state/session", "/state/session/key", "/state/session/key/kind",
		"/memories", "/memories/length", "/memories/0", "/memories/0/memory/topics/length",
		"/memory_searches", "/memory_searches/query", "/memory_searches/query/length",
		"/memory_searches/query/0/memory/participants/0", "/summaries", "/summaries/filter",
		"/summaries/filter/topics/length", "/summaries/filter/boundary/version",
		"/tracks", "/tracks/tools", "/tracks/tools/length", "/tracks/tools/0/payload/",
		"/state/*/field", "/state/*/field/*",
		"/memories/0/id", "/memories/0/memory", "/memories/0/memory/location",
		"/memories/0/memory/participants", "/memories/0/memory/participants/2",
		"/memory_searches/query/0", "/memory_searches/query/0/id", "/memory_searches/query/0/memory",
		"/memory_searches/query/0/memory/kind", "/memory_searches/query/0/memory/*",
		"/summaries/filter/*", "/summaries/filter/boundary", "/summaries/filter/boundary/*",
		"/tracks/tools/0", "/tracks/tools/0/timestamp",
		"/execution", "/capabilities/session",
	}
	for _, path := range valid {
		t.Run("valid "+path, func(t *testing.T) {
			if err := validateSnapshotPathPattern(path); err != nil {
				t.Fatalf("validateSnapshotPathPattern(%q) error = %v", path, err)
			}
		})
	}

	invalid := []struct {
		path string
		want string
	}{
		{"/session/", "invalid field"},
		{"/events/length/author", "invalid suffix"},
		{"/event_pages/page/length/author", "invalid suffix"},
		{"/expiration_checks/ttl/extra", "invalid name or suffix"},
		{"/event_order/lane/length/extra", "invalid suffix"},
		{"/state/*/key/*/extra", "wildcard field has an invalid suffix"},
		{"/state/session/key/base64/extra", "scalar path has an invalid suffix"},
		{"/memories/length/id", "invalid suffix"},
		{"/memories/0/id/extra", "scalar path has an invalid suffix"},
		{"/memories/0/memory/topics/0/extra", "not in the normalized schema"},
		{"/memory_searches/query/length/id", "invalid suffix"},
		{"/memory_searches/query/0/memory/*/extra", "wildcard field has an invalid suffix"},
		{"/summaries/filter/text/extra", "scalar path has an invalid suffix"},
		{"/summaries/filter/topics/0/extra", "not in the normalized schema"},
		{"/summaries/filter/boundary/unknown", "not in the normalized schema"},
		{"/tracks/tools/length/track", "invalid suffix"},
		{"/tracks/tools/0/track/extra", "scalar path has an invalid suffix"},
		{"/execution/extra", "invalid suffix"},
		{"/capabilities/*", "invalid"},
		{"/state/*/", "empty key"}, {"/state/session/", "empty key"},
		{"/memories/first", "invalid index"},
		{"/memories/0/memory/kind/extra", "invalid suffix"},
		{"/memories/0/memory/not_a_field", "normalized schema"},
		{"/memories/0/not_a_field", "normalized schema"},
		{"/memories/0/memory/topics/length/0", "invalid suffix"},
		{"/memories/0/memory/topics/leading", "invalid index"},
		{"/memory_searches/query/nan", "invalid index"},
		{"/memory_searches/query/0/id/extra", "invalid suffix"},
		{"/memory_searches/query/0/memory/location/extra", "invalid suffix"},
		{"/memory_searches/query/0/memory/not_a_field", "normalized schema"},
		{"/memory_searches/query/0/not_a_field", "normalized schema"},
		{"/summaries/filter/*/extra", "invalid suffix"},
		{"/summaries/filter/boundary/", "invalid field"},
		{"/tracks/tools/first", "invalid index"},
		{"/tracks/tools/0/not_a_field", "normalized schema"},
		{"/unknown", "unknown snapshot path domain"},
	}
	for _, test := range invalid {
		t.Run("invalid "+test.path, func(t *testing.T) {
			err := validateSnapshotPathPattern(test.path)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateSnapshotPathPattern(%q) error = %v, want %q", test.path, err, test.want)
			}
		})
	}
}

func TestAllowedDiffValidationRejectsAmbiguousRules(t *testing.T) {
	valid := AllowedDiff{BackendA: "left", BackendB: "right", Path: "/session/id", Rule: AllowedIgnore, Reason: "documented"}
	tests := []struct {
		name   string
		mutate func(*AllowedDiff)
		want   string
	}{
		{"missing field", func(rule *AllowedDiff) { rule.Reason = "" }, "requires"},
		{"same backend", func(rule *AllowedDiff) { rule.BackendB = "left" }, "distinct"},
		{"relative path", func(rule *AllowedDiff) { rule.Path = "session/id" }, "JSON pointer"},
		{"bad pointer escape", func(rule *AllowedDiff) { rule.Path = "/state/~2" }, "invalid JSON pointer escape"},
		{"bad glob", func(rule *AllowedDiff) { rule.Path = "/events/[" }, "invalid path glob"},
		{"outside snapshot", func(rule *AllowedDiff) { rule.Path = "/other/value" }, "outside"},
		{"negative delta", func(rule *AllowedDiff) { rule.Rule, rule.Delta = AllowedWithinDelta, -1 }, "finite and non-negative"},
		{"nan delta", func(rule *AllowedDiff) { rule.Rule, rule.Delta = AllowedWithinDelta, math.NaN() }, "finite and non-negative"},
		{"infinite delta", func(rule *AllowedDiff) { rule.Rule, rule.Delta = AllowedWithinDelta, math.Inf(1) }, "finite and non-negative"},
		{"unknown rule", func(rule *AllowedDiff) { rule.Rule = "unknown" }, "unknown rule"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rule := valid
			test.mutate(&rule)
			err := validateAllowedDiffs([]AllowedDiff{rule})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateAllowedDiffs() error = %v, want %q", err, test.want)
			}
		})
	}
	if allowedByRule(AllowedDiff{Rule: "unknown"}, 1, true, 1, true) {
		t.Fatal("allowedByRule accepted an unknown rule")
	}
	if hasUnescapedGlobMeta(`\*`) || !hasUnescapedGlobMeta("?") || !hasUnescapedGlobMeta("[") {
		t.Fatal("glob metacharacter escaping contract mismatch")
	}
}

func TestReportSizeBudgetAccountsForNestedEvidence(t *testing.T) {
	report := validReferenceReport()
	report.Cases[0].LocatorEvidence = validLocatorEvidence()
	if err := validateReportSizeBudget(report); err != nil {
		t.Fatalf("validateReportSizeBudget() rejected bounded evidence: %v", err)
	}

	tests := []struct {
		name string
		fn   func() error
		want string
	}{
		{
			name: "diff JSON value",
			fn: func() error {
				return (&reportSizeBudget{remaining: maxReplayReportSize}).consumeDiff(
					Diff{Baseline: make(chan int)}, 0, 0,
				)
			},
			want: "unsupported type",
		},
		{
			name: "memory catalog count",
			fn: func() error {
				return (&reportSizeBudget{remaining: maxReplayReportSize}).consumeLocatorEvidence(&LocatorEvidence{
					MemoryIDs: map[string][]string{"backend": make([]string, maxReplayMemories+1)},
				})
			},
			want: "memories",
		},
		{
			name: "memory search count",
			fn: func() error {
				searches := make(map[string][]string, maxReplayMemorySearchCount+1)
				for index := 0; index <= maxReplayMemorySearchCount; index++ {
					searches[strconv.Itoa(index)] = nil
				}
				return (&reportSizeBudget{remaining: maxReplayReportSize}).consumeLocatorEvidence(&LocatorEvidence{
					MemorySearchIDs: map[string]map[string][]string{"backend": searches},
				})
			},
			want: "searches",
		},
		{
			name: "memory search result count",
			fn: func() error {
				return (&reportSizeBudget{remaining: maxReplayReportSize}).consumeLocatorEvidence(&LocatorEvidence{
					MemorySearchIDs: map[string]map[string][]string{
						"backend": {"query": make([]string, maxReplayMemories+1)},
					},
				})
			},
			want: "results",
		},
		{
			name: "consensus pair count",
			fn: func() error {
				return (&reportSizeBudget{remaining: maxReplayReportSize}).consumeConsensus(&ConsensusResult{
					Pairs: make([]PairComparison, maxReplayBackends*(maxReplayBackends-1)/2+1),
				})
			},
			want: "too many backend pairs",
		},
		{
			name: "reference pair count",
			fn: func() error {
				return (&reportSizeBudget{remaining: maxReplayReportSize}).consumeReference(&ReferenceResult{
					Pairs: make([]PairComparison, maxReplayBackends),
				})
			},
			want: "exceeds",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.fn()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("size budget error = %v, want %q", err, test.want)
			}
		})
	}

	if err := validateReportEncodedSize(Report{Cases: []CaseResult{{Diffs: []Diff{{Baseline: make(chan int)}}}}}); err == nil ||
		!strings.Contains(err.Error(), "encode report for size validation") {
		t.Fatalf("validateReportEncodedSize() error = %v, want marshal failure", err)
	}
}

func TestReportSizeBudgetEnforcesExactNestedBoundaries(t *testing.T) {
	filter := "filter"
	tests := []struct {
		name string
		fn   func(*reportSizeBudget) error
	}{
		{"empty case", func(b *reportSizeBudget) error { return b.consumeCase(CaseResult{}, 0) }},
		{"named case", func(b *reportSizeBudget) error {
			return b.consumeCase(CaseResult{Name: "case", Status: StatusPassed}, 0)
		}},
		{"empty diff", func(b *reportSizeBudget) error { return b.consumeDiff(Diff{}, 0, 0) }},
		{"named diff", func(b *reportSizeBudget) error {
			return b.consumeDiff(Diff{Case: "case", BackendA: "left", BackendB: "right"}, 0, 0)
		}},
		{"summary-located diff", func(b *reportSizeBudget) error {
			return b.consumeDiff(Diff{SummaryFilterKey: &filter}, 0, 0)
		}},
		{"excluded diff", func(b *reportSizeBudget) error {
			return b.consumeDiff(Diff{Exclusion: &ExclusionEvidence{}}, 0, 0)
		}},
		{"empty locator evidence", func(b *reportSizeBudget) error {
			return b.consumeLocatorEvidence(&LocatorEvidence{})
		}},
		{"locator memory backend", func(b *reportSizeBudget) error {
			return b.consumeLocatorEvidence(&LocatorEvidence{MemoryIDs: map[string][]string{"backend": nil}})
		}},
		{"locator memory id", func(b *reportSizeBudget) error {
			return b.consumeLocatorEvidence(&LocatorEvidence{MemoryIDs: map[string][]string{"backend": {"id"}}})
		}},
		{"locator search backend", func(b *reportSizeBudget) error {
			return b.consumeLocatorEvidence(&LocatorEvidence{MemorySearchIDs: map[string]map[string][]string{"backend": {}}})
		}},
		{"locator search result", func(b *reportSizeBudget) error {
			return b.consumeLocatorEvidence(&LocatorEvidence{
				MemorySearchIDs: map[string]map[string][]string{"backend": {"query": {"id"}}},
			})
		}},
		{"empty consensus", func(b *reportSizeBudget) error {
			return b.consumeConsensus(&ConsensusResult{})
		}},
		{"consensus verdict", func(b *reportSizeBudget) error {
			return b.consumeConsensus(&ConsensusResult{Verdict: ConsensusUnanimous})
		}},
		{"consensus comparable backend", func(b *reportSizeBudget) error {
			return b.consumeConsensus(&ConsensusResult{ComparableBackends: []string{"backend"}})
		}},
		{"consensus outlier", func(b *reportSizeBudget) error {
			return b.consumeConsensus(&ConsensusResult{Outliers: []string{"backend"}})
		}},
		{"empty reference", func(b *reportSizeBudget) error {
			return b.consumeReference(&ReferenceResult{})
		}},
		{"reference backend", func(b *reportSizeBudget) error {
			return b.consumeReference(&ReferenceResult{ComparableBackends: []string{"backend"}})
		}},
		{"backend pair", func(b *reportSizeBudget) error {
			return b.consumePairs([]PairComparison{{BackendA: "a", BackendB: "long-backend"}})
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertReportBudgetBoundary(t, test.fn)
		})
	}
}

func assertReportBudgetBoundary(t *testing.T, consume func(*reportSizeBudget) error) {
	t.Helper()
	full := &reportSizeBudget{remaining: maxReplayReportSize}
	if err := consume(full); err != nil {
		t.Fatalf("consume with full budget: %v", err)
	}
	used := maxReplayReportSize - full.remaining
	if used <= 0 {
		t.Fatal("consume used no report budget")
	}
	exact := &reportSizeBudget{remaining: used}
	if err := consume(exact); err != nil {
		t.Fatalf("consume with exact budget %d: %v", used, err)
	}
	if exact.remaining != 0 {
		t.Fatalf("consume left %d bytes from exact budget %d", exact.remaining, used)
	}
	short := &reportSizeBudget{remaining: used - 1}
	if err := consume(short); err == nil || !strings.Contains(err.Error(), "encoded-size budget") {
		t.Fatalf("consume with short budget %d error = %v, want encoded-size rejection", used-1, err)
	}
}

func TestReportJSONDecodingPreservesNumbersAndRejectsNilOutputs(t *testing.T) {
	var diff Diff
	if err := json.Unmarshal([]byte(`{"case":"c","backend_a":"a","backend_b":"b","path":"/session/id","baseline":9007199254740993,"actual":1}`), &diff); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if got, ok := diff.Baseline.(json.Number); !ok || got.String() != "9007199254740993" {
		t.Fatalf("baseline = %#v, want exact json.Number", diff.Baseline)
	}
	if err := decodeReportJSON([]byte(`{}`), maxReplayReportSize, nil); err == nil {
		t.Fatal("decodeReportJSON accepted a nil output")
	}
	var report Report
	if err := json.Unmarshal([]byte(`{"generated_at":`), &report); err == nil {
		t.Fatal("Report.UnmarshalJSON accepted malformed JSON")
	}
	if err := json.Unmarshal([]byte(`{"case":`), &diff); err == nil {
		t.Fatal("Diff.UnmarshalJSON accepted malformed JSON")
	}
}

func TestSerializedReportRejectsMisattributedEvidence(t *testing.T) {
	fixture, err := os.ReadFile("testdata/session_memory_summary_track_diff_report.json")
	if err != nil {
		t.Fatal(err)
	}
	// Each mutation starts from a fresh, otherwise valid report, as it would
	// arrive from a CI artifact store.
	tests := []struct {
		name   string
		mutate func(*CaseResult)
	}{
		{"unkeyed summary", func(c *CaseResult) { c.Diffs[2].Path = "/summaries" }},
		{"missing summary key", func(c *CaseResult) { c.Diffs[2].SummaryFilterKey = nil }},
		{"wrong summary key", func(c *CaseResult) { key := "other"; c.Diffs[2].SummaryFilterKey = &key }},
		{"unkeyed track", func(c *CaseResult) { c.Diffs[3].Path = "/tracks" }},
		{"missing track name", func(c *CaseResult) { c.Diffs[3].TrackName = "" }},
		{"wrong track name", func(c *CaseResult) { c.Diffs[3].TrackName = "other" }},
		{"event index on root", func(c *CaseResult) { c.Diffs[0].Path = "/" }},
		{"event index on total", func(c *CaseResult) { c.Diffs[0].Path = "/events/length" }},
		{"event index on whole page", func(c *CaseResult) { c.Diffs[0].Path = "/event_pages/first" }},
		{"event index on page length", func(c *CaseResult) { c.Diffs[0].Path = "/event_pages/first/length" }},
		{"event index on state", func(c *CaseResult) { c.Diffs[0].Path = "/state/app/k" }},
		{"memory id on other domain", func(c *CaseResult) { c.Diffs[1].Path = "/events" }},
		{"summary key on other domain", func(c *CaseResult) { c.Diffs[2].Path = "/events" }},
		{"track name on other domain", func(c *CaseResult) { c.Diffs[3].Path = "/events" }},
		{"memory id on entire search", func(c *CaseResult) { c.Diffs[1].Path = "/memory_searches/rank-replay-reports" }},
		{"memory id on search length", func(c *CaseResult) { c.Diffs[1].Path = "/memory_searches/rank-replay-reports/length" }},
		{"missing memory id", func(c *CaseResult) { c.Diffs[1].MemoryID = "" }},
		{"missing locator evidence", func(c *CaseResult) { c.LocatorEvidence = nil }},
		{"missing search backend", func(c *CaseResult) { delete(c.LocatorEvidence.MemorySearchIDs, "sqlite") }},
		{"wrong indexed id", func(c *CaseResult) { c.Diffs[1].MemoryID = "other" }},
		{"empty catalog id", func(c *CaseResult) { c.LocatorEvidence.MemoryIDs["sqlite"] = []string{""} }},
		{"duplicate catalog id", func(c *CaseResult) { c.LocatorEvidence.MemoryIDs["sqlite"] = []string{"memory-0", "memory-0"} }},
		{"unknown catalog backend", func(c *CaseResult) {
			delete(c.LocatorEvidence.MemoryIDs, "sqlite")
			c.LocatorEvidence.MemoryIDs["absent"] = nil
		}},
		{"extra catalog", func(c *CaseResult) { c.LocatorEvidence.MemoryIDs["extra"] = nil }},
		{"extra search backend", func(c *CaseResult) { c.LocatorEvidence.MemorySearchIDs["extra"] = nil }},
		{"unregistered search backend", func(c *CaseResult) {
			delete(c.LocatorEvidence.MemorySearchIDs, "sqlite")
			c.LocatorEvidence.MemorySearchIDs["absent"] = nil
		}},
		{"empty search name", func(c *CaseResult) { c.LocatorEvidence.MemorySearchIDs["sqlite"][""] = nil }},
		{"empty result id", func(c *CaseResult) { c.LocatorEvidence.MemorySearchIDs["sqlite"]["query"] = []string{""} }},
		{"unknown result id", func(c *CaseResult) { c.LocatorEvidence.MemorySearchIDs["sqlite"]["query"] = []string{"foreign"} }},
		{"duplicate ranked result", func(c *CaseResult) {
			c.LocatorEvidence.MemorySearchIDs["sqlite"]["query"] = []string{"memory-0", "memory-0"}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var r Report
			if err := json.Unmarshal(fixture, &r); err != nil {
				t.Fatal(err)
			}
			if err := r.Validate(); err != nil {
				t.Fatalf("invalid original fixture: %v", err)
			}
			tc.mutate(&r.Cases[0])
			if err := r.Validate(); err == nil {
				t.Fatal("accepted contradictory locator evidence")
			}
		})
	}
}

func TestRunnerExclusionsSurviveValidationOnlyWithMatchingEvidence(t *testing.T) {
	tests := []struct {
		name        string
		unsupported bool
		mutate      func(*Diff)
	}{
		{"absent failure evidence", false, func(d *Diff) { d.Exclusion = nil }},
		{"wrong failure kind", false, func(d *Diff) { d.Exclusion.Kind = ExclusionUnsupportedCapability }},
		{"absent error", false, func(d *Diff) { d.Exclusion.Error = "" }},
		{"unknown failed backend", false, func(d *Diff) { d.Exclusion.Backend = "other" }},
		{"failure labeled capability", false, func(d *Diff) { d.Exclusion.Capability = CapabilityMemory }},
		{"allowed failure", false, func(d *Diff) { d.Allowed = true }},
		{"different observed error", false, func(d *Diff) { d.Actual = "different" }},
		{"different baseline", false, func(d *Diff) { d.Baseline = "failed" }},
		{"failure attributed to reference", false, func(d *Diff) { d.Exclusion.Backend = d.BackendA }},
		{"failure on semantic path", false, func(d *Diff) { d.Path = "/session/id" }},
		{"capability lacks evidence", true, func(d *Diff) { d.Exclusion = nil }},
		{"capability attributed to reference", true, func(d *Diff) { d.Exclusion.Backend = d.BackendA }},
		{"unknown capability path", true, func(d *Diff) { d.Path = "/capabilities/does-not-exist" }},
		{"blocking capability", true, func(d *Diff) { d.Allowed = false }},
		{"capability marked available", true, func(d *Diff) { d.Actual = true }},
		{"unsupported capability has error", true, func(d *Diff) { d.Exclusion.Error = "some error" }},
		{"capability evidence for different capability", true, func(d *Diff) { d.Exclusion.Capability = CapabilityMemory }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			good, other := InMemoryBackend(), InMemoryBackend()
			other.Name = "other-service"
			c := singleTurnCase()
			if tc.unsupported {
				c = sessionTTLCase()
				good = sessionTTLTestBackend()
			} else {
				other.Open = func(context.Context, string) (*Services, error) { return nil, errors.New("cannot open") }
			}
			report, err := (Runner{Reference: good.Name}).Run(context.Background(), []Case{c}, []Backend{good, other})
			if err != nil {
				t.Fatal(err)
			}
			if err := report.Validate(); err != nil {
				t.Fatalf("original report: %v", err)
			}
			diff := &report.Cases[0].Diffs[0]
			tc.mutate(diff)
			if err := report.Validate(); err == nil {
				t.Fatal("accepted malformed exclusion")
			}
		})
	}
}
