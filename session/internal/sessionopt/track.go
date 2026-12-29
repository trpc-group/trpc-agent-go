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
	"math"
	"slices"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

// ReadTrackEvents applies the bounds for a single persisted track. load
// returns the newest limit events in ascending index order (zero means all).
// Precision is the resolution of an exclusive time index. A zero precision
// indicates an inclusive floating-point score in Unix nanoseconds.
func ReadTrackEvents(
	opt *session.Options,
	precision time.Duration,
	load func(limit int, after time.Time) ([]session.TrackEvent, error),
) ([]session.TrackEvent, error) {
	if !opt.TrackEventTimeExclusive || opt.EventTime.IsZero() {
		return load(opt.EventNum, opt.EventTime)
	}
	// Include the boundary's entire storage interval. The serialized event
	// has the original timestamp, which can distinguish rows in that interval.
	after := opt.EventTime
	if precision > 0 {
		after = after.Truncate(precision).Add(-precision)
	}

	// Fetch one extra row to detect a tie at the oldest requested position.
	// Only expand the window if a tie can hide a newer event outside it.
	limit := 0
	if opt.EventNum > 0 && opt.EventNum < math.MaxInt {
		limit = opt.EventNum + 1
	}
	for {
		events, err := load(limit, after)
		if err != nil {
			return nil, err
		}
		if limit == 0 || len(events) < limit || !cutoffTied(events, opt.EventNum, precision) {
			return FilterTrackEvents(events, opt), nil
		}
		if limit > math.MaxInt/2 {
			limit = 0
		} else {
			limit *= 2
		}
	}
}

func cutoffTied(events []session.TrackEvent, n int, precision time.Duration) bool {
	first := events[0].Timestamp
	cutoff := events[len(events)-n].Timestamp
	if precision == 0 {
		return float64(first.UnixNano()) == float64(cutoff.UnixNano())
	}
	// The database may round or truncate to its timestamp precision.
	return cutoff.Sub(first) < precision
}

// FilterTrackEvents consumes a private result slice. Compare full timestamps
// before applying the limit and preserve the order of exact ties.
func FilterTrackEvents(events []session.TrackEvent, opt *session.Options) []session.TrackEvent {
	if !opt.TrackEventTimeExclusive || opt.EventTime.IsZero() {
		return events
	}
	events = slices.DeleteFunc(events, func(e session.TrackEvent) bool {
		return !e.Timestamp.After(opt.EventTime)
	})
	compare := func(a, b session.TrackEvent) int { return a.Timestamp.Compare(b.Timestamp) }
	if !slices.IsSortedFunc(events, compare) {
		slices.SortStableFunc(events, compare)
	}
	if opt.EventNum > 0 && len(events) > opt.EventNum {
		return slices.Clone(events[len(events)-opt.EventNum:])
	}
	return events
}
