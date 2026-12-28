//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package callbackctx

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRebinderLifecycle(t *testing.T) {
	require.Nil(t, Rebinder(nil))
	require.Nil(t, ClearRebinder(nil))
	require.Nil(t, WithRebinder(nil, func(ctx context.Context) context.Context { return ctx }))

	base := context.Background()
	require.Nil(t, Rebinder(base))
	require.Equal(t, base, WithRebinder(base, nil))

	var called bool
	fn := func(ctx context.Context) context.Context {
		called = true
		return ctx
	}
	bound := WithRebinder(base, fn)
	got := Rebinder(bound)
	require.NotNil(t, got)
	got(base)
	require.True(t, called)

	cleared := ClearRebinder(bound)
	require.Nil(t, Rebinder(cleared))
}
