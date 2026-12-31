//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

// MergeSnapshots combines the evidence of several runner.Run calls observed by
// separate collectors into one snapshot. Per-run terminal states stay available
// in Runs; the merged fields describe the whole case.
func MergeSnapshots(snaps ...TraceSnapshot) TraceSnapshot {
	var out TraceSnapshot
	if len(snaps) == 0 {
		return out
	}
	out.TrajectoryComplete = true
	authors := make(map[string]struct{})
	nextRun := 0
	var (
		streamSeen  bool
		streamValue bool
		streamMixed bool
	)
	for _, s := range snaps {
		baseRun := nextRun
		turnOffset := len(out.Turns)
		reqOffset := len(out.Requests)
		runCount := len(s.Runs)
		if runCount == 0 && len(s.Requests) > 0 {
			// Legacy snapshots may carry requests without per-run records.
			runCount = 1
		}
		nextRun += runCount
		out.RootSteps += s.RootSteps
		out.TreeSteps += s.TreeSteps
		out.RootToolCalls += s.RootToolCalls
		out.TreeToolCalls += s.TreeToolCalls
		for _, call := range s.ToolCalls {
			call.RunIndex += baseRun
			if call.TurnIndex > 0 {
				call.TurnIndex += turnOffset
			}
			if call.CallRequest > 0 {
				call.CallRequest += reqOffset
			}
			out.ToolCalls = append(out.ToolCalls, call)
		}
		out.Turns = append(out.Turns, s.Turns...)
		for _, author := range s.AuthorsSeen {
			if _, ok := authors[author]; ok {
				continue
			}
			authors[author] = struct{}{}
			out.AuthorsSeen = append(out.AuthorsSeen, author)
		}
		out.RequestTools = append(out.RequestTools, s.RequestTools...)
		out.GraphNodesExecuted = appendUnique(out.GraphNodesExecuted, s.GraphNodesExecuted...)
		out.SkillsLoaded = appendUnique(out.SkillsLoaded, s.SkillsLoaded...)
		out.ToolSearchCalls = append(out.ToolSearchCalls, s.ToolSearchCalls...)
		out.ProjectedRequests = append(out.ProjectedRequests, s.ProjectedRequests...)
		out.ProjectedRequestsTruncated = out.ProjectedRequestsTruncated || s.ProjectedRequestsTruncated
		for _, req := range s.Requests {
			req.RunIndex += baseRun
			if req.Turn > 0 {
				req.Turn += turnOffset
			}
			req.Index = len(out.Requests)
			out.Requests = append(out.Requests, req)
		}
		out.Runs = append(out.Runs, s.Runs...)
		out.CallerEvents = append(out.CallerEvents, s.CallerEvents...)
		out.CompletionCount += s.CompletionCount
		out.CompletionsWithError += s.CompletionsWithError
		out.ErrorMessages = append(out.ErrorMessages, s.ErrorMessages...)
		if s.CallerDrainErr != "" && out.CallerDrainErr == "" {
			out.CallerDrainErr = s.CallerDrainErr
		}
		if s.StreamObserved {
			if streamSeen && streamValue != s.Stream {
				streamMixed = true
			}
			if !streamSeen {
				streamSeen = true
				streamValue = s.Stream
			}
		}
		out.StructuredOutputSeen = out.StructuredOutputSeen || s.StructuredOutputSeen
		out.ResponseFormatSeen = out.ResponseFormatSeen || s.ResponseFormatSeen
		if s.StructuredOutput != nil {
			out.StructuredOutput = s.StructuredOutput
		}
		out.TrajectoryComplete = out.TrajectoryComplete && s.TrajectoryComplete
		out.InputTokens += s.InputTokens
		out.OutputTokens += s.OutputTokens
		out.CachedTokens += s.CachedTokens
		out.ReasoningTokens += s.ReasoningTokens
		out.TotalTokens += s.TotalTokens
		if s.TTFTObserved && !out.TTFTObserved {
			out.TTFTMs = s.TTFTMs
			out.TTFTObserved = true
		}
		out.InferenceDurationS += s.InferenceDurationS
		out.CaseDurationS += s.CaseDurationS
		// The merged state mirrors the last run; per-run details live in Runs.
		// Assign the answer even when empty, otherwise an earlier run's text
		// can hide a final run that produced no answer.
		out.Terminal = s.Terminal
		out.RunOutcome = s.RunOutcome
		out.FinalAnswer = s.FinalAnswer
		out.FinalAuthor = s.FinalAuthor
	}
	for i := range out.ToolCalls {
		out.ToolCalls[i].Seq = i + 1
	}
	for i := range out.Turns {
		out.Turns[i].Index = i + 1
	}
	out.Stream = streamValue
	out.StreamObserved = streamSeen && !streamMixed
	return out
}

func appendUnique(dst []string, values ...string) []string {
	seen := make(map[string]struct{}, len(dst)+len(values))
	for _, v := range dst {
		seen[v] = struct{}{}
	}
	for _, v := range values {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		dst = append(dst, v)
	}
	return dst
}
