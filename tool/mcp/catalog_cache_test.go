//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

func TestToolCatalogCacheRejectsSupersededRefreshes(t *testing.T) {
	var cache toolCatalogCache
	first := cache.beginRefresh()
	cache.invalidate()
	cache.store("scope", first, []mcp.Tool{{Name: "obsolete"}})
	_, ok := cache.lookup("scope", time.Minute, true)
	require.False(t, ok)

	older := cache.beginRefresh()
	newer := cache.beginRefresh()
	cache.store("scope", newer, []mcp.Tool{{Name: "newer"}})
	cache.store("scope", older, []mcp.Tool{{Name: "older"}})
	tools, ok := cache.lookup("scope", time.Minute, false)
	require.True(t, ok)
	require.Equal(t, "newer", tools[0].Name)
	cache.snapshot.savedAt = time.Now().Add(-2 * time.Minute)
	_, ok = cache.lookup("scope", time.Minute, true)
	require.False(t, ok)
	cache.store("scope", cache.beginRefresh(), nil)
	tools, ok = cache.lookup("scope", time.Minute, false)
	require.True(t, ok)
	require.NotNil(t, tools)
	require.Empty(t, tools)
}

type testCatalogScopeKey struct{}
type testCatalogFilterKey struct{}

func TestToolSetCatalogNotification(t *testing.T) {
	server := newCatalogHTTPFixture(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	set := NewMCPToolSet(ConnectionConfig{ServerURL: server.URL, Transport: "streamable"},
		WithToolCatalogCache(time.Minute, func(context.Context) string { return "service" }),
		WithMCPOptions(mcp.WithClientGetSSEEnabled(true)),
		WithToolFilterFunc(func(ctx context.Context, candidate tool.Tool) bool {
			return ctx.Value(testCatalogFilterKey{}) != candidate.Declaration().Name
		}),
	)
	defer set.Close()
	require.NoError(t, set.Init(ctx))
	require.Equal(t, []string{"before", "extra"}, cachedToolNames(set.Tools(ctx)))
	filtered := context.WithValue(ctx, testCatalogFilterKey{}, "extra")
	require.Equal(t, []string{"before"}, cachedToolNames(set.Tools(filtered)))
	require.EqualValues(t, 2, server.lists.Load())

	close(server.changed)
	cache := set.sessionManager.catalog
	require.NotNil(t, cache)
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.version.notification > 0
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 2, server.lists.Load(), "the notification should only invalidate the cache")
	require.Equal(t, []string{"after", "extra"}, cachedToolNames(set.Tools(ctx)))
	require.Equal(t, []string{"after", "extra"}, cachedToolNames(set.Tools(ctx)))
	require.EqualValues(t, 4, server.lists.Load())
}

func TestToolSetCatalogScopeAndFailure(t *testing.T) {
	server := newCatalogHTTPFixture(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	scope := func(ctx context.Context) string {
		key, _ := ctx.Value(testCatalogScopeKey{}).(string)
		return key
	}
	set := NewMCPToolSet(ConnectionConfig{ServerURL: server.URL, Transport: "streamable"},
		WithToolCatalogCache(time.Minute, scope),
		WithSessionReconnect(1),
		WithMCPOptions(
			mcp.WithClientGetSSEEnabled(false),
			mcp.WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
				req.Header.Set("X-Catalog-Scope", scope(ctx))
				return nil
			}),
		),
	)
	defer set.Close()
	scopeA := context.WithValue(ctx, testCatalogScopeKey{}, "scope_a")
	scopeB := context.WithValue(ctx, testCatalogScopeKey{}, "scope_b")
	require.NoError(t, set.Init(scopeA))
	require.Equal(t, []string{"scope_a", "extra"}, cachedToolNames(set.Tools(scopeA)))
	server.status.Store(http.StatusForbidden)
	require.Empty(t, set.Tools(scopeB))
	require.Empty(t, set.Tools(ctx))
	require.Equal(t, []string{"scope_a", "extra"}, cachedToolNames(set.Tools(scopeA)))
	require.EqualValues(t, 4, server.lists.Load(), "unrelated failures should preserve the cached catalog")
	server.status.Store(http.StatusOK)
	require.Equal(t, []string{"scope_b", "extra"}, cachedToolNames(set.Tools(scopeB)))
	require.EqualValues(t, 6, server.lists.Load())

	set.sessionManager.catalog.invalidate()
	server.status.Store(http.StatusServiceUnavailable)
	server.failSecondPage.Store(true)
	require.Equal(t, []string{"scope_b", "extra"}, cachedToolNames(set.Tools(scopeB)))
	require.Empty(t, set.Tools(scopeA))
	require.Empty(t, set.Tools(ctx))
	require.Error(t, set.Init(scopeB))
	canceled, stop := context.WithCancel(scopeB)
	stop()
	require.Empty(t, set.Tools(canceled))

	server.failSecondPage.Store(false)
	server.status.Store(http.StatusForbidden)
	require.Empty(t, set.Tools(scopeB))
	server.status.Store(http.StatusServiceUnavailable)
	require.Empty(t, set.Tools(scopeB), "an authorization failure discards the old snapshot")

	server.status.Store(http.StatusOK)
	require.Equal(t, []string{"scope_b", "extra"}, cachedToolNames(set.Tools(scopeB)))
	set.sessionManager.catalog.invalidate()
	server.status.Store(http.StatusNotFound)
	require.Empty(t, set.Tools(scopeB))
	require.EqualValues(t, 2, server.sessions.Load(), "expected a renewed session without the old snapshot")
	server.status.Store(http.StatusOK)
	require.Equal(t, []string{"scope_b", "extra"}, cachedToolNames(set.Tools(scopeB)))
}

func TestToolSetCatalogDiscardsExpiredSessionWithoutReconnect(t *testing.T) {
	server := newCatalogHTTPFixture(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	set := NewMCPToolSet(ConnectionConfig{ServerURL: server.URL, Transport: "streamable"},
		WithToolCatalogCache(time.Minute, func(ctx context.Context) string {
			key, _ := ctx.Value(testCatalogScopeKey{}).(string)
			return key
		}),
		WithMCPOptions(mcp.WithClientGetSSEEnabled(false)),
	)
	defer set.Close()
	scopeA := context.WithValue(ctx, testCatalogScopeKey{}, "scope_a")
	scopeB := context.WithValue(ctx, testCatalogScopeKey{}, "scope_b")
	require.NoError(t, set.Init(scopeA))
	require.Equal(t, []string{"before", "extra"}, cachedToolNames(set.Tools(scopeA)))

	server.status.Store(http.StatusNotFound)
	require.Empty(t, set.Tools(scopeB))
	server.status.Store(http.StatusServiceUnavailable)
	require.Empty(t, set.Tools(scopeA))
	require.EqualValues(t, 1, server.sessions.Load())
}

func TestToolSetCatalogKeepsNewerSnapshotAfterDelayedFailure(t *testing.T) {
	type delayedKey struct{}
	server := newCatalogHTTPFixture(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	started := make(chan struct{})
	release := make(chan struct{})
	set := NewMCPToolSet(ConnectionConfig{ServerURL: server.URL, Transport: "streamable"},
		WithToolCatalogCache(time.Minute, func(context.Context) string { return "service" }),
		WithMCPOptions(
			mcp.WithClientGetSSEEnabled(false),
			mcp.WithHTTPBeforeRequest(func(ctx context.Context, _ *http.Request) error {
				if ctx.Value(delayedKey{}) == nil {
					return nil
				}
				close(started)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}),
		),
	)
	defer set.Close()
	defer cancel() // Release the HTTP hook before Close waits for the reader.
	require.NoError(t, set.Init(ctx))
	olderDone := make(chan error, 1)
	go func() { olderDone <- set.Init(context.WithValue(ctx, delayedKey{}, true)) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the older refresh did not start")
	}

	close(server.changed)
	require.NoError(t, set.Init(ctx))
	server.status.Store(http.StatusForbidden)
	close(release)
	select {
	case err := <-olderDone:
		require.ErrorContains(t, err, "status code 403")
	case <-ctx.Done():
		t.Fatal("the older refresh did not finish")
	}

	require.Equal(t, []string{"after", "extra"}, cachedToolNames(set.Tools(ctx)))
	require.EqualValues(t, 5, server.lists.Load())
}

func TestToolSetCatalogRequiresServerCapability(t *testing.T) {
	server := newCatalogHTTPFixture(t, false)
	set := NewMCPToolSet(ConnectionConfig{ServerURL: server.URL, Transport: "streamable"},
		WithToolCatalogCache(time.Minute, func(context.Context) string { return "service" }),
		WithMCPOptions(mcp.WithClientGetSSEEnabled(false)),
	)
	defer set.Close()
	ctx := context.Background()
	require.NoError(t, set.Init(ctx))
	require.Equal(t, []string{"before", "extra"}, cachedToolNames(set.Tools(ctx)))
	require.EqualValues(t, 4, server.lists.Load())
}

func cachedToolNames(tools []tool.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, candidate := range tools {
		names = append(names, candidate.Declaration().Name)
	}
	return names
}

type catalogHTTPFixture struct {
	*httptest.Server
	changed        chan struct{}
	lists          atomic.Int32
	sessions       atomic.Int32
	status         atomic.Int32
	failSecondPage atomic.Bool
	listChanged    bool
}

func newCatalogHTTPFixture(t *testing.T, listChanged bool) *catalogHTTPFixture {
	t.Helper()
	fixture := &catalogHTTPFixture{changed: make(chan struct{}), listChanged: listChanged}
	fixture.status.Store(http.StatusOK)
	fixture.Server = httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(fixture.Close)
	return fixture
}

func (f *catalogHTTPFixture) serve(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": ready\n\n")
		flusher := w.(http.Flusher)
		flusher.Flush()
		select {
		case <-f.changed:
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
			flusher.Flush()
			<-r.Context().Done()
		case <-r.Context().Done():
		}
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
	case http.MethodPost:
		f.serveRPC(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *catalogHTTPFixture) serveRPC(w http.ResponseWriter, r *http.Request) {
	var rpc struct {
		ID     json.RawMessage
		Method string
		Params struct{ Cursor string }
	}
	if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(rpc.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch rpc.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", fmt.Sprintf("catalog-%d", f.sessions.Add(1)))
		result = map[string]any{
			"protocolVersion": "2025-03-26",
			"serverInfo":      map[string]string{"name": "catalog-test", "version": "1"},
			"capabilities":    map[string]any{"tools": map[string]bool{"listChanged": f.listChanged}},
		}
	case "tools/list":
		f.lists.Add(1)
		if status := f.status.Load(); status != http.StatusOK && (!f.failSecondPage.Load() || rpc.Params.Cursor == "next") {
			w.WriteHeader(int(status))
			return
		}
		if rpc.Params.Cursor == "next" {
			result = map[string]any{"tools": []*mcp.Tool{mcp.NewTool("extra")}}
			break
		}
		name := r.Header.Get("X-Catalog-Scope")
		if name == "" {
			select {
			case <-f.changed:
				name = "after"
			default:
				name = "before"
			}
		}
		result = map[string]any{"tools": []*mcp.Tool{mcp.NewTool(name)}, "nextCursor": "next"}
	default:
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
}
