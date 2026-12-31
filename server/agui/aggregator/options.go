//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package aggregator

const (
	defaultEnabled = true // defaultEnabled turns aggregation on by default.
)

// Option is a function that configures the aggregator options.
type Option func(*options)

// options configures the aggregator.
type options struct {
	enabled              bool
	interleavedReasoning bool
}

// newOptions creates a new options instance.
func newOptions(opt ...Option) *options {
	opts := &options{enabled: defaultEnabled}
	for _, o := range opt {
		o(opts)
	}
	return opts
}

// WithEnabled toggles aggregation.
// When true (default), eligible content events are merged before persistence.
// When false, events pass through without merging.
func WithEnabled(enabled bool) Option {
	return func(o *options) {
		o.enabled = enabled
	}
}

// WithInterleavedReasoning lets the built-in aggregator merge reasoning deltas
// by message ID across other reasoning deltas until Flush or another event.
// Merged events follow the order of their last deltas. History consumers may
// see a different interleaving, but live delivery is unchanged.
//
// Reasoning deltas with rawEvent end the group and pass through individually.
// Enabling event source metadata can therefore increase the number of stored
// events, even for adjacent deltas from the same message.
// This option is off by default and ignored when aggregation is disabled.
func WithInterleavedReasoning(enabled bool) Option {
	return func(o *options) {
		o.interleavedReasoning = enabled
	}
}
