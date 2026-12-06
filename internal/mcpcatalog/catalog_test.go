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

	"github.com/stretchr/testify/require"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

type listPageFunc func(context.Context, *mcp.ListToolsRequest) (*mcp.ListToolsResult, error)

func (f listPageFunc) ListTools(ctx context.Context, req *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
	return f(ctx, req)
}

func TestListPreservesServerOrderAcrossEmptyPage(t *testing.T) {
	pages := map[mcp.Cursor]*mcp.ListToolsResult{
		"": {
			PaginatedResult: mcp.PaginatedResult{NextCursor: "opaque/+="},
			Tools:           []mcp.Tool{{Name: "zebra"}},
		},
		"opaque/+=": {PaginatedResult: mcp.PaginatedResult{NextCursor: "last"}},
		"last":      {Tools: []mcp.Tool{{Name: "alpha"}, {Name: "middle"}}},
	}
	var cursors []mcp.Cursor
	client := listPageFunc(func(_ context.Context, req *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
		cursor := req.Params.Cursor
		cursors = append(cursors, cursor)
		page, ok := pages[cursor]
		require.True(t, ok, "unexpected cursor %q", cursor)
		return page, nil
	})

	tools, err := List(context.Background(), client)
	require.NoError(t, err)
	require.Equal(t, []mcp.Tool{{Name: "zebra"}, {Name: "alpha"}, {Name: "middle"}}, tools)
	require.Equal(t, []mcp.Cursor{"", "opaque/+=", "last"}, cursors)
}

func TestListDiscardsPartialCatalog(t *testing.T) {
	pageError := errors.New("page unavailable")
	for _, tc := range []struct {
		name string
		page *mcp.ListToolsResult
		err  error
		want string
	}{
		{name: "connector failure", err: pageError, want: "page unavailable"},
		{name: "missing result", want: "missing tools/list result"},
		{
			name: "repeated cursor",
			page: &mcp.ListToolsResult{PaginatedResult: mcp.PaginatedResult{NextCursor: "second"}},
			want: "repeated pagination cursor",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cursors []mcp.Cursor
			client := listPageFunc(func(_ context.Context, req *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
				cursors = append(cursors, req.Params.Cursor)
				switch req.Params.Cursor {
				case "":
					return &mcp.ListToolsResult{
						PaginatedResult: mcp.PaginatedResult{NextCursor: "second"},
						Tools:           []mcp.Tool{{Name: "partial"}},
					}, nil
				case "second":
					require.Len(t, cursors, 2, "the cursor must not be requested again")
					return tc.page, tc.err
				default:
					t.Fatalf("unexpected cursor %q", req.Params.Cursor)
					return nil, nil
				}
			})

			tools, err := List(context.Background(), client)
			require.ErrorContains(t, err, tc.want)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			}
			require.Nil(t, tools)
			require.Equal(t, []mcp.Cursor{"", "second"}, cursors)
		})
	}
}

func TestFindStopsAtFirstMatch(t *testing.T) {
	want := mcp.Tool{Name: "lookup", Description: "first match"}
	client := listPageFunc(func(_ context.Context, req *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
		switch req.Params.Cursor {
		case "":
			return &mcp.ListToolsResult{
				PaginatedResult: mcp.PaginatedResult{NextCursor: "second"},
				Tools:           []mcp.Tool{{Name: "list"}},
			}, nil
		case "second":
			return &mcp.ListToolsResult{
				PaginatedResult: mcp.PaginatedResult{NextCursor: "unused"},
				Tools:           []mcp.Tool{want, {Name: "lookup", Description: "second match"}},
			}, nil
		default:
			t.Fatalf("requested page %q after finding the tool", req.Params.Cursor)
			return nil, nil
		}
	})

	got, err := Find(context.Background(), client, "lookup")
	require.NoError(t, err)
	require.Equal(t, &want, got)
}

func TestFindReturnsNoMatch(t *testing.T) {
	client := listPageFunc(func(_ context.Context, req *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
		require.Empty(t, req.Params.Cursor)
		return &mcp.ListToolsResult{Tools: []mcp.Tool{{Name: "lookup"}}}, nil
	})

	got, err := Find(context.Background(), client, "missing")
	require.NoError(t, err)
	require.Nil(t, got)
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
