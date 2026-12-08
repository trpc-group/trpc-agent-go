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
		wg.Add(7)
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
			uninit := &Invocation{}
			uninit.SyncView(inv)
			require.Same(t, store, uninit.notice.Load())
		}()
		go func() {
			defer wg.Done()
			<-start
			other := NewInvocation()
			otherStore := other.notice.Load()
			other.SyncView(inv)
			require.Same(t, otherStore, other.notice.Load())
		}()
		close(start)
		wg.Wait()
	}
}

func TestInvocation_NoticeStoreConcurrentSyncViewReceiver(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 64; i++ {
		inv := NewInvocation()
		origStore := inv.notice.Load()
		sameStoreView := inv.View()
		otherStoreView := NewInvocation()
		uninitView := &Invocation{}
		k1Ch := inv.AddNoticeChannel(ctx, "k1")
		require.NotNil(t, k1Ch)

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
			switch i % 3 {
			case 0:
				inv.SyncView(sameStoreView)
			case 1:
				inv.SyncView(otherStoreView)
			default:
				inv.SyncView(uninitView)
			}
		}()
		close(start)
		wg.Wait()

		require.Same(t, origStore, inv.notice.Load())
		requireNoticeChannelClosed(t, k1Ch)
	}
}

func TestInvocation_NoticeStoreSyncViewPreservesDeliveryAndCleanup(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 64; i++ {
		inv := NewInvocation()
		origStore := inv.notice.Load()
		otherView := NewInvocation()
		uninitView := &Invocation{}

		k1Ch := inv.AddNoticeChannel(ctx, "k1")
		k2Ch := inv.AddNoticeChannel(ctx, "k2")
		require.NotNil(t, k1Ch)
		require.NotNil(t, k2Ch)

		var k3Ch chan any
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				inv.SyncView(otherView)
			} else {
				inv.SyncView(uninitView)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			k3Ch = inv.AddNoticeChannel(ctx, "k3")
		}()
		go func() {
			defer wg.Done()
			<-start
			require.NoError(t, inv.NotifyCompletion(ctx, "k2"))
		}()
		close(start)
		wg.Wait()

		// Notifications must reach both pre-existing and concurrently-added waiters.
		require.Same(t, origStore, inv.notice.Load())
		require.NotNil(t, k3Ch)
		requireNoticeChannelClosed(t, k2Ch)
		require.NoError(t, inv.NotifyCompletion(ctx, "k3"))
		requireNoticeChannelClosed(t, k3Ch)

		// CleanupNotice must still close all remaining channels on the original store.
		inv.CleanupNotice(ctx)
		requireNoticeChannelClosed(t, k1Ch)
		require.Empty(t, origStore.channels)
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
	requireNoticeChannelClosed(t, chBefore)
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
	requireNoticeChannelClosed(t, chAfter)
}

func requireNoticeChannelClosed(t *testing.T, ch <-chan any) {
	t.Helper()
	select {
	case _, open := <-ch:
		require.False(t, open)
	default:
		require.Fail(t, "expected notice channel to be closed")
	}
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

	// SyncView from an uninitialized view must not clear an initialized receiver's store.
	dst := NewInvocation()
	origStore := dst.notice.Load()
	dst.SyncView(uninit)
	require.Same(t, origStore, dst.notice.Load())

	// SyncView into an uninitialized receiver adopts the view's store once.
	uninitDst := &Invocation{}
	src := NewInvocation()
	uninitDst.SyncView(src)
	require.Same(t, src.notice.Load(), uninitDst.notice.Load())
}
