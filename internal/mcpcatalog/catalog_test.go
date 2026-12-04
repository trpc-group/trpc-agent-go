//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcpcatalog

import (
	"context"
	"errors"
	"testing"

	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

type listPageFunc func(context.Context, *mcp.ListToolsRequest) (*mcp.ListToolsResult, error)

func (f listPageFunc) ListTools(ctx context.Context, req *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
	return f(ctx, req)
}

func TestListCancellationBetweenPages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := listPageFunc(func(_ context.Context, req *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
		if req.Params.Cursor != "" {
			t.Fatalf("requested another page after cancellation: %q", req.Params.Cursor)
		}
		cancel()
		return &mcp.ListToolsResult{
			PaginatedResult: mcp.PaginatedResult{NextCursor: "second"},
			Tools:           []mcp.Tool{{Name: "first"}},
		}, nil
	})
	tools, err := List(ctx, client)
	if tools != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("List returned tools %v and error %v after cancellation", tools, err)
	}
}
