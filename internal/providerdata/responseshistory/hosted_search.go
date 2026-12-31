//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responseshistory

import "math"

// FilterHostedSearchTools clears Tools in place for unfinished server searches
// in one response. It preserves all raw records and their arrival order.
// A shared call_id pairs a call with its result. An item ID identifies
// copies of the same record, even if only one copy includes the call_id.
// When a response has failures, an output with neither ID needs a
// successful preceding call to supply tools.
func FilterHostedSearchTools(items []Item) {
	if !hasUnfinishedSearch(items) {
		return
	}
	searches := indexHostedSearches(items)
	pairHostedSearches(items, searches)
	for i, search := range searches {
		if search != nil && search.blocked && items[i].Type == ToolSearchOutput {
			items[i].Tools = nil
		}
	}
}

func hasUnfinishedSearch(items []Item) bool {
	for i := range items {
		if items[i].isHostedSearch() && items[i].hasUnfinishedStatus() {
			return true
		}
	}
	return false
}

func (item *Item) isHostedSearch() bool {
	return item.Execution == "server" && (item.Type == ToolSearchCall || item.Type == ToolSearchOutput)
}

// All copies share one decision. Without a shared call_id, a call and
// its result start as separate entries until matched in arrival order.
type hostedSearch struct {
	hasCallID bool
	call      *Item
	hasOutput bool
	blocked   bool
}

type hostedItemID struct {
	kind, id string
}

func indexHostedSearches(items []Item) []*hostedSearch {
	// Learn every link before matching. A later copy may supply a missing
	// call_id or report a failure that also applies to earlier copies.
	byCall := make(map[string]*hostedSearch)
	byItem := make(map[hostedItemID]*hostedSearch)
	for i := range items {
		item := &items[i]
		if !item.isHostedSearch() || item.CallID == "" {
			continue
		}
		search := byCall[item.CallID]
		if search == nil {
			search = &hostedSearch{hasCallID: true}
			byCall[item.CallID] = search
		}
		if item.ID != "" {
			key := hostedItemID{item.Type, item.ID}
			if prior := byItem[key]; prior != nil && prior != search {
				// Conflicting call IDs cannot establish a successful search.
				prior.blocked, search.blocked = true, true
			}
			byItem[key] = search
		}
	}

	searches := make([]*hostedSearch, len(items))
	for i := range items {
		item := &items[i]
		if !item.isHostedSearch() {
			continue
		}
		key := hostedItemID{item.Type, item.ID}
		search := byCall[item.CallID]
		if search == nil {
			search = byItem[key]
		}
		if search == nil {
			search = &hostedSearch{}
			if item.ID != "" {
				byItem[key] = search
			}
		}
		searches[i] = search
		search.blocked = search.blocked || item.hasUnfinishedStatus()
		if item.Type == ToolSearchCall && search.call == nil {
			search.call = item
		}
		if item.Type == ToolSearchOutput {
			search.hasOutput = true
		}
	}
	return searches
}

func pendingHostedCalls(items []Item, searches []*hostedSearch) (named, unnamed hostedCalls) {
	// Reserve exact pairs. Only the first copy of each remaining call
	// participates in ordered matching.
	for i, search := range searches {
		if search == nil || search.hasOutput || search.call != &items[i] {
			continue
		}
		queue := &unnamed
		if search.hasCallID {
			queue = &named
		}
		queue.calls = append(queue.calls, i)
		if search.blocked {
			queue.failures = append(queue.failures, i)
		}
	}
	return named, unnamed
}

func pairHostedSearches(items []Item, searches []*hostedSearch) {
	named, unnamed := pendingHostedCalls(items, searches)
	var anonymousFailure bool
	for i, search := range searches {
		if search == nil {
			continue
		}
		if search.call != nil {
			if !search.hasOutput && search.call == &items[i] {
				anonymousFailure = false
			}
			continue
		}
		anonymous := !search.hasCallID && items[i].ID == ""
		if anonymous && anonymousFailure {
			// A different encoding does not prove a new search occurred.
			// Leave pending calls available for distinct results.
			search.blocked = true
			continue
		}

		call, possibleFailure := search.takePreceding(i, &named, &unnamed)
		if call < 0 {
			// An early output cannot consume a future call. In a response
			// with failures, a standalone output needs its own identity.
			search.blocked = search.blocked || possibleFailure || anonymous || anonymousFailure
		} else {
			matched := searches[call]
			// An unidentifiable copy could have shifted the queue. Do not
			// trust order alone if a compatible failed call is pending.
			unidentified := anonymous || !matched.hasCallID && matched.call.ID == ""
			search.blocked = search.blocked || matched.blocked || unidentified && possibleFailure
			search.call = matched.call
		}
		if anonymous && search.blocked {
			anonymousFailure = true
		}
	}
}

// Both lists refer to positions in the same response, in arrival order.
type hostedCalls struct {
	calls, failures []int
}

// takePreceding consumes the earliest compatible preceding call and reports
// whether any compatible pending call failed. With no preceding call, a
// later failure can still explain an early output.
func (search *hostedSearch) takePreceding(i int, named, unnamed *hostedCalls) (int, bool) {
	// Different explicit call IDs cannot match.
	queue := unnamed
	failure := firstIndex(unnamed.failures)
	if !search.hasCallID {
		failure = min(failure, firstIndex(named.failures))
		if firstIndex(named.calls) < firstIndex(unnamed.calls) {
			queue = named
		}
	}
	if firstIndex(queue.calls) >= i {
		return -1, failure != math.MaxInt
	}
	return queue.take(), failure < i
}

func firstIndex(indices []int) int {
	if len(indices) == 0 {
		return math.MaxInt
	}
	return indices[0]
}

func (c *hostedCalls) take() int {
	call := c.calls[0]
	c.calls = c.calls[1:]
	if firstIndex(c.failures) == call {
		c.failures = c.failures[1:]
	}
	return call
}
