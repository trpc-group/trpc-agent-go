//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package modelrequest

import (
	"context"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

type tokenTailoringObserverKey struct{}
type preTailoringSummaryKey struct{}

// WithPreTailoringSummary carries an exact authorized-history check into the adapter.
func WithPreTailoringSummary(ctx context.Context, approved func(*model.Request) bool) context.Context {
	return context.WithValue(ctx, preTailoringSummaryKey{}, approved)
}

// HasPreTailoringSummary reports whether recovery was requested for this call.
func HasPreTailoringSummary(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	approved, _ := ctx.Value(preTailoringSummaryKey{}).(func(*model.Request) bool)
	return approved != nil
}

// Stable diagnostic values for declining an otherwise eligible recovery.
const (
	PreTailoringMessagesOverridden = "messages_overridden"
	PreTailoringMessagesMismatch   = "messages_mismatch"
)

// MatchesPreTailoringSummary rejects adapter inputs modified by model wrappers.
func MatchesPreTailoringSummary(ctx context.Context, req *model.Request) bool {
	if ctx == nil {
		return false
	}
	approved, _ := ctx.Value(preTailoringSummaryKey{}).(func(*model.Request) bool)
	return approved != nil && approved(req)
}

// TokenTailoringRecord describes a budget check or provider-side transformation.
type TokenTailoringRecord struct {
	Provider              string
	MaxInputTokens        int
	BeforeMessages        int
	AfterMessages         int
	OverBudgetInputTokens int
	Unchanged             bool
	NormalizedOnly        bool
	PreTailoringRejection string
}

// TokenTailoringObserver collects provider-side request transformations.
type TokenTailoringObserver struct {
	mu       sync.Mutex
	records  []TokenTailoringRecord
	onRecord func(TokenTailoringRecord)
}

// ObserveTokenTailoring attaches a new observer to ctx. onRecord receives
// pressure and mutation, while Snapshot only tracks mutations.
func ObserveTokenTailoring(
	ctx context.Context,
	onRecord func(TokenTailoringRecord),
) (context.Context, *TokenTailoringObserver) {
	if ctx == nil {
		ctx = context.Background()
	}
	observer := &TokenTailoringObserver{onRecord: onRecord}
	return context.WithValue(ctx, tokenTailoringObserverKey{}, observer), observer
}

// RecordTokenTailoring records a provider-side request transformation when an
// observer is attached to ctx.
func RecordTokenTailoring(ctx context.Context, record TokenTailoringRecord) {
	if ctx == nil {
		return
	}
	observer, ok := ctx.Value(tokenTailoringObserverKey{}).(*TokenTailoringObserver)
	if !ok || observer == nil {
		return
	}
	observer.mu.Lock()
	if !record.Unchanged {
		observer.records = append(observer.records, record)
	}
	onRecord := observer.onRecord
	observer.mu.Unlock()
	if onRecord != nil {
		onRecord(record)
	}
}

// Snapshot returns an isolated copy of the records collected so far.
func (o *TokenTailoringObserver) Snapshot() []TokenTailoringRecord {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]TokenTailoringRecord(nil), o.records...)
}
