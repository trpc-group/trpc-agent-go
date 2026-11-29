//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
// Copyright (C) 2026 Tencent.  All rights reserved.
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package toolsearch

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/decision"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type decideFunc func(context.Context, decision.Request) (*decision.Response, error)

func (f decideFunc) Decide(c context.Context, r decision.Request) (*decision.Response, error) {
	return f(c, r)
}

type named string

func (n named) Declaration() *tool.Declaration { return &tool.Declaration{Name: string(n)} }
func TestDecisionSearch(t *testing.T) {
	p := 0.8
	answers := map[string]decision.Answer{"1": {Status: decision.Answered, Probability: &p}, "2": {Status: decision.Refused}}
	calls := 0
	failure := errors.New("backend")
	var backendErr error
	h, err := NewDecision(decideFunc(func(_ context.Context, r decision.Request) (*decision.Response, error) {
		calls++
		if len(r.Questions) != 2 || r.Questions[0].ID != "1" || r.Questions[1].Kind != decision.Predicate {
			t.Fatalf("questions: %+v", r.Questions)
		}
		return &decision.Response{Answers: answers}, backendErr
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := &responses.ToolSearchRequest{Query: "find payment", Candidates: []responses.ToolSearchEntry{{}, {Namespace: "billing", Tool: named("lookup")}, {Namespace: "orders", Tool: named("lookup")}}}
	got, err := h(ctx, req)
	if err != nil || len(got) != 1 || got[0] != req.Candidates[1] || calls != 1 {
		t.Fatalf("got %v, calls %d, err %v", got, calls, err)
	}
	p = 0
	if _, err = h(ctx, req); err == nil {
		t.Fatal("refusal with no matches should fail")
	}
	answers["2"] = decision.Answer{Status: decision.Answered, Probability: &p}
	if got, err = h(ctx, req); err != nil || len(got) != 0 {
		t.Fatalf("zero match: %v, %v", got, err)
	}
	delete(answers, "1")
	if _, err = h(ctx, req); err == nil {
		t.Fatal("expected unanswered batch error")
	}
	backendErr = failure
	if _, err = h(ctx, req); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, err = h(ctx, nil); err != nil || calls != 5 {
		t.Fatalf("empty search: calls %d, err %v", calls, err)
	}
}

func TestDecisionRanking(t *testing.T) {
	req := &responses.ToolSearchRequest{Query: "lookup"}
	probabilities := []float64{0.5, 0.49, 0.9, 0.7, 0.9, 0.8, 0.5}
	answers := make(map[string]decision.Answer)
	for i := range probabilities {
		id := strconv.Itoa(i)
		req.Candidates = append(req.Candidates, responses.ToolSearchEntry{Name: id, Tool: named("lookup")})
		answers[id] = decision.Answer{Status: decision.Answered, Probability: &probabilities[i]}
	}
	h, err := NewDecision(decideFunc(func(context.Context, decision.Request) (*decision.Response, error) {
		return &decision.Response{Answers: answers}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := h(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"2", "4", "5", "3", "0"}) {
		t.Fatalf("ranked candidates %v", names)
	}
}

func TestDecisionIncompleteEvidence(t *testing.T) {
	truncated := true
	nan := math.NaN()
	p := 0.9
	valid := decision.Answer{Status: decision.Answered, Probability: &p}
	for name, resp := range map[string]*decision.Response{
		"nil":                 nil,
		"truncated":           {Usage: decision.Usage{Truncated: &truncated}, Answers: map[string]decision.Answer{"0": valid, "1": valid}},
		"unavailable":         {Answers: map[string]decision.Answer{"0": valid, "1": {Status: decision.Unavailable}}},
		"unknown":             {Answers: map[string]decision.Answer{"0": valid, "1": {Status: "unexpected"}}},
		"invalid probability": {Answers: map[string]decision.Answer{"0": valid, "1": {Status: decision.Answered, Probability: &nan}}},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := NewDecision(decideFunc(func(context.Context, decision.Request) (*decision.Response, error) { return resp, nil }))
			if err != nil {
				t.Fatal(err)
			}
			req := &responses.ToolSearchRequest{Query: "lookup", Candidates: []responses.ToolSearchEntry{{Tool: named("a")}, {Tool: named("b")}}}
			if got, err := h(context.Background(), req); err == nil || len(got) > 0 {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}
