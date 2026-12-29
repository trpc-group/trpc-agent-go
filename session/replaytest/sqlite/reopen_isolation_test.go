//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestSharedDatabaseIsolationAfterReopen(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	for _, phase := range []string{"write", "reopen"} {
		if !t.Run(phase, func(t *testing.T) {
			deps := defaultBackendDependencies()
			sdb, err := openDB(ctx, filepath.Join(root, "session.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := sdb.Close(); err != nil {
					t.Error(err)
				}
			})
			sessions, err := deps.newSession(sdb)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := sessions.Close(); err != nil {
					t.Error(err)
				}
			})
			mdb, err := openDB(ctx, filepath.Join(root, "memory.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := mdb.Close(); err != nil {
					t.Error(err)
				}
			})
			memories, err := deps.newMemory(mdb)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := memories.Close(); err != nil {
					t.Error(err)
				}
			})
			for _, user := range []string{"alice", "bob"} {
				key := session.Key{AppName: "shared-app", UserID: user, SessionID: "shared-id"}
				owner := memory.UserKey{AppName: key.AppName, UserID: user}
				fact := "contract " + user
				if phase == "write" {
					if _, err := sessions.CreateSession(ctx, key, session.StateMap{"owner": []byte(user)}); err != nil {
						t.Fatal(err)
					}
					if err := memories.AddMemory(ctx, owner, fact, []string{"contract"}); err != nil {
						t.Fatal(err)
					}
					continue
				}
				sess, err := sessions.GetSession(ctx, key)
				if err != nil || sess == nil {
					t.Fatalf("reload %s: session=%v err=%v", user, sess, err)
				}
				got, ok := sess.GetState("owner")
				if !ok || string(got) != user || sess.UserID != user {
					t.Fatalf("wrong session for %s: %q", user, got)
				}
				listed, err := memories.ReadMemories(ctx, owner, 0)
				if err != nil {
					t.Fatal(err)
				}
				found, err := memories.SearchMemories(ctx, owner, "contract")
				if err != nil {
					t.Fatal(err)
				}
				for op, entries := range map[string][]*memory.Entry{"list": listed, "search": found} {
					if len(entries) != 1 || entries[0] == nil || entries[0].UserID != user || entries[0].Memory == nil || entries[0].Memory.Memory != fact {
						t.Errorf("%s returned incorrect records for %s: %+v", op, user, entries)
					}
				}
			}
		}) {
			return
		}
	}
}
