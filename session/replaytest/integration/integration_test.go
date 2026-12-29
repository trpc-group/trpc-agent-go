//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package integration

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	memorymysql "trpc.group/trpc-go/trpc-agent-go/memory/mysql"
	memorypostgres "trpc.group/trpc-go/trpc-agent-go/memory/postgres"
	memoryredis "trpc.group/trpc-go/trpc-agent-go/memory/redis"
	sessionclickhouse "trpc.group/trpc-go/trpc-agent-go/session/clickhouse"
	sessionmysql "trpc.group/trpc-go/trpc-agent-go/session/mysql"
	sessionpostgres "trpc.group/trpc-go/trpc-agent-go/session/postgres"
	sessionredis "trpc.group/trpc-go/trpc-agent-go/session/redis"
	"trpc.group/trpc-go/trpc-agent-go/session/replaytest"
)

// Each DSN must point at a disposable database. Each Open gets its own
// tables or key namespace, including repeated executions of the same case.
func TestNetworkReplay(t *testing.T) {
	for _, target := range []struct{ name, env string }{
		{"redis", "TRPC_REPLAY_REDIS_DSN"},
		{"postgres", "TRPC_REPLAY_POSTGRES_DSN"},
		{"mysql", "TRPC_REPLAY_MYSQL_DSN"},
		{"clickhouse", "TRPC_REPLAY_CLICKHOUSE_DSN"},
	} {
		t.Run(target.name, func(t *testing.T) {
			dsn := os.Getenv(target.env)
			if dsn == "" {
				t.Skipf("set %s to a disposable database to enable replay", target.env)
			}
			backend := networkBackend(target.name, dsn)
			cases := replaytest.PublicCases()
			if target.name == "mysql" || target.name == "clickhouse" {
				for i := range cases {
					for _, path := range []string{"/events/*/timestamp", "/events/*/response/timestamp", "/tracks/*/*/timestamp", "/summaries/*/updated_at", "/summaries/*/boundary/cutoff_at"} {
						cases[i].AllowedDiffs = append(cases[i].AllowedDiffs, replaytest.AllowedDiff{BackendA: "inmemory", BackendB: target.name, Path: path, Rule: replaytest.AllowedWithinDelta, Delta: 1000, Reason: "session creation timestamps are stored at microsecond precision"})
					}
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			report, err := (replaytest.Runner{Reference: "inmemory"}).Run(ctx, cases, []replaytest.Backend{replaytest.InMemoryBackend(), backend})
			if err != nil {
				t.Fatal(err)
			}
			if err := report.Validate(); err != nil {
				t.Fatal(err)
			}
			for _, result := range report.Cases {
				t.Logf("%s: %s", result.Name, result.Status)
				for _, diff := range result.Diffs {
					if !diff.Allowed {
						raw, err := json.Marshal(diff)
						if err != nil {
							t.Fatal(err)
						}
						t.Errorf("%s: %s", result.Name, raw)
					}
				}
			}
			wantUnsupported := 2 // event pagination and the unconfigured TTL
			if target.name == "clickhouse" {
				// Four Memory cases, two Track cases and concurrent state.
				wantUnsupported += 7
			}
			if !report.IsClean() || report.UnsupportedCases != wantUnsupported || len(report.Cases) != len(replaytest.PublicCases()) {
				t.Fatalf("passed=%d unsupported=%d", report.PassedCases, report.UnsupportedCases)
			}
		})
	}
}

func networkBackend(name, dsn string) replaytest.Backend {
	caps := replaytest.PortableCapabilities()
	if name == "clickhouse" {
		// ClickHouse replaces an entire session-state row on each write.
		// Independent writers cannot atomically merge concurrent state updates.
		delete(caps, replaytest.CapabilityConcurrentState)
		delete(caps, replaytest.CapabilityTrack)
		delete(caps, replaytest.CapabilityConcurrentTrack)
		delete(caps, replaytest.CapabilityMemory)
		delete(caps, replaytest.CapabilityMemorySearch)
		delete(caps, replaytest.CapabilityConcurrentMemory)
	}
	return replaytest.Backend{Name: name, Capabilities: caps, Open: func(ctx context.Context, _ string) (*replaytest.Services, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var namespace [8]byte
		if _, err := rand.Read(namespace[:]); err != nil {
			return nil, err
		}
		prefix := fmt.Sprintf("r%x", namespace)
		services := &replaytest.Services{}
		sum := &replaytest.DeterministicSummarizer{}
		var err error
		switch name {
		case "redis":
			services.Session, err = sessionredis.NewService(
				sessionredis.WithRedisClientURL(dsn),
				sessionredis.WithKeyPrefix(prefix),
				sessionredis.WithEnableAsyncPersist(false),
				sessionredis.WithSummarizer(sum),
				sessionredis.WithCascadeFullSessionSummary(false),
			)
			if err == nil {
				services.Memory, err = memoryredis.NewService(memoryredis.WithRedisClientURL(dsn), memoryredis.WithKeyPrefix(prefix))
			}
		case "postgres":
			services.Session, err = sessionpostgres.NewService(
				sessionpostgres.WithPostgresClientDSN(dsn),
				sessionpostgres.WithTablePrefix(prefix),
				sessionpostgres.WithEnableAsyncPersist(false),
				sessionpostgres.WithSummarizer(sum),
				sessionpostgres.WithCascadeFullSessionSummary(false),
			)
			if err == nil {
				services.Memory, err = memorypostgres.NewService(memorypostgres.WithPostgresClientDSN(dsn), memorypostgres.WithTableName(prefix+"_memory"))
			}
		case "mysql":
			services.Session, err = sessionmysql.NewService(
				sessionmysql.WithMySQLClientDSN(dsn),
				sessionmysql.WithTablePrefix(prefix),
				sessionmysql.WithEnableAsyncPersist(false),
				sessionmysql.WithSummarizer(sum),
				sessionmysql.WithCascadeFullSessionSummary(false),
			)
			if err == nil {
				services.Memory, err = memorymysql.NewService(memorymysql.WithMySQLClientDSN(dsn), memorymysql.WithTableName(prefix+"_memory"))
			}
		case "clickhouse":
			services.Session, err = sessionclickhouse.NewService(
				sessionclickhouse.WithClickHouseDSN(dsn),
				sessionclickhouse.WithTablePrefix(prefix),
				sessionclickhouse.WithEnableAsyncPersist(false),
				sessionclickhouse.WithSummarizer(sum),
				sessionclickhouse.WithCascadeFullSessionSummary(false),
			)
		}
		if err == nil {
			err = ctx.Err()
		}
		return services, err
	}}
}
