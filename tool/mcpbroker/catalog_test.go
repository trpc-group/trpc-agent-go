//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcpbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcpcfg "trpc.group/trpc-go/trpc-agent-go/tool/mcp"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

func TestCatalogHeaderInjectionFailureStopsBeforeConnecting(t *testing.T) {
	server := startBrokerHTTPServer(t)
	t.Cleanup(server.Close)
	injectionErr := errors.New("credentials unavailable")
	for _, phase := range []string{PhaseListTools, PhaseInspectTools} {
		t.Run(phase, func(t *testing.T) {
			broker := New(WithAllowAdHocHTTP(true), WithHTTPHeaderInjector(
				func(_ context.Context, req *HeaderInjectRequest) (map[string]string, error) {
					require.Equal(t, phase, req.Phase)
					return nil, injectionErr
				},
			))
			ctx := context.Background()
			if phase == PhaseListTools {
				_, err := broker.listTools(ctx, listToolsInput{Selector: server.URL})
				require.ErrorIs(t, err, injectionErr)
			} else {
				_, err := broker.inspectTools(ctx, inspectToolsInput{Selector: server.URL, Tools: []string{"echo"}})
				require.ErrorIs(t, err, injectionErr)
			}
			require.Zero(t, server.MethodCount("initialize"))
		})
	}
}

func TestPaginatedCatalogAcrossToolSetAndBroker(t *testing.T) {
	var lastPageReads atomic.Int32
	var toolCalls atomic.Int32
	server := newCatalogHTTPServer(t, func(_, cursor string) (catalogPage, bool) {
		switch cursor {
		case "":
			return catalogPage{names: []string{"zebra"}, next: "opaque/empty+="}, true
		case "opaque/empty+=":
			return catalogPage{next: "lookup:alpha"}, true
		case "lookup:alpha":
			return catalogPage{names: []string{"alpha"}, next: "last"}, true
		case "last":
			lastPageReads.Add(1)
			return catalogPage{names: []string{"middle"}}, true
		default:
			return catalogPage{}, false
		}
	}, &toolCalls)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	toolSet := newCatalogToolSet(t, server.URL)
	require.NoError(t, toolSet.Init(ctx))
	require.Equal(t, []string{"zebra", "alpha", "middle"}, catalogToolNames(toolSet.Tools(ctx)))

	broker := newCatalogBroker(server.URL)
	listed, err := broker.listTools(ctx, listToolsInput{Selector: "catalog"})
	require.NoError(t, err)
	require.Len(t, listed.Tools, 3)
	require.Equal(t, "catalog.alpha", listed.Tools[0].Selector)
	require.Equal(t, "catalog.middle", listed.Tools[1].Selector)
	require.Equal(t, "catalog.zebra", listed.Tools[2].Selector)

	inspected, err := broker.inspectTools(ctx, inspectToolsInput{
		Selector: "catalog",
		Tools:    []string{"middle", "alpha"},
	})
	require.NoError(t, err)
	require.Len(t, inspected.Tools, 2)
	require.Equal(t, "middle", inspected.Tools[0].Name)
	require.Equal(t, "alpha", inspected.Tools[1].Name)
	require.Equal(t, []any{"id"}, inspected.Tools[1].InputSchema["required"])

	readsBeforeCall := lastPageReads.Load()
	_, err = broker.callTool(ctx, callToolInput{Selector: "catalog.alpha", Arguments: map[string]any{}})
	require.ErrorContains(t, err, "missing required arguments for MCP tool \"alpha\": id")
	require.Zero(t, toolCalls.Load())
	result, err := broker.callTool(ctx, callToolInput{
		Selector: "catalog.alpha", Arguments: map[string]any{"id": "record-1"},
	})
	require.NoError(t, err)
	require.Equal(t, []any{tmcp.NewTextContent("ok")}, result.Content)
	require.EqualValues(t, 1, toolCalls.Load())
	require.Equal(t, readsBeforeCall, lastPageReads.Load(), "validation should stop at the page containing the target")
}

func TestPaginatedCatalogKeepsLastCompleteSnapshotOnPageFailure(t *testing.T) {
	var failSecondPage atomic.Bool
	var failedPageReads atomic.Int32
	server := newCatalogHTTPServer(t, func(_, cursor string) (catalogPage, bool) {
		switch cursor {
		case "":
			return catalogPage{names: []string{"zebra"}, next: "next"}, true
		case "next":
			if failSecondPage.Load() {
				failedPageReads.Add(1)
				return catalogPage{}, false
			}
			return catalogPage{names: []string{"alpha"}}, true
		default:
			return catalogPage{}, false
		}
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	toolSet := newCatalogToolSet(t, server.URL)
	require.NoError(t, toolSet.Init(ctx))
	failSecondPage.Store(true)
	require.Equal(t, []string{"zebra", "alpha"}, catalogToolNames(toolSet.Tools(ctx)))
	require.Positive(t, failedPageReads.Load(), "refresh should attempt to read the second page")

	broker := newCatalogBroker(server.URL)
	readsBeforeCall := failedPageReads.Load()
	result, err := broker.callTool(ctx, callToolInput{
		Selector: "catalog.zebra", Arguments: map[string]any{"id": "record-1"},
	})
	require.NoError(t, err)
	require.Equal(t, []any{tmcp.NewTextContent("ok")}, result.Content)
	require.Equal(t, readsBeforeCall, failedPageReads.Load(), "validation should stop at the page containing zebra")

	listed, err := broker.listTools(ctx, listToolsInput{Selector: "catalog"})
	require.ErrorContains(t, err, "list MCP tools")
	require.Empty(t, listed.Tools)
	_, err = broker.callTool(ctx, callToolInput{Selector: "catalog.alpha", Arguments: map[string]any{"id": "record-1"}})
	require.ErrorContains(t, err, "list MCP tools for validation")
	require.ErrorContains(t, err, "catalog page unavailable")
}

func TestPaginatedCatalogRejectsCursorCycle(t *testing.T) {
	var requests atomic.Int32
	server := newCatalogHTTPServer(t, func(_, cursor string) (catalogPage, bool) {
		requests.Add(1)
		switch cursor {
		case "", "b":
			return catalogPage{next: "a"}, true
		case "a":
			return catalogPage{next: "b"}, true
		default:
			return catalogPage{}, false
		}
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := newCatalogBroker(server.URL).listTools(ctx, listToolsInput{Selector: "catalog"})
	require.ErrorContains(t, err, "repeated pagination cursor")
	require.EqualValues(t, 3, requests.Load())
}

func TestPaginatedCatalogRestartsAfterSessionExpiry(t *testing.T) {
	server := newCatalogHTTPServer(t, func(session, cursor string) (catalogPage, bool) {
		switch {
		case session == "session-1" && cursor == "":
			return catalogPage{names: []string{"stale"}, next: "old-cursor"}, true
		case session == "session-1" && cursor == "old-cursor":
			return catalogPage{status: http.StatusNotFound}, true
		case session == "session-2" && cursor == "":
			return catalogPage{names: []string{"current"}, next: "new-cursor"}, true
		case session == "session-2" && cursor == "new-cursor":
			return catalogPage{names: []string{"later"}}, true
		default:
			return catalogPage{}, false
		}
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	toolSet := newCatalogToolSet(t, server.URL, mcpcfg.WithSessionReconnect(1))
	require.NoError(t, toolSet.Init(ctx))
	require.Equal(t, []string{"current", "later"}, catalogToolNames(toolSet.Tools(ctx)))
}

type catalogPage struct {
	names  []string
	next   string
	status int
}

func newCatalogBroker(endpoint string) *Broker {
	return New(WithServers(map[string]mcpcfg.ConnectionConfig{
		"catalog": {ServerURL: endpoint, Transport: "streamable_http"},
	}))
}

func newCatalogToolSet(t *testing.T, endpoint string, opts ...mcpcfg.ToolSetOption) *mcpcfg.ToolSet {
	t.Helper()
	opts = append([]mcpcfg.ToolSetOption{mcpcfg.WithMCPOptions(tmcp.WithClientGetSSEEnabled(false))}, opts...)
	toolSet := mcpcfg.NewMCPToolSet(
		mcpcfg.ConnectionConfig{ServerURL: endpoint, Transport: "streamable"},
		opts...,
	)
	t.Cleanup(func() { require.NoError(t, toolSet.Close()) })
	return toolSet
}

func catalogToolNames(tools []tool.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, item := range tools {
		names = append(names, item.Declaration().Name)
	}
	return names
}

func newCatalogHTTPServer(t *testing.T, pageFor func(string, string) (catalogPage, bool), calls *atomic.Int32) *httptest.Server {
	t.Helper()
	var sessions atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		response := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "session-"+strconv.Itoa(int(sessions.Add(1))))
			response["result"] = map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]string{"name": "catalog-test", "version": "1.0.0"},
				"capabilities":    map[string]any{"tools": map[string]any{}},
			}
		case "tools/list":
			page, ok := pageFor(r.Header.Get("Mcp-Session-Id"), request.Params.Cursor)
			if !ok {
				response["error"] = map[string]any{"code": -32603, "message": "catalog page unavailable"}
				break
			}
			if page.status != 0 {
				http.Error(w, "Session not found or expired", page.status)
				return
			}
			tools := make([]*tmcp.Tool, 0, len(page.names))
			for _, name := range page.names {
				tools = append(tools, tmcp.NewTool(name, tmcp.WithString("id", tmcp.Required())))
			}
			response["result"] = map[string]any{"tools": tools, "nextCursor": page.next}
		case "tools/call":
			if calls != nil {
				calls.Add(1)
			}
			response["result"] = tmcp.NewTextResult("ok")
		default:
			response["error"] = map[string]any{"code": -32601, "message": "method not found"}
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(server.Close)
	return server
}
