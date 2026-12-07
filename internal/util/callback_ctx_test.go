//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package util

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCallbackContextTracker(t *testing.T) {
	require.Nil(t, CallbackContextTrackerFromContext(nil))
	require.Nil(t, CallbackContextTrackerFromContext(context.Background()))
	var nilTracker *CallbackContextTracker
	nilTracker.Set(context.Background())
	require.Nil(t, nilTracker.Effective())

	base := context.WithValue(context.Background(), struct{ k string }{"k"}, "base")
	tracked, tracker := TrackCallbackContext(base)
	require.NotNil(t, tracker)
	require.Same(t, tracker, CallbackContextTrackerFromContext(tracked))
	require.Same(t, base, tracker.Effective())

	tracker.Set(nil)
	require.Same(t, base, tracker.Effective())

	detached := context.WithoutCancel(tracked)
	tracker.Set(detached)
	require.Equal(t, detached, tracker.Effective())

	// Tracking a nil context still produces a non-nil context for callbacks.
	nilTracked, nilCtxTracker := TrackCallbackContext(nil)
	require.NotNil(t, nilTracked)
	require.Same(t, nilCtxTracker, CallbackContextTrackerFromContext(nilTracked))
	require.Nil(t, nilCtxTracker.Effective())
}
