//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
// Copyright (C) 2026 Tencent.  All rights reserved.
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openairesponses_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/decision"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/toolsearch"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/deferred"
)

type invoiceSearchDecider struct{}

func (invoiceSearchDecider) Decide(_ context.Context, req decision.Request) (*decision.Response, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var input struct {
		Query string
		Tools []struct{ ID, Namespace, Name string }
	}
	if err := json.Unmarshal(req.Input.JSON, &input); err != nil {
		return nil, err
	}
	if input.Query != "invoice status" || len(input.Tools) != 2 || len(req.Questions) != 2 {
		return nil, fmt.Errorf("unexpected invoice search request: %+v", input)
	}
	probabilities := map[string]float64{"billing": 1, "crm": 0}
	answers := make(map[string]decision.Answer, len(req.Questions))
	for _, candidate := range input.Tools {
		probability, exists := probabilities[candidate.Namespace]
		if candidate.Name != "lookup" || !exists {
			return nil, fmt.Errorf("unexpected candidate: %+v", candidate)
		}
		answers[candidate.ID] = decision.Answer{Status: decision.Answered, Probability: &probability}
		delete(probabilities, candidate.Namespace)
	}
	return &decision.Response{Answers: answers}, nil
}

func TestRunnerDecisionToolSearchLoadsAndExecutesNamespacedTool(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, clientSearchRound, loadedBillingCall, messageOutput("msg_1", "invoice paid"))
			handler, err := toolsearch.NewDecision(invoiceSearchDecider{})
			require.NoError(t, err)
			executions := &searchExecutions{}
			agt := llmagent.New("search",
				llmagent.WithModel(newSearchModel(srv, responses.WithClientToolSearch(handler))),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
				llmagent.WithToolSets([]tool.ToolSet{
					deferred.ToolSet(searchToolSet{name: "crm", tools: []tool.Tool{
						executions.tool("lookup", "Look up a record.", "crm.lookup"),
					}}),
					deferred.ToolSet(searchToolSet{name: "billing", tools: []tool.Tool{
						executions.tool("lookup", "Look up a record.", "billing.lookup"),
					}}),
				}),
			)
			r := runner.NewRunner("search", agt)
			t.Cleanup(func() { _ = r.Close() })

			events, failures := runSearch(t, r, model.NewUserMessage("is invoice inv-7 paid?"))
			require.Empty(t, failures)
			require.Equal(t, "invoice paid", finalText(events))
			require.Equal(t, []string{"billing.lookup"}, executions.executed())

			requests := server.requests()
			require.Len(t, requests, 3)
			require.Equal(t, []string{"tool_search:client"}, toolSummary(t, requests[0]["tools"]))
			requireAppendOnlySearchRequests(t, requests)
			input := conversationItems(t, requests[1]["input"])
			output := input[len(input)-1]
			require.Equal(t, "tool_search_output", output.Type)
			require.Equal(t, []string{"namespace:billing[lookup+defer]"}, toolSummary(t, output.Tools))
			require.Contains(t, string(requests[2]["input"]), "billing.lookup:inv-7")
		})
	}
}
