//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
// Copyright (C) 2026 Tencent.  All rights reserved.
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package toolsearch provides handlers for client-executed Responses tool search.
package toolsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/decision"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
)

// NewDecision selects up to five deferred tools using one predicate per candidate.
// Answered candidates with probability at least 0.5 are returned in descending
// order, preserving candidate order on ties. A refused candidate is skipped if another candidate matches.
// An incomplete or truncated evaluation returns an error, including when a
// refusal makes an otherwise empty result inconclusive.
func NewDecision(d decision.Decider) (responses.ToolSearchHandler, error) {
	if d == nil {
		return nil, errors.New("decision tool search: nil decider")
	}
	return func(ctx context.Context, req *responses.ToolSearchRequest) ([]responses.ToolSearchEntry, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if req == nil || strings.TrimSpace(req.Query) == "" {
			return nil, nil
		}
		type candidate struct{ ID, Namespace, NamespaceDescription, Name, Description string }
		var indices []int
		var evidence []candidate
		var questions []decision.Question
		for i, e := range req.Candidates {
			if e.Tool == nil {
				continue
			}
			decl := e.Tool.Declaration()
			if decl == nil {
				continue
			}
			name := e.Name
			if name == "" {
				name = decl.Name
			}
			indices = append(indices, i)
			id := strconv.Itoa(i)
			evidence = append(evidence, candidate{id, e.Namespace, e.NamespaceDescription, name, decl.Description})
			questions = append(questions, decision.Question{ID: id, Kind: decision.Predicate, Instructions: fmt.Sprintf("Does tool ID %s directly provide a capability requested by the query?", id)})
		}
		if len(questions) == 0 {
			return nil, nil
		}
		input, err := json.Marshal(struct {
			Query string
			Tools []candidate
		}{req.Query, evidence})
		if err != nil {
			return nil, err
		}
		resp, err := d.Decide(ctx, decision.Request{Input: decision.Input{JSON: input}, Questions: questions})
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		type hit struct {
			entry       responses.ToolSearchEntry
			probability float64
		}
		var hits []hit
		if resp == nil {
			return nil, errors.New("decision tool search: nil response")
		}
		if resp.Usage.Truncated != nil && *resp.Usage.Truncated {
			return nil, errors.New("decision tool search: candidate evidence was truncated")
		}
		refused := false
		for i, q := range questions {
			a, ok := resp.Answers[q.ID]
			if !ok {
				return nil, fmt.Errorf("decision tool search: missing answer for %s", q.ID)
			}
			switch a.Status {
			case decision.Refused:
				refused = true
				continue
			case decision.Answered:
				if a.Probability == nil || math.IsNaN(*a.Probability) || *a.Probability < 0 || *a.Probability > 1 {
					return nil, fmt.Errorf("decision tool search: invalid probability for %s", q.ID)
				}
				if *a.Probability >= 0.5 {
					hits = append(hits, hit{req.Candidates[indices[i]], *a.Probability})
				}
			default:
				return nil, fmt.Errorf("decision tool search: candidate %s has answer status %q", q.ID, a.Status)
			}
		}
		if refused && len(hits) == 0 {
			return nil, errors.New("decision tool search: no matches and at least one refused predicate")
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].probability > hits[j].probability })
		var entries []responses.ToolSearchEntry
		for _, h := range hits[:min(5, len(hits))] {
			entries = append(entries, h.entry)
		}
		return entries, nil
	}, nil
}
