//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package agent

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/internal/state/flush"
)

// WithStartupSessionSnapshot marks a tool call to use the parent's persisted
// session snapshot while the parent runner is still starting. Use this when
// the call must complete synchronously from inside Agent.Run, before the
// runner can consume the returned event channel. Events buffered only in the
// parent's returned event channel are not included until the runner activates.
func WithStartupSessionSnapshot(ctx context.Context) context.Context {
	return flush.WithStartupSessionSnapshot(ctx)
}
