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
	"fmt"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// BenchmarkSnapshotComparison measures the comparison stage with replay and
// data generation outside the timer. A field differs in the final backend only.
func BenchmarkSnapshotComparison(b *testing.B) {
	for _, history := range []int{16, 256} {
		for _, count := range []int{2, 4, 8} {
			for _, differences := range []int{0, 1, history} {
				b.Run(fmt.Sprintf("events=%d/backends=%d/diffs=%d", history, count, differences), func(b *testing.B) {
					replayCase := Case{Name: "bench", Requires: []Capability{CapabilitySession}}
					for i := 0; i < history; i++ {
						id := fmt.Sprintf("event-%d", i)
						replayCase.Steps = append(replayCase.Steps, messageStep(id, id, i+1, "user", model.RoleUser, "original", ""))
					}
					backends := make([]Backend, count)
					outcome := replayOutcome{snapshots: make(map[string]Snapshot, count)}
					for i := range backends {
						backends[i] = InMemoryBackend()
						backends[i].Name = fmt.Sprintf("backend-%d", i)
						if i == count-1 {
							for j := history - differences; j < history; j++ {
								replayCase.Steps[j].Event.Event.Response.Choices[0].Message.Content = "changed"
							}
						}
						snap, err := Replay(context.Background(), replayCase, backends[i])
						if err != nil {
							b.Fatal(err)
						}
						outcome.snapshots[backends[i].Name] = snap
					}
					for _, mode := range []ComparisonMode{ComparisonReference, ComparisonConsensus} {
						b.Run(string(mode), func(b *testing.B) {
							want := differences
							if mode == ComparisonConsensus {
								want *= count - 1
							}
							b.ReportAllocs()
							for i := 0; i < b.N; i++ {
								diffs, _, _, err := compareSnapshots(replayCase, backends, mode, backends[0].Name, outcome)
								if err != nil || len(diffs) != want {
									b.Fatalf("got %d diffs, expected %d: %v", len(diffs), want, err)
								}
							}
						})
					}
				})
			}
		}
	}
}
