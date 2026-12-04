//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package toolsearch

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolsearch/lexical"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// toolMetadata caches the reusable ranking document and the original description
// surfaced in search results.
type toolMetadata struct {
	Description string
	document    lexical.Document
}

// searchRequest is the normalized, pre-parsed view of toolSearchInput used by
// the internal routing layer. Grouping the fields keeps resolveSelection and
// searchToolsByEmbedding signatures short and lets callers compute the derived
// flags (isSelect / hasQuery) once at the entry point.
type searchRequest struct {
	namespace  string
	toolNames  []string
	queries    []string
	maxResults int
}

// isSelect reports whether the caller asked for exact tool names.
func (r searchRequest) isSelect() bool { return len(r.toolNames) > 0 }

// hasQuery reports whether the caller provided keyword queries.
func (r searchRequest) hasQuery() bool { return len(r.queries) > 0 }

// toolSearchInput is the argument schema for the tool_search function tool.
type toolSearchInput struct {
	ToolNames  []string `json:"tool_names,omitempty" jsonschema:"description=Exact, fully-qualified tool name(s), e.g. [\"create_image\",\"mcp__git__commit\"].  Do NOT pass partial names, descriptions, or keywords here — use queries for those. Prefer this over queries when the catalog shows a matching name."`
	Queries    []string `json:"queries,omitempty" jsonschema:"description=Keyword search terms; each element is ONE atomic concept (entity/domain noun), OR-combined across elements. Include both Chinese and English for a concept, e.g. [\"获取时间\",\"get time\"]. Prefix '+' to require a term. Distinctive nouns usually rank better than generic verbs like get/list/update."`
	Namespace  string   `json:"namespace,omitempty" jsonschema:"description=Catalog toolbox scoping a keyword search to one domain. Leave empty to search every toolbox."`
	MaxResults int      `json:"max_results,omitempty" jsonschema:"description=Cap on keyword-search results (default 5, max 10). Extra matches are returned as name-only additional_candidates."`
}

// searchTools is the entry point for the tool_search function tool.
// Argument routing lives in resolveSelection.
func (p *Plugin) searchTools(ctx context.Context, input toolSearchInput) (string, error) {
	maxResults := input.MaxResults
	// The maxMaxResults ceiling guards only the value the model supplies at
	// runtime; it is applied before the default fallback so a developer's
	// explicit WithMaxResults(n) is a deliberate choice and honored as-is.
	if maxResults > maxMaxResults {
		maxResults = maxMaxResults
	}
	if maxResults <= 0 {
		maxResults = p.maxResults
	}

	req := searchRequest{
		namespace:  strings.TrimSpace(input.Namespace),
		toolNames:  trimNonEmpty(input.ToolNames),
		queries:    trimNonEmpty(input.Queries),
		maxResults: maxResults,
	}

	// Materialize MCP servers before the index is read: exact-name load lists
	// the owning servers, a namespace search lists that server, otherwise all.
	switch {
	case req.isSelect():
		p.materializeByToolNames(ctx, req.toolNames)
	case req.namespace != "":
		p.materializeNamespace(ctx, req.namespace)
	default:
		p.materializeAllMCP(ctx)
	}

	// Fetch all deferred-tool permissions once for result filtering.
	allAllowed := p.allDeferredPermissions(ctx)

	// Capture the set already loaded before this call, used to flag
	// already_loaded in the result.
	inv, hasInv := agent.InvocationFromContext(ctx)
	var previouslyLoaded map[string]struct{}
	if hasInv && inv != nil {
		previouslyLoaded = toStringSet(p.loadDiscoveredTools(ctx, inv))
	}

	var (
		selectedTools, overflow []string
		errPayload              string
	)
	// Embedding path: when a SemanticToolIndex is configured
	// (WithSemanticToolIndex) and the model issued a keyword query, rank
	// deferred tools by semantic (vector) similarity instead of the built-in
	// keyword text matching. Exact tool_names loads and namespace-only
	// listings keep the deterministic index path.
	useEmbedding := p.semanticIndex != nil && !req.isSelect() && req.hasQuery()
	if useEmbedding {
		var err error
		selectedTools, overflow, errPayload, err = p.searchToolsByEmbedding(ctx, req, allAllowed)
		if err != nil {
			if !p.embeddingFailOpen {
				return "", err
			}
			// fail-open: fall back to keyword matching so tools stay reachable.
			log.WarnfContext(ctx, "[%s] embedding search failed, falling back to keyword search: %v", p.name, err)
			useEmbedding = false
		}
	}
	if !useEmbedding {
		// Resolve under a single read lock; overflow are matches beyond maxResults.
		// Permissions are enforced inside the selection phase so denied tools
		// never consume max_results slots ahead of allowed tools.
		selectedTools, overflow, errPayload = p.resolveSelection(req, allAllowed)
	}
	if errPayload != "" {
		return errPayload, nil
	}

	// Accumulate into session state.
	if hasInv && inv != nil {
		p.appendDiscoveredTools(ctx, inv, selectedTools)
		log.InfofContext(ctx, "[%s] tool_search namespace=%q queries=%s toolNames=%s found=%s",
			p.name, req.namespace, strings.Join(req.queries, "|"), strings.Join(req.toolNames, "|"), strings.Join(selectedTools, "|"))
	}
	return p.formatSearchResult(selectedTools, overflow, previouslyLoaded), nil
}

// resolveSelection routes the request under a single p.mu read lock:
//   - tool_names → cross-namespace exact load;
//   - namespace + queries → keyword search inside that toolbox;
//   - namespace only → list every tool in that toolbox (capped);
//   - queries only → global keyword search with per-namespace bias;
//   - unknown namespace → returns a JSON error payload with the catalog.
//
// Returns selected tools (loaded with full schemas), an overflow list surfaced
// as name-only additional_candidates, or errPayload on validation failure.
func (p *Plugin) resolveSelection(
	req searchRequest,
	allAllowed map[string]bool,
) (selected, overflow []string, errPayload string) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	// tool_names is name-anchored, so namespace validation is skipped.
	if !req.isSelect() {
		if errPayload := p.validateNamespace(req.namespace); errPayload != "" {
			return nil, nil, errPayload
		}
	}

	switch {
	case req.isSelect():
		// Exact-name loads have no overflow: every resolved name is loaded.
		return p.selectToolsByName(req.toolNames, allAllowed), nil, ""
	case req.namespace != "" && !req.hasQuery():
		sel, of := p.listNamespaceTools(req.namespace, req.maxResults, allAllowed)
		return sel, of, ""
	default:
		sel, of := p.searchToolsByQueries(req.namespace, req.queries, req.maxResults, allAllowed)
		return sel, of, ""
	}
}

// selectToolsByName resolves exact tool names to their canonical form, dropping
// blanks, unknown names, duplicates, and permission-denied deferred tools.
// Matching is case-insensitive across all namespaces. The caller must hold p.mu
// (read).
func (p *Plugin) selectToolsByName(names []string, allAllowed map[string]bool) []string {
	seen := make(map[string]struct{}, len(names))
	result := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		canonical, ok := p.nameByLower[strings.ToLower(name)]
		if !ok {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		// Permission check for deferred tools; preset tools pass through.
		if allAllowed != nil {
			if _, isDeferred := p.deferredNames[canonical]; isDeferred && !allAllowed[canonical] {
				continue
			}
		}
		seen[canonical] = struct{}{}
		result = append(result, canonical)
	}
	return result
}

// listNamespaceTools returns every tool in the given namespace that the caller
// is permitted to use, sorted by name. The first maxResults are loaded; any
// beyond that are returned as overflow (name-only additional_candidates).
// Supports the "namespace=X, no query" scan mode. The caller must hold p.mu
// (read).
func (p *Plugin) listNamespaceTools(namespace string, maxResults int, allAllowed map[string]bool) (selected, overflow []string) {
	box, ok := p.toolboxByName[namespace]
	if !ok || box == nil {
		return nil, nil
	}
	names := make([]string, 0, len(box.toolNames))
	for name := range box.toolNames {
		if allAllowed != nil && !allAllowed[name] {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return splitByCap(names, maxResults)
}

// splitByCap splits an ordered list into the first maxResults entries and the
// remainder. A non-positive maxResults keeps everything in selected.
func splitByCap(names []string, maxResults int) (selected, overflow []string) {
	if maxResults > 0 && len(names) > maxResults {
		return names[:maxResults], names[maxResults:]
	}
	return names, nil
}

// searchToolsByQueries ranks scoped, permitted tools by their best query
// score, optional namespace bonus, name-part count, and name. The caller must
// hold p.mu (read).
func (p *Plugin) searchToolsByQueries(namespace string, queries []string, maxResults int, allAllowed map[string]bool) (selected, overflow []string) {
	candidates := p.deferredNames
	if namespace != "" {
		box := p.toolboxByName[namespace]
		if box == nil {
			return nil, nil
		}
		candidates = box.toolNames
	}
	if len(queries) == 0 || len(candidates) == 0 {
		return nil, nil
	}

	exactNames, prepared, exactName := p.prepareKeywordQueries(candidates, queries, allAllowed)
	if exactName != "" {
		if p.exactNameAbstained(exactName, queries) {
			return nil, nil
		}
		return []string{exactName}, nil
	}

	// Tools with the same score and part count share a rank. This keeps
	// allocation proportional to actual hits and avoids repeating those two
	// values for every tool in a dense result.
	type rank struct{ score, parts int }
	groups := make(map[rank][]string)
	var ranks []rank
	total := 0
	namespaceBias := newNamespaceBias(namespace, queries, p)
	addHit := func(name string, doc *lexical.Document, score int) {
		score += namespaceBias(name)
		key := rank{score: score, parts: doc.NamePartCount()}
		if len(groups[key]) == 0 {
			ranks = append(ranks, key)
		}
		groups[key] = append(groups[key], name)
		total++
	}
	p.visitKeywordHits(candidates, exactNames, prepared, allAllowed, addHit)
	if len(ranks) == 0 {
		return nil, nil
	}

	if decider := p.effectiveAbstentionDecider(); decider != nil {
		scored := make([]ScoredCandidate, 0, total)
		for _, key := range ranks {
			for _, name := range groups[key] {
				desc := ""
				if meta := p.metaByName[name]; meta != nil {
					desc = meta.Description
				}
				scored = append(scored, ScoredCandidate{
					Name:        name,
					Score:       float64(key.score),
					Description: desc,
				})
			}
		}
		decided := decider.ApplyAbstention(scored, queries)
		if len(decided) == 0 {
			return nil, nil
		}
		allowed := make(map[string]struct{}, len(decided))
		for _, c := range decided {
			allowed[c.Name] = struct{}{}
		}
		groups, ranks, total = filterGroupedNames(groups, ranks, allowed)
		if len(ranks) == 0 {
			return nil, nil
		}
	}
	if len(ranks) == 1 {
		names := groups[ranks[0]]
		sort.Strings(names)
		return splitByCap(names, maxResults)
	}
	sort.Slice(ranks, func(i, j int) bool {
		if ranks[i].score != ranks[j].score {
			return ranks[i].score > ranks[j].score
		}
		return ranks[i].parts < ranks[j].parts
	})
	ranked := make([]string, 0, total)
	for _, key := range ranks {
		names := groups[key]
		sort.Strings(names)
		ranked = append(ranked, names...)
	}
	return splitByCap(ranked, maxResults)
}

// filterGroupedNames keeps only the names present in allowed from a rank-grouped
// keyword result, preserving rank order and dropping empty groups. It is the
// shared post-abstention filter for grouped search results.
func filterGroupedNames[K comparable, G ~map[K][]string](
	groups G,
	ranks []K,
	allowed map[string]struct{},
) (G, []K, int) {
	keptGroups := make(map[K][]string, len(groups))
	filteredRanks := make([]K, 0, len(ranks))
	total := 0
	for _, key := range ranks {
		kept := make([]string, 0, len(groups[key]))
		for _, name := range groups[key] {
			if _, ok := allowed[name]; ok {
				kept = append(kept, name)
				total++
			}
		}
		if len(kept) == 0 {
			continue
		}
		keptGroups[key] = kept
		filteredRanks = append(filteredRanks, key)
	}
	return G(keptGroups), filteredRanks, total
}

// exactNameAbstained reports whether the configured abstention decider rejects
// a single-query exact tool-name match. The tool_names loading path is not a
// query and stays un-gated.
func (p *Plugin) exactNameAbstained(exactName string, queries []string) bool {
	decider := p.effectiveAbstentionDecider()
	if decider == nil {
		return false
	}
	desc := ""
	if meta := p.metaByName[exactName]; meta != nil {
		desc = meta.Description
	}
	decided := decider.ApplyAbstention(
		[]ScoredCandidate{{Name: exactName, Score: 1, Description: desc}},
		queries,
	)
	return len(decided) == 0
}

// prepareKeywordQueries separates exact names from queries that need lexical
// scoring. A single permitted exact match can bypass the catalog scan.
func (p *Plugin) prepareKeywordQueries(
	candidates map[string]struct{},
	queries []string,
	allAllowed map[string]bool,
) (exactNames map[string]struct{}, prepared []lexical.Query, exactName string) {
	for _, raw := range queries {
		query := strings.TrimSpace(raw)
		if query == "" {
			continue
		}
		if name, ok := p.nameByLower[strings.ToLower(query)]; ok {
			if _, inScope := candidates[name]; inScope && (allAllowed == nil || allAllowed[name]) {
				// One exact name needs neither a catalog walk nor tie-breaking.
				if len(queries) == 1 {
					return nil, nil, name
				}
				if exactNames == nil {
					exactNames = make(map[string]struct{})
				}
				exactNames[name] = struct{}{}
				continue
			}
		}
		// A canonical name that is denied or outside the namespace does not
		// shadow ordinary keyword matches.
		if query, ok := lexical.ParseQuery(query); ok {
			prepared = append(prepared, query)
		}
	}
	return exactNames, prepared, ""
}

// visitKeywordHits emits each permitted match with its highest query score.
func (p *Plugin) visitKeywordHits(
	candidates, exactNames map[string]struct{},
	prepared []lexical.Query,
	allAllowed map[string]bool,
	addHit func(string, *lexical.Document, int),
) {
	if len(prepared) == 0 {
		for name := range exactNames {
			addHit(name, &p.metaByName[name].document, exactNameScore)
		}
	} else {
		for name := range candidates {
			if allAllowed != nil && !allAllowed[name] {
				continue
			}
			meta := p.metaByName[name]
			if meta == nil {
				continue
			}
			best := 0
			if _, exact := exactNames[name]; exact {
				best = exactNameScore
			}
			for i := range prepared {
				if score := prepared[i].Score(&meta.document); score > best {
					best = score
				}
			}
			if best > 0 {
				addHit(name, &meta.document, best)
			}
		}
	}
}

// namespaceBias returns a function computing the cross-namespace ranking bias
// for one keyword hit. Cross-namespace searches add the toolbox's query-term
// score to each of its tools, so a namespace whose description matches the
// query ranks its tools above unrelated namespaces; scoped searches apply no
// bias. Each namespace's bias is computed once per search and cached.
func newNamespaceBias(namespace string, queries []string, p *Plugin) func(string) int {
	if namespace != "" || p.isDefaultOnly() {
		return func(string) int { return 0 }
	}
	var terms []lexical.Term
	scores := make(map[string]int)
	return func(toolName string) int {
		ns := p.namespaceByTool[toolName]
		if ns == defaultNamespace {
			return 0
		}
		bias, scored := scores[ns]
		if !scored {
			bias = p.scoreNamespace(ns, queries, &terms)
			scores[ns] = bias
		}
		return bias
	}
}

// scoreNamespace counts distinct query terms matching a toolbox description.
func (p *Plugin) scoreNamespace(namespace string, queries []string, terms *[]lexical.Term) int {
	box := p.toolboxByName[namespace]
	if box == nil || box.description == "" {
		return 0
	}
	// Build the namespace terms only when an actual hit has a description
	// to match. Required compound tokens stay intact for the namespace bonus.
	if *terms == nil {
		seen := make(map[string]struct{})
		*terms = make([]lexical.Term, 0)
		for _, query := range queries {
			for _, token := range lexical.Tokenize(query) {
				if strings.HasPrefix(token, "+") && len(token) > 1 {
					token = token[1:]
				}
				if _, ok := seen[token]; !ok {
					seen[token] = struct{}{}
					*terms = append(*terms, lexical.CompileTerm(token))
				}
			}
		}
	}
	description := strings.ToLower(box.description)
	score := 0
	for _, term := range *terms {
		if term.Matches(description) {
			score++
		}
	}
	return score
}

// catalogEntry is one namespace summary in error payloads.
type catalogEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// validateNamespace reports a JSON error payload when a non-empty namespace is
// not in the toolbox catalog, and "" when the namespace is valid or validation
// does not apply (no toolboxes, or the legacy _default-only setup). The caller
// must hold p.mu (read).
func (p *Plugin) validateNamespace(namespace string) string {
	if namespace == "" || len(p.toolboxes) == 0 || p.isDefaultOnly() {
		return ""
	}
	if _, ok := p.toolboxByName[namespace]; ok {
		return ""
	}
	return p.formatNamespaceError(
		"unknown_namespace",
		fmt.Sprintf("Namespace %q is not in the toolbox catalog.", namespace),
		namespace,
	)
}

// formatNamespaceError renders a structured error when the model passes an
// invalid or missing namespace, including the catalog so the model can retry.
func (p *Plugin) formatNamespaceError(status, message, badNamespace string) string {
	cat := make([]catalogEntry, 0, len(p.toolboxes))
	for _, box := range p.toolboxes {
		if box.name == defaultNamespace {
			continue
		}
		cat = append(cat, catalogEntry{Name: box.name, Description: box.description})
	}
	result := struct {
		Status    string         `json:"status"`
		Message   string         `json:"message"`
		Namespace string         `json:"namespace,omitempty"`
		Catalog   []catalogEntry `json:"catalog"`
	}{
		Status:    status,
		Message:   message,
		Namespace: badNamespace,
		Catalog:   cat,
	}
	data, _ := json.Marshal(result)
	return string(data)
}

// toolSummary describes a matched tool. already_loaded=true tells the model it
// was loaded earlier in this conversation and should be called directly.
//
// InputSchema is populated only in DispatchToolCalls mode: since the loaded
// tool is not advertised as an individual function, the model needs its schema
// here to build the call_tool "params".
type toolSummary struct {
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	InputSchema   *tool.Schema `json:"input_schema,omitempty"`
	AlreadyLoaded bool         `json:"already_loaded,omitempty"`
}

// formatSearchResult formats search results as JSON:
//   - tools: entries callable after this search, each carrying already_loaded;
//   - additional_candidates: lower-ranked, name-only overflow the model may
//     load via tool_names instead of re-searching;
//   - status: a short instruction line for the model.
func (p *Plugin) formatSearchResult(
	tools, overflow []string,
	previouslyLoaded map[string]struct{},
) string {
	summaries := make([]toolSummary, 0, len(tools))
	allAlreadyLoaded := len(tools) > 0
	anyAlreadyLoaded := false
	p.mu.RLock()
	for _, name := range tools {
		desc := ""
		if meta, ok := p.metaByName[name]; ok {
			desc = meta.Description
		}
		_, loaded := previouslyLoaded[name]
		if loaded {
			anyAlreadyLoaded = true
		} else {
			allAlreadyLoaded = false
		}
		summary := toolSummary{Name: name, Description: desc, AlreadyLoaded: loaded}
		// In DispatchToolCalls mode the loaded tool is not advertised as an
		// individual function, so surface its input schema here for building
		// call_tool params.
		if p.invocationMode == DispatchToolCalls {
			if t, ok := p.toolsByName[name]; ok && t != nil {
				if decl := t.Declaration(); decl != nil {
					summary.InputSchema = decl.InputSchema
				}
			}
		}
		summaries = append(summaries, summary)
	}
	p.mu.RUnlock()

	var status string
	if p.invocationMode == DispatchToolCalls {
		switch {
		case len(tools) == 0:
			status = "No matches. Try different keywords, another namespace, or tool_names."
		case allAlreadyLoaded:
			status = "All matches were loaded earlier — invoke them with call_tool using their input_schema."
		case anyAlreadyLoaded:
			status = "Tools loaded. Invoke each with call_tool (tool_name + params matching its input_schema); entries with already_loaded=true were loaded earlier."
		default:
			status = "Tools loaded — invoke each with call_tool (tool_name + params matching its input_schema)."
		}
	} else {
		switch {
		case len(tools) == 0:
			status = "No matches. Try different keywords, another namespace, or tool_names."
		case allAlreadyLoaded:
			status = "All matches were loaded earlier — call them directly."
		case anyAlreadyLoaded:
			status = "Tools loaded. Entries with already_loaded=true were loaded earlier — call them directly."
		default:
			status = "Tools loaded — call them directly."
		}
	}
	if len(overflow) > 0 {
		status += " More matches in additional_candidates; load one with tool_names instead of re-searching."
	}

	result := struct {
		Status               string        `json:"status"`
		Tools                []toolSummary `json:"tools"`
		AdditionalCandidates []string      `json:"additional_candidates,omitempty"`
	}{
		Status:               status,
		Tools:                summaries,
		AdditionalCandidates: overflow,
	}
	data, _ := json.Marshal(result)
	return string(data)
}
