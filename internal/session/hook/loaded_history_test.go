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
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestCaptureLoadedHistoryUsesRootStorageResult(t *testing.T) {
	key := session.Key{AppName: "a", UserID: "u", SessionID: "s"}
	ctx, capture := WithLoadedHistoryCapture(context.Background(), key)
	root := &session.GetSessionContext{Context: ctx, Key: key}
	saved := session.NewSession(key.AppName, key.UserID, key.SessionID)
	persisted := event.New("run", "root")
	persisted.FilterKey, persisted.Branch = key.AppName, "root"
	foreign := *event.New("run", "foreign")
	foreign.FilterKey, foreign.Branch = key.AppName+event.FilterKeyDelimiter+"child", "root"
	child := *event.New("run", "child")
	child.FilterKey, child.Branch, child.ParentInvocationID = key.AppName, "root", "parent"
	saved.Events = []event.Event{*persisted, foreign, child}
	final := func(_ *session.GetSessionContext, _ func() (*session.Session, error)) (*session.Session, error) {
		return saved, nil
	}
	alterRead := func(_ *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
		// A nested read under the same context cannot replace the root proof.
		otherKey := session.Key{AppName: key.AppName, UserID: key.UserID, SessionID: "different"}
		other := &session.GetSessionContext{Context: ctx, Key: otherKey}
		otherFinal := CaptureLoadedHistory(other,
			func(_ *session.GetSessionContext, _ func() (*session.Session, error)) (*session.Session, error) {
				return session.NewSession(otherKey.AppName, otherKey.UserID, otherKey.SessionID), nil
			})
		_, err := otherFinal(other, nil)
		require.NoError(t, err)
		got, err := next()
		require.NoError(t, err)
		got.Events[0] = *event.New("run", "projection-only")
		return got, nil
	}
	_, err := RunGetSessionHooks([]session.GetSessionHook{alterRead}, root, CaptureLoadedHistory(root, final))
	require.NoError(t, err)
	history := capture.History()
	require.Equal(t, key, history.Key)
	require.Len(t, history.Events, 3)
	require.Equal(t, "root", history.Events[0].AnchorBranch)
	require.Empty(t, history.Events[1].AnchorBranch)
	require.Empty(t, history.Events[2].AnchorBranch)
	require.Equal(t, persisted.ID, history.Events[0].ID)
	require.True(t, history.Events[0].Timestamp.Equal(persisted.Timestamp))
}

var loadedHistoryBenchmarkSink *LoadedHistory

func BenchmarkSnapshotLoadedHistory(b *testing.B) {
	for _, n := range []int{6022, 32768} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			key := session.Key{AppName: "a", UserID: "u", SessionID: "s"}
			sess := session.NewSession(key.AppName, key.UserID, key.SessionID)
			sess.Events = make([]event.Event, n)
			for i := range sess.Events {
				sess.Events[i] = *event.New("run", "root")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				loadedHistoryBenchmarkSink = snapshotLoadedHistory(sess, key)
			}
		})
	}
}
