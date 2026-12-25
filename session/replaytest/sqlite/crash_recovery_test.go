//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package sqlite

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/session/replaytest"
)

const writerReady = "replaytest: writer at crash boundary"

func TestSQLiteMemoryWriterChild(t *testing.T) {
	args := flag.Args()
	if len(args) != 6 || args[0] != "memory-writer" {
		t.Skip("subprocess helper")
	}
	phase, path, app, user, text := args[1], args[2], args[3], args[4], args[5]
	ctx := context.Background()
	db, err := openDB(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := defaultBackendDependencies().newMemory(db)
	if err != nil {
		t.Fatal(err)
	}
	block := func() {
		fmt.Fprintln(os.Stdout, writerReady)
		_, _ = io.Copy(io.Discard, os.Stdin)
		panic("writer released without process termination")
	}
	if phase == "before-commit" {
		// openDB keeps one connection. Install the hook after schema creation,
		// so it runs on the actual AddMemory transaction.
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = conn.Raw(func(c any) error {
			c.(*sqlite3.SQLiteConn).RegisterCommitHook(func() int { block(); return 1 })
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.AddMemory(ctx, memory.UserKey{AppName: app, UserID: user}, text, nil); err != nil {
		t.Fatal(err)
	}
	if phase != "after-commit" {
		t.Fatal("write returned without entering commit hook")
	}
	block()
}

type crashingWriter struct {
	memory.Service
	t               *testing.T
	path, phase     string
	attempts        int
	postCrashCounts []int
}

// Observe the same read that the runner uses to decide whether to retry.
func (w *crashingWriter) ReadMemories(ctx context.Context, key memory.UserKey, limit int) ([]*memory.Entry, error) {
	entries, err := w.Service.ReadMemories(ctx, key, limit)
	if err == nil && w.attempts > 0 {
		w.postCrashCounts = append(w.postCrashCounts, len(entries))
	}
	return entries, err
}

func (w *crashingWriter) AddMemory(ctx context.Context, key memory.UserKey, text string, topics []string, opts ...memory.AddOption) error {
	w.attempts++
	if w.attempts != 1 {
		return w.Service.AddMemory(ctx, key, text, topics, opts...)
	}
	w.t.Helper()
	if len(topics) != 0 || len(opts) != 0 {
		w.t.Fatal("fixture expects plain memory")
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSQLiteMemoryWriterChild$", "--", "memory-writer", w.phase, w.path, key.AppName, key.UserID, text)
	in, err := cmd.StdinPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	if err = cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	reached := false
	scan := bufio.NewScanner(out)
	var logs bytes.Buffer
	for scan.Scan() {
		if scan.Text() == writerReady {
			reached = true
			break
		}
		fmt.Fprintln(&logs, scan.Text())
	}
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	var died *exec.ExitError
	if !reached || killErr != nil || !errors.As(waitErr, &died) || ctx.Err() != nil {
		w.t.Fatalf("phase=%s ready=%t kill=%v wait=%v ctx=%v output=%s %s", w.phase, reached, killErr, waitErr, ctx.Err(), logs.String(), diagnostics.String())
	}
	return errors.New("writer terminated before acknowledgement")
}

func TestSQLiteRecoveryAcrossWriterProcessDeath(t *testing.T) {
	for _, phase := range []string{"before-commit", "after-commit"} {
		for _, mode := range []replaytest.RecoveryMode{replaytest.RecoveryVerify, replaytest.RecoveryRetryIdempotent} {
			t.Run(phase+"/"+string(mode), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				deps := defaultBackendDependencies()
				newMemory := deps.newMemory
				var writer *crashingWriter
				deps.newMemory = func(db *sql.DB) (memory.Service, error) {
					var path string
					if err := db.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
						return nil, err
					}
					svc, err := newMemory(db)
					if err != nil {
						return svc, err
					}
					writer = &crashingWriter{Service: svc, t: t, path: path, phase: phase}
					return writer, nil
				}
				const text = "durable memory"
				replayCase := replaytest.Case{
					Name: "writer-crash", Requires: []replaytest.Capability{replaytest.CapabilitySession, replaytest.CapabilityMemory},
					ExpectedMemoryTexts: []string{text},
					Steps:               []replaytest.Step{{Name: "write", Kind: replaytest.StepAddMemory, Recovery: mode, Memory: &replaytest.MemoryInput{Memory: text}}},
				}
				_, err := replaytest.Replay(ctx, replayCase, newBackend(t.TempDir(), deps))
				if writer == nil {
					t.Fatalf("writer initialization failed: %v", err)
				}
				wantCalls := 1
				if phase == "before-commit" && mode == replaytest.RecoveryVerify {
					if !errors.Is(err, replaytest.ErrUncertainCommit) {
						t.Fatalf("expected uncertain commit, got %v", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					if phase == "before-commit" {
						wantCalls = 2
					}
				}
				wantRead := 1
				if phase == "before-commit" {
					wantRead = 0
				}
				if len(writer.postCrashCounts) == 0 || writer.postCrashCounts[0] != wantRead {
					t.Fatalf("first recovery read should see %d entries, got %v", wantRead, writer.postCrashCounts)
				}
				if writer.attempts != wantCalls {
					t.Fatalf("write attempts=%d, want %d", writer.attempts, wantCalls)
				}
			})
		}
	}
}
