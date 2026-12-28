//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

//go:build integration

package cubesandbox

import (
	"context"
	"crypto/tls"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
)

func TestIntegrationLiveCubeSandbox(t *testing.T) {
	if os.Getenv("CUBE_API_URL") == "" {
		t.Skip("CUBE_API_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	opts := []Option{
		WithSandboxTimeout(2 * time.Minute),
		WithWorkspacePersistence(WorkspacePersistencePerSession),
	}
	if os.Getenv("CUBE_INSECURE_TLS") == "1" {
		opts = append(opts, WithTLSConfig(&tls.Config{InsecureSkipVerify: true})) //nolint:gosec // test env self-signed cert
	}

	ce, err := NewWithContext(ctx, opts...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, ce.Close())
	}()

	t.Logf("created live sandbox: id=%s", ce.SandboxID())
	require.NotEmpty(t, ce.SandboxID())

	// 1. ExecuteCode via Jupyter code interpreter (wait for uvicorn/jupyter cold start).
	t.Run("ExecuteCode", func(t *testing.T) {
		var (
			res codeexecutor.CodeExecutionResult
			err error
		)
		for i := 0; i < 15; i++ {
			res, err = ce.ExecuteCode(ctx, codeexecutor.CodeExecutionInput{
				CodeBlocks: []codeexecutor.CodeBlock{
					{Language: "python", Code: "x = 21 * 2\nprint(f'answer={x}')\nx"},
				},
			})
			if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
				break
			}
			time.Sleep(1 * time.Second)
		}
		require.NoError(t, err)
		t.Logf("ExecuteCode output: %q", res.Output)
		assert.Contains(t, res.Output, "answer=42")
	})

	// 2. Workspace lifecycle + PutFiles + StageDirectory + RunProgram + Collect + Cleanup
	t.Run("WorkspaceAndProgram", func(t *testing.T) {
		ws, err := ce.CreateWorkspace(ctx, "live-int-test", codeexecutor.WorkspacePolicy{})
		require.NoError(t, err)
		t.Logf("created workspace: path=%s", ws.Path)
		defer func() {
			require.NoError(t, ce.Cleanup(ctx, ws))
		}()

		// PutFiles (including executable script)
		err = ce.PutFiles(ctx, ws, []codeexecutor.PutFile{
			{Path: "work/hello.txt", Content: []byte("hello cubesandbox\n"), Mode: 0o644},
			{Path: "work/run.sh", Content: []byte("#!/bin/sh\ncat work/hello.txt\n"), Mode: 0o755},
		})
		require.NoError(t, err)

		// StageDirectory via streaming WriteFrom
		hostDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "data.txt"), []byte("staged-from-host"), 0o644))
		err = ce.StageDirectory(ctx, ws, hostDir, "skills/demo", codeexecutor.StageOptions{ReadOnly: true})
		require.NoError(t, err)

		// RunProgram normal
		runRes, err := ce.RunProgram(ctx, ws, codeexecutor.RunProgramSpec{
			Cmd:  "/bin/sh",
			Args: []string{"-c", "./work/run.sh && cat skills/demo/data.txt && echo -n 'ok' > \"$OUTPUT_DIR/result.txt\""},
		})
		require.NoError(t, err)
		t.Logf("RunProgram stdout=%q stderr=%q exit=%d", runRes.Stdout, runRes.Stderr, runRes.ExitCode)
		assert.Equal(t, 0, runRes.ExitCode)
		assert.Contains(t, runRes.Stdout, "hello cubesandbox")
		assert.Contains(t, runRes.Stdout, "staged-from-host")

		// RunProgram with CleanEnv + Stdin
		cleanRes, err := ce.RunProgram(ctx, ws, codeexecutor.RunProgramSpec{
			Cmd:      "/bin/sh",
			Args:     []string{"-c", "echo \"MY_VAR=$MY_VAR\"; cat"},
			Env:      map[string]string{"MY_VAR": "clean_ok"},
			CleanEnv: true,
			Stdin:    "stdin-payload",
		})
		require.NoError(t, err)
		t.Logf("RunProgram(CleanEnv+Stdin) stdout=%q stderr=%q exit=%d", cleanRes.Stdout, cleanRes.Stderr, cleanRes.ExitCode)
		assert.Equal(t, 0, cleanRes.ExitCode)
		assert.Contains(t, cleanRes.Stdout, "MY_VAR=clean_ok")
		assert.Contains(t, cleanRes.Stdout, "stdin-payload")

		// Collect via envd Files.List + ReadStream
		files, err := ce.Collect(ctx, ws, []string{"$OUTPUT_DIR/*.txt"})
		require.NoError(t, err)
		require.Len(t, files, 1)
		assert.Equal(t, "out/result.txt", files[0].Name)
		assert.Equal(t, "ok", files[0].Content)
	})

	// 3. Interactive PTY via StartProgram
	t.Run("InteractivePTY", func(t *testing.T) {
		ws, err := ce.CreateWorkspace(ctx, "live-pty-test", codeexecutor.WorkspacePolicy{})
		require.NoError(t, err)
		defer func() {
			require.NoError(t, ce.Cleanup(ctx, ws))
		}()

		sess, err := ce.StartProgram(ctx, ws, codeexecutor.InteractiveProgramSpec{
			RunProgramSpec: codeexecutor.RunProgramSpec{
				Cmd:     "/bin/sh",
				Timeout: 30 * time.Second,
			},
			TTY: true,
		})
		require.NoError(t, err)
		defer func() {
			_ = sess.Close()
		}()

		time.Sleep(300 * time.Millisecond)
		t.Logf("PTY initial output before write: %q", sess.Log(nil, nil).Output)
		require.NoError(t, sess.Write("echo PTY_LIVE_OK; exit 0", true))
		require.Eventually(t, func() bool {
			log := sess.Log(nil, nil)
			return strings.Contains(log.Output, "PTY_LIVE_OK")
		}, 15*time.Second, 100*time.Millisecond)
		t.Logf("PTY output: %q", sess.Log(nil, nil).Output)
	})
}
