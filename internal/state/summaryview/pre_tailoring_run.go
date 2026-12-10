// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package summaryview

import (
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const preTailoringRunKey = "trpc_agent.summary.pre_tailoring_run"

// PreTailoringRun serializes recovery jobs emitted by one invocation. It is
// separate from the immutable authorized contents and is never persisted.
type PreTailoringRun struct {
	sync.Mutex
	// Recovery workers access the following only under the lock and never
	// hold it while enqueueing from the primary request.
	Scope      session.Key
	Generation time.Time
	FilterKey  string
	Checkpoint *session.Summary
	Range      []Boundary
}

// StartPreTailoringRun gives a flow invocation its own recovery state.
func StartPreTailoringRun(inv *agent.Invocation) {
	if inv != nil && inv.GetParentInvocation() == nil && inv.ParentMetadata == nil {
		inv.SetState(preTailoringRunKey, &PreTailoringRun{})
	}
}

// PreTailoringRun returns the worker coordination state, if the flow assigned it.
func (v *View) PreTailoringRun() *PreTailoringRun {
	if v == nil || !v.preTailoring {
		return nil
	}
	return v.preTailoringRun
}
