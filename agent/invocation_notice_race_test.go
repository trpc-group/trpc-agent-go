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
)

func TestInvocation_NoticeChannelsConcurrentCleanupAndCopy(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 64; i++ {
		inv := NewInvocation()
		_ = inv.AddNoticeChannel(ctx, "k1")

		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			inv.CleanupNotice(ctx)
		}()
		go func() {
			defer wg.Done()
			_ = inv.View()
		}()
		go func() {
			defer wg.Done()
			_ = inv.Clone()
		}()
		go func() {
			defer wg.Done()
			other := NewInvocation()
			other.SyncView(inv)
		}()
		wg.Wait()
	}
}
