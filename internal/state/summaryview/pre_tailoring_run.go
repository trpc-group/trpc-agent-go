//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summaryview

import (
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const preTailoringRunKey = "trpc_agent.summary.pre_tailoring_run"

// Keep the mutable coordinator opaque to Invocation.View. A tool view and
// the background worker must share the original lock, not copy it.
type preTailoringRunState struct {
	run *PreTailoringRun
}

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
		inv.SetState(preTailoringRunKey, &preTailoringRunState{run: &PreTailoringRun{}})
		inv.DeleteState(preTailoringCandidateKey)
	}
}

func preTailoringRun(inv *agent.Invocation) *PreTailoringRun {
	state, ok := agent.GetStateValue[*preTailoringRunState](inv, preTailoringRunKey)
	if !ok || state == nil {
		return nil
	}
	return state.run
}

const preTailoringCandidateKey = "trpc_agent.summary.pre_tailoring_candidate"

type frozenCandidate struct {
	view         *View
	scope        session.Key
	generation   time.Time
	invocationID string
	branch       string
}

// storePreTailoringCandidate freezes the authorized view independently of
// the per-request binding that later tool iterations clear and rebuild.
func storePreTailoringCandidate(inv *agent.Invocation, v *View) {
	inv.SetState(preTailoringCandidateKey, freezeTailoringCandidate(inv, v))
}

func freezeTailoringCandidate(inv *agent.Invocation, v *View) *frozenCandidate {
	return &frozenCandidate{
		view: v, scope: recoveryScope(inv), generation: inv.Session.CreatedAt,
		invocationID: inv.InvocationID, branch: inv.Branch,
	}
}

func preTailoringCandidate(inv *agent.Invocation) *View {
	c, _ := agent.GetStateValue[*frozenCandidate](inv, preTailoringCandidateKey)
	return c.checkedView(inv)
}

func (c *frozenCandidate) checkedView(inv *agent.Invocation) *View {
	if c == nil || !isPreTailoringRoot(inv) || c.scope != recoveryScope(inv) || !c.generation.Equal(inv.Session.CreatedAt) ||
		c.invocationID != inv.InvocationID || c.branch != inv.Branch {
		return nil
	}
	return c.view
}

func recoveryScope(inv *agent.Invocation) session.Key {
	s := inv.Session
	return session.Key{AppName: s.AppName, UserID: s.UserID, SessionID: s.ID}
}

// PreTailoringRun returns the worker coordination state, if the flow assigned it.
func (v *View) PreTailoringRun() *PreTailoringRun {
	if v == nil || !v.preTailoring {
		return nil
	}
	return v.preTailoringRun
}
