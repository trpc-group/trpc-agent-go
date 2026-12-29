//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package messageprojection

import (
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/event"
)

// Branch filter modes shared by request construction and summary projection.
const (
	BranchFilterModePrefix  = "prefix"
	BranchFilterModeSubtree = "subtree"
	BranchFilterModeAll     = "all"
	BranchFilterModeExact   = "exact"
)

// MatchesBranch reports whether the request's branch policy includes e,
// before timeline filtering, tool compaction or other message processing.
func MatchesBranch(e *event.Event, mode, filter string) bool {
	switch mode {
	case BranchFilterModeExact:
		return e.FilterKey == filter
	case BranchFilterModePrefix:
		return e.Filter(filter)
	case BranchFilterModeSubtree:
		return filter == "" || e.FilterKey == "" || e.FilterKey == filter ||
			strings.HasPrefix(e.FilterKey, filter+event.FilterKeyDelimiter)
	default:
		return true
	}
}
