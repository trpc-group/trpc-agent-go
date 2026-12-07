//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvocation_NoticeChannelsConcurrentCleanupAndCopy(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 64; i++ {
		inv := NewInvocation()
		store := inv.notice.Load()
		require.NotNil(t, store)
		_ = inv.AddNoticeChannel(ctx, "k1")

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(6)
		go func() {
			defer wg.Done()
			<-start
			inv.CleanupNotice(ctx)
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = inv.AddNoticeChannel(ctx, "k2")
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = inv.NotifyCompletion(ctx, "k2")
		}()
		go func() {
			defer wg.Done()
			<-start
			view := inv.View()
			require.Same(t, store, view.notice.Load())
		}()
		go func() {
			defer wg.Done()
			<-start
			clone := inv.Clone()
			require.Same(t, store, clone.notice.Load())
		}()
		go func() {
			defer wg.Done()
			<-start
			other := NewInvocation()
			other.SyncView(inv)
			require.Same(t, store, other.notice.Load())
		}()
		close(start)
		wg.Wait()
	}
}

func TestInvocation_NoticeStoreConcurrentSyncViewReceiver(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 64; i++ {
		inv := NewInvocation()
		sameStoreView := inv.View()
		otherStoreView := NewInvocation()
		_ = inv.AddNoticeChannel(ctx, "k1")

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			<-start
			inv.CleanupNotice(ctx)
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = inv.AddNoticeChannel(ctx, "k2")
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = inv.NotifyCompletion(ctx, "k2")
		}()
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				inv.SyncView(sameStoreView)
			} else {
				inv.SyncView(otherStoreView)
			}
		}()
		close(start)
		wg.Wait()
	}
}

func TestInvocation_NoticeStoreSharedAcrossCleanup(t *testing.T) {
	ctx := context.Background()
	inv := NewInvocation()
	view := inv.View()
	clone := inv.Clone()

	chBefore := inv.AddNoticeChannel(ctx, "before")
	require.NotNil(t, chBefore)
	require.Same(t, inv.notice.Load(), view.notice.Load())
	require.Same(t, inv.notice.Load(), clone.notice.Load())

	inv.CleanupNotice(ctx)
	_, open := <-chBefore
	require.False(t, open)
	require.Empty(t, inv.notice.Load().channels)
	require.Empty(t, view.notice.Load().channels)
	require.Empty(t, clone.notice.Load().channels)

	// SyncView after CleanupNotice must not resurrect stale channels.
	inv.SyncView(view)
	require.Empty(t, inv.notice.Load().channels)

	// Subsequent notice operations on derived invocations remain shared.
	chAfter := clone.AddNoticeChannel(ctx, "after")
	require.NotNil(t, chAfter)
	require.NoError(t, inv.NotifyCompletion(ctx, "after"))
	_, open = <-chAfter
	require.False(t, open)
}

func TestInvocation_NoticeStoreNilAndUninitialized(t *testing.T) {
	ctx := context.Background()

	var nilInv *Invocation
	require.Nil(t, nilInv.AddNoticeChannel(ctx, "k"))
	require.Error(t, nilInv.NotifyCompletion(ctx, "k"))
	nilInv.CleanupNotice(ctx)

	uninit := &Invocation{}
	uninit.CleanupNotice(ctx)
	require.Nil(t, uninit.Clone().notice.Load())
	require.Nil(t, uninit.View().notice.Load())

	dst := NewInvocation()
	dst.SyncView(uninit)
	require.Nil(t, dst.notice.Load())
}
