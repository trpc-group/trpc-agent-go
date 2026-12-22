//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

// TestMain also serves as the STDIO child so setup can run without go run or
// external servers.
func TestMain(m *testing.M) {
	if os.Getenv("MCPTOOL_TEST_STDIO") != "1" {
		os.Exit(m.Run())
	}
	if err := os.WriteFile(os.Getenv("MCPTOOL_TEST_PID"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		os.Exit(1)
	}
	server := tmcp.NewStdioServer("setup-test", "1", tmcp.WithStdioServerLogger(zap.NewNop().Sugar()))
	if err := server.Start(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

type setupRequestHandler func(context.Context, *http.Client, *http.Request) (*http.Response, error)

func (h setupRequestHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	return h(ctx, client, req)
}

func TestSetupToolSetCleanup(t *testing.T) {
	for _, failAt := range []string{"streamable initialize", "streamable tools/list", "SSE initialize", "success"} {
		t.Run(failAt, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("the STDIO test child requires an executable symlink and Unix process signals")
			}
			binDir := t.TempDir()
			executable, err := os.Executable()
			require.NoError(t, err)
			require.NoError(t, os.Symlink(executable, filepath.Join(binDir, "go")))
			pidFile := filepath.Join(binDir, "stdio.pid")
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MCPTOOL_TEST_STDIO", "1")
			t.Setenv("MCPTOOL_TEST_PID", pidFile)
			var process *os.Process
			t.Cleanup(func() {
				// A regression must not leave the test child running.
				if process != nil {
					_ = process.Kill()
					_ = process.Release()
				}
			})

			streamable := tmcp.NewServer("setup-test", "1", tmcp.WithPostSSEEnabled(false), tmcp.WithGetSSEEnabled(false))
			remote := httptest.NewServer(streamable.HTTPHandler())
			t.Cleanup(remote.Close)
			sse := httptest.NewServer(tmcp.NewSSEServer("setup-test", "1"))
			t.Cleanup(sse.Close)
			deleted := 0
			original := tmcp.NewHTTPReqHandler
			t.Cleanup(func() { tmcp.NewHTTPReqHandler = original })
			tmcp.NewHTTPReqHandler = func(string, ...tmcp.HTTPReqHandlerOption) tmcp.HTTPReqHandler {
				// Capture the child while it is alive, before a later Init can fail.
				if process == nil {
					pidBytes, err := os.ReadFile(pidFile)
					require.NoError(t, err)
					pid, err := strconv.Atoi(string(pidBytes))
					require.NoError(t, err)
					process, err = os.FindProcess(pid)
					require.NoError(t, err)
				}
				return setupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
					isStreamable := req.URL.Host == "localhost:3000"
					method := tmcp.RPCMethodFromContext(ctx)
					if (isStreamable && failAt == "streamable initialize" && method == "initialize") ||
						(isStreamable && failAt == "streamable tools/list" && method == "tools/list") ||
						(!isStreamable && failAt == "SSE initialize") {
						return nil, context.Canceled
					}
					if isStreamable {
						req.URL.Host = strings.TrimPrefix(remote.URL, "http://")
						if req.Method == http.MethodDelete {
							deleted++
						}
					} else {
						req.URL.Host = strings.TrimPrefix(sse.URL, "http://")
					}
					return client.Do(req.WithContext(ctx))
				})
			}

			chat := &multiTurnChat{modelName: "test-model"}
			t.Cleanup(func() {
				if chat.runner != nil {
					_ = chat.runner.Close()
				}
				for _, ts := range chat.mcpToolSet {
					_ = ts.Close()
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = chat.setup(ctx)
			require.NotNil(t, process, "STDIO must initialize before HTTP setup begins")
			if failAt == "success" {
				require.NoError(t, err)
				require.Len(t, chat.mcpToolSet, 3)
				require.Zero(t, deleted, "successful setup must transfer ownership without closing toolsets")
				require.NoError(t, process.Signal(syscall.Signal(0)), "successful setup must leave the STDIO child running")
				require.NoError(t, chat.runner.Close())
				for _, ts := range chat.mcpToolSet {
					require.NoError(t, ts.Close())
				}
			} else {
				require.ErrorIs(t, err, context.Canceled)
				transport := "Streamable"
				if failAt == "SSE initialize" {
					transport = "SSE"
				}
				require.Contains(t, err.Error(), fmt.Sprintf("failed to initialize %s MCP toolset", transport))
				require.Empty(t, chat.mcpToolSet, "failed setup must not transfer ownership")
				require.Nil(t, chat.runner)
			}
			wantDeletes := 1
			if failAt == "streamable initialize" {
				wantDeletes = 0
			}
			require.Equal(t, wantDeletes, deleted, "established streamable sessions must be terminated exactly once")
			require.ErrorIs(t, process.Signal(syscall.Signal(0)), os.ErrProcessDone, "the STDIO child must exit during cleanup")
		})
	}
}
