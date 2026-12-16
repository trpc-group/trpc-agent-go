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
	if !source.allowToolProjection || !source.hasBoundary ||
		len(source.prefixEvents) != len(source.prefixTexts) ||
		len(source.prefixEvents) != len(source.prefixBoundaries) {
		return nil, nil
	}
	ends := safeSummaryPrefixEnds(source.prefixEvents, source.prefixBoundaries)
	mapped := ends[:0]
	for _, end := range ends {
		if !source.prefixBoundaries[end-1].IsZero() {
			mapped = append(mapped, end)
		}
	}
	if len(mapped) == 0 {
		return nil, nil
	}
	last, first := mapped[len(mapped)-1], mapped[0]
	request, err := s.projectToolResultsThrough(ctx, source, budget, last, first == last)
	if err != nil || request != nil || first == last {
		return request, err
	}
	// Ordinary safe prefix cannot progress when the first complete group
	// itself has an oversized tool result. Try that group as a final bounded
	// fallback, leaving every later event raw.
	return s.projectToolResultsThrough(ctx, source, budget, first, true)
}

func (s *sessionSummarizer) projectToolResultsThrough(
	ctx context.Context, source *summarySource, budget, end int, measureMin bool,
) (*model.Request, error) {
	// Leave an incomplete final turn raw, just as the normal safe-prefix
	// path does. This copy is discarded if no candidate fits.
	candidateSource := *source
	candidateSource.prefixEvents = source.prefixEvents[:end]
	candidateSource.prefixTexts = source.prefixTexts[:end]
	candidateSource.prefixBoundaries = source.prefixBoundaries[:end]
	candidateSource.boundary = candidateSource.prefixBoundaries[end-1]
	candidates := summaryToolProjections(&candidateSource)
	if len(candidates) == 0 {
		return nil, nil
	}

	texts := append([]string(nil), candidateSource.prefixTexts...)
	kept := make(map[int]int, len(source.projectedToolKeep)+len(candidates))
	for index, count := range source.projectedToolKeep {
		if index < end {
			kept[index] = count
		}
	}
	for i, candidate := range candidates {
		if i == maxSummaryToolProjectionCandidates {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		evt := source.prefixEvents[candidate.index]
		response := *evt.Response
		response.Choices = append([]model.Choice(nil), response.Choices...)
		evt.Response = &response
		base := response.Choices[0].Message
		try := func(keep int) (*model.Request, summaryPromptInput, error) {
			message := base
			message.Content = projectSummaryToolText(candidate.content, keep)
			response.Choices[0].Message = message
			// Invoke the original default formatter on the cloned event, so
			// author/name/format and all other transcript lines remain intact.
			texts[candidate.index] = s.extractConversationText([]event.Event{evt})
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
