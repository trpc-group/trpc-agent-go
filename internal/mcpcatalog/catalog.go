//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package mcpcatalog reads paginated MCP tool catalogs.
package mcpcatalog

import (
	"context"
	"errors"

	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

const maxCatalogPages = 1000

type toolLister interface {
	ListTools(context.Context, *mcp.ListToolsRequest) (*mcp.ListToolsResult, error)
}

// List returns all tools in server order, or an error without partial results.
func List(ctx context.Context, client toolLister) ([]mcp.Tool, error) {
	var tools []mcp.Tool
	err := walk(ctx, client, func(page []mcp.Tool) bool {
		tools = append(tools, page...)
		return true
	})
	if err != nil {
		return nil, err
	}
	return tools, nil
}

// Find returns the first tool with name, or nil if the catalog has no match.
func Find(ctx context.Context, client toolLister, name string) (*mcp.Tool, error) {
	var found *mcp.Tool
	err := walk(ctx, client, func(page []mcp.Tool) bool {
		for i := range page {
			if page[i].Name == name {
				found = &page[i]
				return false
			}
		}
		return true
	})
	return found, err
}

// walk starts from the first page on every call. MCP cursors belong to the
// current server session, so the caller can retry on a new session safely.
func walk(ctx context.Context, client toolLister, visit func([]mcp.Tool) bool) error {
	var request mcp.ListToolsRequest
	seen := make(map[mcp.Cursor]struct{})
	pages := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pages >= maxCatalogPages {
			return errors.New("MCP tool catalog exceeded the maximum page count")
		}
		pages++
		page, err := client.ListTools(ctx, &request)
		if err != nil {
			return err
		}
		if page == nil {
			return errors.New("missing tools/list result from MCP server")
		}
		if !visit(page.Tools) || page.NextCursor == "" {
			return nil
		}
		if _, repeated := seen[page.NextCursor]; repeated {
			return errors.New("repeated pagination cursor from MCP server")
		}
		seen[page.NextCursor] = struct{}{}
		request.Params.Cursor = page.NextCursor
	}
}
