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

	"github.com/stretchr/testify/require"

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
	belowThreshold := 0.1
	answers := map[string]decision.Answer{
		"1": {Status: decision.Answered, Probability: &p},
		"2": {Status: decision.Answered, Probability: &belowThreshold},
	}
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
	answers["2"] = decision.Answer{Status: decision.Refused}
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

type describedTool tool.Declaration

func (t *describedTool) Declaration() *tool.Declaration { return (*tool.Declaration)(t) }

func TestDecisionCandidateEvidence(t *testing.T) {
	billing := responses.ToolSearchEntry{
		Namespace: "billing", NamespaceDescription: "Billing tools.", Name: "lookup",
		Tool: &describedTool{
			Name: "billing_lookup", Description: "Look up an invoice.",
			InputSchema: &tool.Schema{Type: "object"},
		},
	}
	orders := responses.ToolSearchEntry{
		Namespace: "orders", NamespaceDescription: "Order tools.",
		Tool: &describedTool{Name: "lookup", Description: "Look up an order."},
	}
	req := &responses.ToolSearchRequest{
		Query: "find an order", Candidates: []responses.ToolSearchEntry{{}, billing, orders},
	}
	d := decideFunc(func(_ context.Context, r decision.Request) (*decision.Response, error) {
		require.Empty(t, r.Input.Text)
		require.JSONEq(t, `{
			"Query": "find an order",
			"Tools": [
				{"ID":"1","Namespace":"billing","NamespaceDescription":"Billing tools.","Name":"lookup","Description":"Look up an invoice."},
				{"ID":"2","Namespace":"orders","NamespaceDescription":"Order tools.","Name":"lookup","Description":"Look up an order."}
			]
		}`, string(r.Input.JSON))
		require.Len(t, r.Questions, 2)
		for i, id := range []string{"1", "2"} {
			require.Equal(t, id, r.Questions[i].ID)
			require.Equal(t, decision.Predicate, r.Questions[i].Kind)
			// The instructions refer to the same ID in the shared evidence.
			require.Contains(t, r.Questions[i].Instructions, "tool ID "+id+" ")
		}
		billingScore, orderScore := 0.6, 0.9
		return &decision.Response{Answers: map[string]decision.Answer{
			"1": {Status: decision.Answered, Probability: &billingScore},
			"2": {Status: decision.Answered, Probability: &orderScore},
		}}, nil
	})
	h, err := NewDecision(d)
	require.NoError(t, err)
	got, err := h(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, []responses.ToolSearchEntry{orders, billing}, got)
}

func TestDecisionRanking(t *testing.T) {
	req := &responses.ToolSearchRequest{Query: "lookup"}
	probabilities := []float64{0.5, 0.49, 1, 0.7, 1, 0.8, 0.5, 0}
	answers := make(map[string]decision.Answer)
	for i := range probabilities {
		id := strconv.Itoa(i)
		req.Candidates = append(req.Candidates, responses.ToolSearchEntry{Name: id, Tool: named("lookup")})
		answers[id] = decision.Answer{Status: decision.Answered, Probability: &probabilities[i]}
	}
	d := decideFunc(func(_ context.Context, r decision.Request) (*decision.Response, error) {
		if len(r.Questions) != len(probabilities) {
			return nil, errors.New("expected one question per candidate")
		}
		return &decision.Response{Answers: answers}, nil
	})
	for _, tc := range []struct {
		name string
		opts []DecisionOption
		want []string
	}{
		{"default", nil, []string{"2", "4", "5", "3", "0", "6"}},
		{"limit", []DecisionOption{WithDecisionMaxResults(5)}, []string{"2", "4", "5", "3", "0"}},
		{"limit above match count", []DecisionOption{WithDecisionMaxResults(8)}, []string{"2", "4", "5", "3", "0", "6"}},
		{"lower threshold", []DecisionOption{WithDecisionMinProbability(0.49)}, []string{"2", "4", "5", "3", "0", "6", "1"}},
		{"all answered", []DecisionOption{WithDecisionMinProbability(0)}, []string{"2", "4", "5", "3", "0", "6", "1", "7"}},
		{"pure top k", []DecisionOption{WithDecisionMinProbability(0), WithDecisionMaxResults(7)}, []string{"2", "4", "5", "3", "0", "6", "1"}},
		{"only certain", []DecisionOption{WithDecisionMinProbability(1), WithDecisionMaxResults(5)}, []string{"2", "4"}},
		{"last limit wins", []DecisionOption{WithDecisionMaxResults(4), WithDecisionMaxResults(1)}, []string{"2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := NewDecision(d, tc.opts...)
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
			if !slices.Equal(names, tc.want) {
				t.Fatalf("got %v, want %v", names, tc.want)
			}
		})
	}
}

func TestDecisionInvalidOptions(t *testing.T) {
	d := decideFunc(func(context.Context, decision.Request) (*decision.Response, error) {
		t.Fatal("invalid options should fail at construction")
		return nil, nil
	})
	for name, opt := range map[string]DecisionOption{
		"nil":                  nil,
		"negative limit":       WithDecisionMaxResults(-1),
		"zero limit":           WithDecisionMaxResults(0),
		"negative probability": WithDecisionMinProbability(-0.1),
		"above one":            WithDecisionMinProbability(1.1),
		"NaN":                  WithDecisionMinProbability(math.NaN()),
		"positive infinity":    WithDecisionMinProbability(math.Inf(1)),
		"negative infinity":    WithDecisionMinProbability(math.Inf(-1)),
	} {
		if h, err := NewDecision(d, opt); err == nil || h != nil {
			t.Errorf("%s: expected a constructor error", name)
		}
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
		"refused after match": {Answers: map[string]decision.Answer{"0": valid, "1": {Status: decision.Refused}}},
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
