//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package sessionopt

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestTrackTimeOptions(t *testing.T) {
	boundary := time.Unix(1760000000, 123)
	opt := &session.Options{EventNum: 3}
	session.WithTrackEventsAfter(boundary)(opt)
	require.Equal(t, boundary, opt.EventTime)
	require.True(t, opt.TrackEventTimeExclusive)

	// A normal read keeps its lower bound and limit, even when it overrides
	// an earlier exclusive option. The reader's ordering is also unchanged.
	session.WithEventTime(boundary)(opt)
	require.False(t, opt.TrackEventTimeExclusive)
	rows := []session.TrackEvent{{Timestamp: boundary.Add(time.Second)}, {Timestamp: boundary}}
	got, err := ReadTrackEvents(opt, time.Microsecond, func(limit int, after time.Time) ([]session.TrackEvent, error) {
		require.Equal(t, 3, limit)
		require.Equal(t, boundary, after)
		return slices.Clone(rows), nil
	})
	require.NoError(t, err)
	require.Equal(t, rows, got)
	session.WithTrackEventsAfter(time.Time{})(opt)
	require.Zero(t, opt.EventTime)
	require.False(t, opt.TrackEventTimeExclusive)
}

func TestTrackReadLimitAcrossIndexTies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		precision time.Duration
	}{{"score", 0}, {"microseconds", time.Microsecond}, {"milliseconds", time.Millisecond}} {
		t.Run(tc.name, func(t *testing.T) {
			boundary := time.Unix(1760000000, 0).UTC()
			opt := &session.Options{EventNum: 1}
			session.WithTrackEventsAfter(boundary)(opt)
			// Index order can hide the newest payload behind two older rows.
			rows := []session.TrackEvent{
				{Timestamp: boundary.Add(2 * time.Nanosecond)},
				{Timestamp: boundary},
				{Timestamp: boundary.Add(time.Nanosecond)},
			}
			var limits []int
			got, err := ReadTrackEvents(opt, tc.precision, func(limit int, after time.Time) ([]session.TrackEvent, error) {
				require.Equal(t, boundary.Add(-tc.precision), after)
				limits = append(limits, limit)
				return slices.Clone(rows[max(0, len(rows)-limit):]), nil
			})
			require.NoError(t, err)
			require.Equal(t, []int{2, 4}, limits)
			require.Equal(t, rows[:1], got)
		})
	}
}

func TestTrackReadBoundedWindow(t *testing.T) {
	boundary := time.Unix(1760000000, 123)
	opt := &session.Options{EventNum: 2}
	session.WithTrackEventsAfter(boundary)(opt)
	rows := []session.TrackEvent{
		{Timestamp: boundary},
		{Timestamp: boundary.Add(time.Millisecond), Payload: []byte("a")},
		{Timestamp: boundary.Add(time.Millisecond), Payload: []byte("b")},
	}
	calls := 0
	got, err := ReadTrackEvents(opt, time.Microsecond, func(limit int, after time.Time) ([]session.TrackEvent, error) {
		calls++
		require.Equal(t, 3, limit)
		require.Equal(t, boundary.Truncate(time.Microsecond).Add(-time.Microsecond), after)
		return slices.Clone(rows), nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, rows[1:], got)
	opt.EventNum = 0
	got, err = ReadTrackEvents(opt, 0, func(limit int, after time.Time) ([]session.TrackEvent, error) {
		require.Zero(t, limit)
		require.Equal(t, boundary, after)
		return []session.TrackEvent{rows[1], rows[0], rows[2], {Timestamp: boundary.Add(-time.Second)}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, rows[1:], got)
}

func TestTrackReadRetryError(t *testing.T) {
	boundary := time.Unix(1760000000, 0)
	opt := &session.Options{EventNum: 1}
	session.WithTrackEventsAfter(boundary)(opt)
	readErr := errors.New("read failed")
	got, err := ReadTrackEvents(opt, 0, func(limit int, after time.Time) ([]session.TrackEvent, error) {
		if limit == 2 {
			return []session.TrackEvent{{Timestamp: boundary}, {Timestamp: boundary.Add(time.Nanosecond)}}, nil
		}
		return nil, readErr
	})
	require.ErrorIs(t, err, readErr)
	require.Nil(t, got)
}
