//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package hook

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

type loadedHistoryKey struct{}

// LoadedEvent identifies an event returned by storage before read hooks run.
type LoadedEvent struct {
	ID        string
	Timestamp time.Time
	// Empty if the stored event cannot anchor a root checkpoint.
	AnchorBranch string
}

// LoadedHistory records only durable event identity, in storage order.
// It does not own or copy any message content.
type LoadedHistory struct {
	Key        session.Key
	Generation time.Time
	Events     []LoadedEvent
}

// HistoryCapture collects at most one authoritative storage snapshot.
type HistoryCapture struct {
	key     session.Key
	enabled atomic.Bool
	once    sync.Once
	history atomic.Pointer[LoadedHistory]
}

// WithLoadedHistoryCapture scopes capture to the Runner's root session read.
func WithLoadedHistoryCapture(ctx context.Context, key session.Key) (context.Context, *HistoryCapture) {
	c := &HistoryCapture{key: key}
	return context.WithValue(ctx, loadedHistoryKey{}, c), c
}

// History returns the loaded source or nil if the backend did not enable capture.
// An enabled read that bypasses storage yields a history with no source events.
func (c *HistoryCapture) History() *LoadedHistory {
	if !c.enabled.Load() {
		return nil
	}
	if history := c.history.Load(); history != nil {
		return history
	}
	return &LoadedHistory{}
}

// CaptureLoadedHistory wraps the terminal storage read, before outer hooks can
// edit its result. The initial key cannot be replaced by a read hook.
func CaptureLoadedHistory(ctx *session.GetSessionContext, final session.GetSessionHook) session.GetSessionHook {
	if ctx == nil || ctx.Context == nil {
		return final
	}
	c, _ := ctx.Context.Value(loadedHistoryKey{}).(*HistoryCapture)
	if c == nil || ctx.Key != c.key {
		return final
	}
	c.enabled.Store(true)
	key := ctx.Key
	return func(hctx *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
		sess, err := final(hctx, next)
		if err == nil && sess != nil && hctx.Key == key &&
			sess.AppName == key.AppName && sess.UserID == key.UserID && sess.ID == key.SessionID {
			c.once.Do(func() { c.history.Store(snapshotLoadedHistory(sess, key)) })
		}
		return sess, err
	}
}

func snapshotLoadedHistory(sess *session.Session, key session.Key) *LoadedHistory {
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	history := &LoadedHistory{
		Key: key, Generation: sess.CreatedAt, Events: make([]LoadedEvent, len(sess.Events)),
	}
	for i := range sess.Events {
		evt := &sess.Events[i]
		history.Events[i] = LoadedEvent{ID: evt.ID, Timestamp: evt.Timestamp}
		if evt.FilterKey == key.AppName && evt.ParentMetadata == nil && evt.ParentInvocationID == "" {
			history.Events[i].AnchorBranch = evt.Branch
		}
	}
	return history
}
