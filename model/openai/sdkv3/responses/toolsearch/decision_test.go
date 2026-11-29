package toolsearch

import (
	"context"
	"errors"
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
	if _, err = h(ctx, nil); err != nil || calls != 4 {
		t.Fatalf("empty search: calls %d, err %v", calls, err)
	}
}
