//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summary

import (
	"context"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	summaryToolMiddleOmitted  = "[tool result shortened for summary; middle omitted]"
	summaryToolPayloadOmitted = "[tool result omitted for summary]"
	// Bound re-rendering/tokenization, not how much payload may be retained.
	maxSummaryToolProjectionCandidates = 8
	maxSummaryToolProjectionTrials     = 12
)

type summaryToolProjection struct {
	index   int
	content string
	keep    int
}

// projectToolResults retries the same mapped, complete event set with a
// summary-only rendering. It does not mutate source events or invent a new
// persistence boundary. If no candidate fits, prefix fallback sees the
// original state unchanged.
func (s *sessionSummarizer) projectToolResults(
	ctx context.Context, source *summarySource, budget int,
) (*model.Request, error) {
	// Any measured minimum belongs to this build, not an earlier budget.
	source.projectedMinTokens = 0
	mapped := mappedToolProjectionEnds(source)
	if len(mapped) == 0 {
		return nil, nil
	}
	// If the full projection cannot fit, let the caller try an unchanged
	// complete prefix before shortening just the first group.
	return s.projectToolResultsThrough(ctx, source, budget, mapped[len(mapped)-1], len(mapped) == 1)
}

func mappedToolProjectionEnds(source *summarySource) []int {
	if !source.allowToolProjection || !source.hasBoundary ||
		len(source.prefixEvents) != len(source.prefixTexts) ||
		len(source.prefixEvents) != len(source.prefixBoundaries) {
		return nil
	}
	ends := safeSummaryPrefixEnds(source.prefixEvents, source.prefixBoundaries)
	mapped := ends[:0]
	for _, end := range ends {
		if !source.prefixBoundaries[end-1].IsZero() {
			mapped = append(mapped, end)
		}
	}
	return mapped
}

// projectMinimumToolGroup tries the complete group that is preventing any
// progress, rather than projecting payloads from later groups. The first
// probe keeps all tool lines but omits their eligible payloads. If it fits,
// retain it and try only two retention caps: half, then a larger or smaller
// cap depending on whether half fit.
func (s *sessionSummarizer) projectMinimumToolGroup(
	ctx context.Context, source *summarySource, budget int,
) (*model.Request, error) {
	ends := mappedToolProjectionEnds(source)
	if len(ends) == 0 {
		return nil, nil
	}
	prefix := summaryToolProjectionPrefix(source, ends[0])
	candidates := summaryToolProjections(&prefix)
	if len(candidates) == 0 {
		return nil, nil
	}

	var best *model.Request
	var projected summarySource
	low, high := 0, candidates[0].keep-1
	for trial := 0; trial < 3 && low <= high; trial++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		keep := 0
		if trial > 0 {
			keep = low + (high-low)/2
		}
		texts := append([]string(nil), prefix.prefixTexts...)
		kept := projectionKeeps(&prefix, len(candidates))
		for _, candidate := range candidates {
			if candidate.keep > keep {
				texts[candidate.index] = s.renderToolProjection(&prefix, candidate, keep)
				kept[candidate.index] = keep
			}
		}
		input := prefix.input
		input.conversationText = joinSummaryEventTexts(texts)
		request, err := s.buildBoundedStandaloneSummaryRequest(ctx, input, budget)
		var large *summarySourceTooLargeError
		if errors.As(err, &large) {
			if trial == 0 {
				source.projectedMinTokens = large.sourceTokens
			}
			high = keep - 1
			continue
		}
		if err != nil {
			return nil, err
		}
		best = request
		projected = prefix
		projected.input, projected.prefixTexts, projected.projectedToolKeep = input, texts, kept
		low = keep + 1
	}
	if best != nil {
		*source = projected
	}
	return best, nil
}

func summaryToolProjectionPrefix(source *summarySource, end int) summarySource {
	prefix := *source
	prefix.prefixEvents = prefix.prefixEvents[:end]
	prefix.prefixTexts = prefix.prefixTexts[:end]
	prefix.prefixBoundaries = prefix.prefixBoundaries[:end]
	prefix.boundary = prefix.prefixBoundaries[end-1]
	return prefix
}

func projectionKeeps(source *summarySource, candidates int) map[int]int {
	kept := make(map[int]int, len(source.projectedToolKeep)+candidates)
	for index, count := range source.projectedToolKeep {
		if index < len(source.prefixEvents) {
			kept[index] = count
		}
	}
	return kept
}

func (s *sessionSummarizer) renderToolProjection(
	source *summarySource, candidate summaryToolProjection, keep int,
) string {
	evt := source.prefixEvents[candidate.index]
	response := *evt.Response
	response.Choices = []model.Choice{response.Choices[0]}
	evt.Response = &response
	response.Choices[0].Message.Content = projectSummaryToolText(candidate.content, keep)
	// Keep author, tool name and all other transcript formatting intact.
	return s.extractConversationText([]event.Event{evt})
}

func (s *sessionSummarizer) projectToolResultsThrough(
	ctx context.Context, source *summarySource, budget, end int, measureMin bool,
) (*model.Request, error) {
	// Leave an incomplete final turn raw, just as the normal safe-prefix
	// path does. This copy is discarded if no candidate fits.
	candidateSource := summaryToolProjectionPrefix(source, end)
	candidates := summaryToolProjections(&candidateSource)
	if len(candidates) == 0 {
		return nil, nil
	}

	// If leaving an incomplete tail raw already makes this prefix fit,
	// shortening a tool result cannot advance its checkpoint any further.
	// Require the previous summary to fit as well: this probe should not
	// trade its text for a verbatim tool result.
	if end < len(source.prefixEvents) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		candidateSource.input.conversationText = joinSummaryEventTexts(candidateSource.prefixTexts)
		request, err := s.buildStandaloneSummaryRequest(candidateSource.input)
		if err != nil {
			return nil, err
		}
		fits, err := summaryRequestFits(ctx, request, budget)
		if err != nil {
			return nil, err
		}
		if fits {
			candidateSource.projectedToolKeep = projectionKeeps(&candidateSource, 0)
			*source = candidateSource
			return request, nil
		}
	}

	texts := append([]string(nil), candidateSource.prefixTexts...)
	kept := projectionKeeps(&candidateSource, len(candidates))
	for i, candidate := range candidates {
		if i == maxSummaryToolProjectionCandidates {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		try := func(keep int) (*model.Request, summaryPromptInput, error) {
			texts[candidate.index] = s.renderToolProjection(&candidateSource, candidate, keep)
			input := summaryPromptInput{
				conversationText: joinSummaryEventTexts(texts),
				previousSummary:  source.input.previousSummary,
			}
			request, err := s.buildBoundedStandaloneSummaryRequest(ctx, input, budget)
			var large *summarySourceTooLargeError
			if errors.As(err, &large) {
				if measureMin && keep == 0 {
					source.projectedMinTokens = large.sourceTokens
				}
				return nil, input, nil
			}
			return request, input, err
		}
		request, input, err := try(0)
		if err != nil {
			return nil, err
		}
		kept[candidate.index] = 0
		if request == nil {
			continue
		}
		bestRequest, bestInput, bestText, bestKeep := request, input, texts[candidate.index], 0
		// Each tested candidate must fit the actual locally rendered input.
		// The search is bounded; tokenization need not be perfectly monotone.
		low, high := 1, candidate.keep-1
		for trial := 0; trial < maxSummaryToolProjectionTrials && low <= high; trial++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			mid := low + (high-low)/2
			request, input, err := try(mid)
			if err != nil {
				return nil, err
			}
			if request == nil {
				high = mid - 1
				continue
			}
			bestRequest, bestInput, bestText, bestKeep = request, input, texts[candidate.index], mid
			low = mid + 1
		}
		texts[candidate.index], kept[candidate.index] = bestText, bestKeep
		candidateSource.input, candidateSource.prefixTexts, candidateSource.projectedToolKeep = bestInput, texts, kept
		*source = candidateSource
		return bestRequest, nil
	}
	return nil, nil
}

func summaryToolProjections(source *summarySource) []summaryToolProjection {
	calls, results := make(map[string]int), make(map[string]int)
	for _, event := range source.prefixEvents {
		for _, id := range summaryToolCallIDs(event.Response) {
			calls[id]++
		}
		for _, id := range summaryToolResultIDs(event.Response) {
			results[id]++
		}
	}
	var candidates []summaryToolProjection
	for i, event := range source.prefixEvents {
		if event.Response == nil || event.Response.IsPartial || len(event.Response.Choices) != 1 {
			continue
		}
		msg := event.Response.Choices[0].Message
		if !isPlainToolProjection(msg) || calls[msg.ToolID] != 1 || results[msg.ToolID] != 1 {
			continue
		}
		content := strings.TrimSpace(msg.Content)
		if !utf8.ValidString(content) || len(content) <= len(summaryToolPayloadOmitted) {
			continue
		}
		keep := utf8.RuneCountInString(content)
		if previous, ok := source.projectedToolKeep[i]; ok {
			keep = previous
		}
		if keep > 0 {
			candidates = append(candidates, summaryToolProjection{i, content, keep})
		}
	}
	// Within the same class of raw tool results, first try the largest
	// remaining payload to minimize the number of records touched. Stable
	// order preserves earlier work when two candidates have the same size.
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].keep > candidates[j].keep })
	return candidates
}

func isPlainToolProjection(m model.Message) bool {
	return m.Role == model.RoleTool && m.ToolID != "" && len(m.ContentParts) == 0 && m.ProviderData == nil &&
		len(m.ToolCalls) == 0 && m.ReasoningContent == "" && m.ReasoningSignature == ""
}

func projectSummaryToolText(text string, keep int) string {
	if keep <= 0 {
		return summaryToolPayloadOmitted
	}
	head, tail := 0, len(text)
	for n := (keep + 1) / 2; n > 0 && head < tail; n-- {
		_, width := utf8.DecodeRuneInString(text[head:])
		head += width
	}
	for n := keep / 2; n > 0 && tail > head; n-- {
		_, width := utf8.DecodeLastRuneInString(text[:tail])
		tail -= width
	}
	return text[:head] + "\n" + summaryToolMiddleOmitted + "\n" + text[tail:]
}
