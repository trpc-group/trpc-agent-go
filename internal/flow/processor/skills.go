//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"go.opentelemetry.io/otel/attribute"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/contextusage"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonutils"
	"trpc.group/trpc-go/trpc-agent-go/internal/skillprofile"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/skill"
)

const (
	skillsOverviewHeader = "Available skills:"

	skillsCapabilityHeader = "Skill tool availability:"

	skillsToolingGuidanceHeader = "Tooling and workspace guidance:"

	skillRootsHeader = "Skill roots:"
	skillDirLabel    = "Skill dir: "
	skillFileLabel   = "Skill file: "

	// SkillLoadModeOnce injects loaded skill content for the next model
	// request, then offloads it from session state.
	SkillLoadModeOnce = "once"
	// SkillLoadModeTurn keeps loaded skill content available for all model
	// requests within the current invocation, and offloads it when the next
	// invocation begins.
	SkillLoadModeTurn = "turn"
	// SkillLoadModeSession keeps loaded skill content available across
	// invocations until cleared or the session expires.
	SkillLoadModeSession = "session"

	defaultSkillLoadMode = SkillLoadModeTurn
)

var skillOverviewStopwords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "into": {},
	"this": {}, "that": {}, "your": {}, "you": {}, "must": {}, "should": {},
	"need": {}, "task": {}, "tasks": {}, "using": {}, "use": {}, "user": {},
	"final": {}, "json": {}, "file": {}, "files": {}, "output": {}, "result": {},
	"results": {}, "tool": {}, "tools": {}, "workspace": {}, "required": {},
	"include": {}, "save": {}, "write": {}, "create": {}, "build": {},
	"easy": {}, "medium": {}, "hard": {},
}

type skillsRequestProcessorOptions struct {
	capabilityGuidance *string
	protocolGuidance   *string
	toolingGuidance    *string
	loadMode           string
	toolResultMode     bool
	maxLoadedSkills    int
	maxOverviewSkills  int
	toolProfile        string
	toolFlags          skillprofile.Flags
	toolFlagsResolver  func(*agent.Invocation) skillprofile.Flags
	hasToolFlags       bool
	execToolsDisabled  bool
	repoResolver       func(context.Context, *agent.Invocation) skill.Repository
	loadStateDeltaHook func(context.Context, *agent.Invocation, *event.Event)
	directoryHints     bool
	filePathHints      bool
}

// SkillsRequestProcessorOption configures SkillsRequestProcessor.
type SkillsRequestProcessorOption func(*skillsRequestProcessorOptions)

// WithSkillLoadMode sets how long loaded skill bodies/docs remain
// available in the system prompt.
//
// Supported modes:
//   - SkillLoadModeTurn (default)
//   - SkillLoadModeOnce
//   - SkillLoadModeSession (legacy)
func WithSkillLoadMode(mode string) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.loadMode = mode
	}
}

// WithSkillsToolingGuidance overrides the tooling/workspace guidance
// block appended to the skills overview.
//
// Behavior:
//   - Not configured: use the built-in default guidance.
//   - Configured with empty string: omit both the tooling/workspace
//     guidance block and the capability disclosure block.
//   - Configured with non-empty string: append the provided text.
func WithSkillsToolingGuidance(
	guidance string,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		text := guidance
		o.toolingGuidance = &text
	}
}

// WithSkillsCapabilityGuidance overrides the capability disclosure block
// appended to the skills overview.
//
// Behavior:
//   - Not configured: use the built-in default disclosure.
//   - Configured with empty string: omit the capability block.
//   - Configured with non-empty string: append the provided text.
func WithSkillsCapabilityGuidance(
	guidance string,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		text := guidance
		o.capabilityGuidance = &text
	}
}

// WithSkillsProtocolGuidance overrides the full skill protocol block
// appended after the skills overview.
//
// Behavior:
//   - Not configured: use the built-in capability/tooling guidance flow.
//   - Configured with empty string: omit all built-in skill guidance.
//   - Configured with non-empty string: append the provided text and skip
//     the built-in capability/tooling guidance blocks.
func WithSkillsProtocolGuidance(
	guidance string,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		text := guidance
		o.protocolGuidance = &text
	}
}

// WithSkillsLoadedContentInToolResults enables an alternative injection
// mode where loaded SKILL.md bodies and selected docs are materialized
// into the corresponding tool result messages
// (skill_load / skill_select_docs) instead of being appended to the
// system prompt.
//
// This keeps the system prompt more stable for prompt caching while
// preserving the progressive disclosure behavior.
func WithSkillsLoadedContentInToolResults(
	enable bool,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.toolResultMode = enable
	}
}

// WithSkillToolProfile configures the registered skill tool profile so the
// processor can emit mode-appropriate guidance.
func WithSkillToolProfile(profile string) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.toolProfile = profile
	}
}

// WithSkillToolFlags configures the exact built-in skill tool capabilities so
// the processor can emit guidance that matches the final registered tool set.
func WithSkillToolFlags(flags skillprofile.Flags) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.toolFlags = flags
		o.hasToolFlags = true
	}
}

// WithSkillToolFlagsResolver sets an invocation-aware skill tool capability resolver.
func WithSkillToolFlagsResolver(
	resolver func(*agent.Invocation) skillprofile.Flags,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.toolFlagsResolver = resolver
	}
}

// WithSkillExecToolsDisabled tells the processor that skill_exec and its
// companion session tools were not registered (e.g. because the executor
// does not support interactive sessions).  The processor omits the
// corresponding guidance lines so the model is never taught to use tools
// it cannot call.
func WithSkillExecToolsDisabled() SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.execToolsDisabled = true
	}
}

// WithSkillsRepositoryResolver sets an invocation-aware repository resolver.
func WithSkillsRepositoryResolver(
	resolver func(context.Context, *agent.Invocation) skill.Repository,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.repoResolver = resolver
	}
}

// WithSkillLoadStateDeltaHook installs an internal hook that observes and may
// extend the state update produced for invocation-declared skill loads.
func WithSkillLoadStateDeltaHook(
	hook func(context.Context, *agent.Invocation, *event.Event),
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.loadStateDeltaHook = hook
	}
}

// WithMaxLoadedSkills caps how many skills remain "loaded" in session
// state.
//
// When max <= 0, no cap is applied (default behavior).
//
// When max > 0, the processor keeps at most max most-recently touched
// skills and offloads the rest by clearing their state keys.
func WithMaxLoadedSkills(max int) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.maxLoadedSkills = max
	}
}

// WithMaxOverviewSkills caps how many skill summaries (name +
// description) are rendered into the system-prompt overview.
//
// When max <= 0, no cap is applied (default behavior) and every skill
// summary is rendered.
//
// When max > 0 and the repository exposes more than max skills, only
// the first max are rendered with full descriptions. The remaining
// skill names are listed as a compact "Additional skills" tail so the
// agent can still discover them via skill_load. Truncation is
// deterministic — repository order is preserved, so tests and prompt
// caching stay stable.
//
// Use this when a large managed-skill library risks pushing the system
// prompt close to the model's context window. Capping the overview
// trades full per-skill context for a discovery-only tail of names.
func WithMaxOverviewSkills(max int) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.maxOverviewSkills = max
	}
}

// WithSkillsDirectoryHints exposes skill directory locators in the skills
// overview and in loaded skill materialization.
func WithSkillsDirectoryHints(
	enable bool,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.directoryHints = enable
	}
}

// WithSkillsFilePathHints exposes SKILL.md file locators in the skills
// overview and in loaded skill materialization.
func WithSkillsFilePathHints(
	enable bool,
) SkillsRequestProcessorOption {
	return func(o *skillsRequestProcessorOptions) {
		o.filePathHints = enable
	}
}

// SkillsRequestProcessor injects skill overviews and loaded contents.
//
// Behavior:
//   - Overview: injects names + descriptions (cheap).
//   - Loaded skills: inject full SKILL.md body.
//   - Docs: inject doc texts selected via state keys.
//
// State keys used (per agent, ephemeral):
//   - skill.LoadedKey(agentName, skillName) -> "1"
//   - skill.DocsKey(agentName, skillName) ->
//     "*" or JSON array of file names.
type SkillsRequestProcessor struct {
	repo               skill.Repository
	repoResolver       func(context.Context, *agent.Invocation) skill.Repository
	loadStateDeltaHook func(context.Context, *agent.Invocation, *event.Event)
	capabilityGuidance *string
	protocolGuidance   *string
	toolingGuidance    *string
	loadMode           string
	toolResultMode     bool
	maxLoadedSkills    int
	maxOverviewSkills  int
	toolFlags          skillprofile.Flags
	toolFlagsResolver  func(*agent.Invocation) skillprofile.Flags
	directoryHints     bool
	filePathHints      bool
}

const (
	skillsTurnInitStateKey         = "processor:skills:turn_init"
	skillsRequestedLoadsAppliedKey = "processor:skills:requested_loads_applied"
)

// NewSkillsRequestProcessor creates a processor instance.
func NewSkillsRequestProcessor(
	repo skill.Repository,
	opts ...SkillsRequestProcessorOption,
) *SkillsRequestProcessor {
	var options skillsRequestProcessorOptions
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(&options)
	}

	flags := options.toolFlags
	if !options.hasToolFlags {
		var err error
		flags, err = skillprofile.ResolveFlags(options.toolProfile, nil)
		if err != nil {
			flags = skillprofile.Flags{}
		}
	}
	if options.execToolsDisabled {
		flags = flags.WithoutInteractiveExecution()
	}
	return &SkillsRequestProcessor{
		repo:               repo,
		repoResolver:       options.repoResolver,
		loadStateDeltaHook: options.loadStateDeltaHook,
		capabilityGuidance: options.capabilityGuidance,
		protocolGuidance:   options.protocolGuidance,
		toolingGuidance:    options.toolingGuidance,
		loadMode:           normalizeSkillLoadMode(options.loadMode),
		toolResultMode:     options.toolResultMode,
		maxLoadedSkills:    options.maxLoadedSkills,
		maxOverviewSkills:  options.maxOverviewSkills,
		toolFlags:          flags,
		toolFlagsResolver:  options.toolFlagsResolver,
		directoryHints:     options.directoryHints,
		filePathHints:      options.filePathHints,
	}
}

func normalizeSkillLoadMode(mode string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case SkillLoadModeOnce:
		return SkillLoadModeOnce
	case SkillLoadModeTurn:
		return SkillLoadModeTurn
	case SkillLoadModeSession:
		return SkillLoadModeSession
	default:
		return defaultSkillLoadMode
	}
}

// ProcessRequest implements flow.RequestProcessor.
func (p *SkillsRequestProcessor) ProcessRequest(
	ctx context.Context, inv *agent.Invocation, req *model.Request,
	ch chan<- *event.Event,
) {
	repo := p.repositoryForInvocation(ctx, inv)
	if req == nil || inv == nil || inv.Session == nil || repo == nil {
		return
	}

	maybeMigrateLegacySkillState(ctx, inv, ch)

	p.maybeClearSkillStateForTurn(ctx, inv, ch)
	p.applyRequestedSkillLoads(ctx, inv, ch)

	promptCtx, promptSpan, promptStarted := startProcessorLatencySpan(
		ctx,
		inv,
		processorLatencySpanPromptRender,
		processorSkillRepositoryAttrs(repo)...,
	)

	// 1) Always inject overview (names + descriptions) into system
	//    message. Merge into existing system message if present.
	p.injectOverview(promptCtx, inv, req, repo)

	_, stateSpan, stateStarted := startProcessorLatencySpan(
		promptCtx,
		inv,
		processorLatencySpanStateScan,
	)
	loaded := p.getLoadedSkills(inv)
	if stateStarted {
		stateSpan.SetAttributes(
			attribute.Int(processorAttrSkillSelectedCount, len(loaded)),
		)
	}
	finishProcessorLatencySpan(stateSpan, stateStarted, nil)

	loaded = p.maybeCapLoadedSkills(ctx, inv, loaded, ch)
	if promptStarted {
		promptSpan.SetAttributes(
			attribute.Int(processorAttrSkillSelectedCount, len(loaded)),
			attribute.Bool(
				processorAttrSkillToolResultMode,
				p.toolResultMode,
			),
		)
	}

	if p.toolResultMode {
		// Loaded skill bodies/docs are materialized into tool results by a
		// post-content request processor.
		finishProcessorLatencySpan(promptSpan, promptStarted, nil)
		agent.EmitEvent(ctx, inv, ch, event.New(
			inv.InvocationID, inv.AgentName,
			event.WithObject(model.ObjectTypePreprocessingInstruction),
		))
		return
	}

	// 2) Loaded skills full content (merge into existing system message).
	sort.Strings(loaded) // stable prompt order

	loadCtx, loadSpan, loadStarted := startProcessorLatencySpan(
		promptCtx,
		inv,
		processorLatencySpanRepositoryLoad,
		attribute.Int(processorAttrSkillSelectedCount, len(loaded)),
	)
	var lb strings.Builder
	meter := contextusage.For(ctx, req)
	for _, name := range loaded {
		sk, err := skill.GetForContext(loadCtx, repo, name)
		if err != nil || sk == nil {
			log.WarnfContext(
				loadCtx,
				"skills: get %s failed: %v",
				name,
				err,
			)
			continue
		}
		start := lb.Len()
		if sk.Body != "" {
			lb.WriteString("\n[Loaded] ")
			lb.WriteString(name)
			lb.WriteString("\n")
			p.appendSkillPathHints(&lb, loadCtx, repo, name)
			lb.WriteString("\n")
			lb.WriteString(sk.Body)
			lb.WriteString("\n")
		}
		// Docs
		sel := p.getDocsSelection(loadCtx, inv, name)
		// Summary line to make selected docs explicit.
		lb.WriteString("Docs loaded: ")
		if len(sel) == 0 {
			lb.WriteString("none\n")
		} else {
			lb.WriteString(strings.Join(sel, ", "))
			lb.WriteString("\n")
		}
		if len(sel) > 0 {
			if docText := p.buildDocsText(sk, sel); docText != "" {
				lb.WriteString(docText)
			}
		}
		if meter != nil {
			meter.Skill(ctx, "skills_loaded", name, lb.String()[start:])
		}
	}
	if loadStarted {
		loadSpan.SetAttributes(
			attribute.Int(processorAttrSkillRenderedBytes, lb.Len()),
			attribute.Int(processorAttrSkillLoadedCount, len(loaded)),
		)
	}
	finishProcessorLatencySpan(loadSpan, loadStarted, nil)
	if s := lb.String(); s != "" {
		p.mergeIntoSystem(req, s)
	}

	p.maybeOffloadLoadedSkills(ctx, inv, loaded, ch)
	if promptStarted {
		promptSpan.SetAttributes(
			attribute.Int(processorAttrSkillRenderedBytes, lb.Len()),
		)
	}
	finishProcessorLatencySpan(promptSpan, promptStarted, nil)

	// Send a preprocessing trace event even when only overview is
	// injected, for consistent trace semantics.
	agent.EmitEvent(ctx, inv, ch, event.New(
		inv.InvocationID, inv.AgentName,
		event.WithObject(model.ObjectTypePreprocessingInstruction),
	))
}

func (p *SkillsRequestProcessor) applyRequestedSkillLoads(
	ctx context.Context,
	inv *agent.Invocation,
	ch chan<- *event.Event,
) {
	if inv == nil || inv.Session == nil || len(inv.RunOptions.SkillLoads) == 0 {
		return
	}
	if _, ok := inv.GetState(skillsRequestedLoadsAppliedKey); ok {
		return
	}
	inv.SetState(skillsRequestedLoadsAppliedKey, true)

	// In turn mode, combine the turn reset and the declared loads into one
	// state update. Emitting a reset event followed by a load event allows an
	// outer asynchronous event consumer (for example, Ralph Loop under Runner)
	// to apply the stale reset after the next continuation has already loaded
	// the skill into the shared session.
	delta := make(map[string][]byte, len(inv.RunOptions.SkillLoads)*2+1)
	if p.loadMode == SkillLoadModeTurn {
		for key, value := range clearSkillState(inv) {
			delta[key] = value
		}
	}
	orderKey := skill.LoadedOrderKey(inv.AgentName)
	var order []string
	if raw, ok := inv.Session.GetState(orderKey); ok {
		order = skill.ParseLoadedOrder(raw)
	}
	for _, load := range inv.RunOptions.SkillLoads {
		delta[skill.LoadedKey(inv.AgentName, load.Name)] = []byte("1")
		switch {
		case load.IncludeAllDocs:
			delta[skill.DocsKey(inv.AgentName, load.Name)] = []byte("*")
		case len(load.Docs) > 0:
			// json.Marshal cannot fail for a string slice.
			docs, _ := json.Marshal(load.Docs)
			delta[skill.DocsKey(inv.AgentName, load.Name)] = docs
		}
		order = skill.TouchLoadedOrder(order, load.Name)
	}
	if encoded := skill.MarshalLoadedOrder(order); len(encoded) > 0 {
		delta[orderKey] = encoded
	}

	ev := event.New(
		inv.InvocationID,
		inv.AgentName,
		event.WithObject(model.ObjectTypeStateUpdate),
		event.WithStateDelta(delta),
	)
	if p.loadStateDeltaHook != nil {
		p.loadStateDeltaHook(ctx, inv, ev)
	}
	for key, value := range ev.StateDelta {
		inv.Session.SetState(key, value)
	}
	agent.EmitEvent(ctx, inv, ch, ev)
}

func (p *SkillsRequestProcessor) repositoryForInvocation(
	ctx context.Context,
	inv *agent.Invocation,
) skill.Repository {
	if p.repoResolver != nil {
		return p.repoResolver(ctx, inv)
	}
	return p.repo
}

func (p *SkillsRequestProcessor) maybeCapLoadedSkills(
	ctx context.Context,
	inv *agent.Invocation,
	loaded []string,
	ch chan<- *event.Event,
) []string {
	if p.maxLoadedSkills <= 0 || len(loaded) <= p.maxLoadedSkills {
		return loaded
	}
	if inv == nil || inv.Session == nil {
		return loaded
	}

	keep := keepMostRecentSkills(
		inv,
		loaded,
		p.maxLoadedSkills,
	)
	if len(keep) == 0 {
		return loaded
	}
	keepSet := make(map[string]struct{}, len(keep))
	for _, name := range keep {
		keepSet[name] = struct{}{}
	}

	delta := make(map[string][]byte, len(loaded)*2+1)
	var kept []string
	for _, name := range loaded {
		if _, ok := keepSet[name]; ok {
			kept = append(kept, name)
			continue
		}
		loadedKey := skill.LoadedKey(inv.AgentName, name)
		inv.Session.SetState(loadedKey, nil)
		delta[loadedKey] = nil

		docsKey := skill.DocsKey(inv.AgentName, name)
		inv.Session.SetState(docsKey, nil)
		delta[docsKey] = nil
	}
	orderKey := skill.LoadedOrderKey(inv.AgentName)
	orderValue := skill.MarshalLoadedOrder(keep)
	inv.Session.SetState(orderKey, orderValue)
	delta[orderKey] = orderValue
	if len(delta) > 0 {
		agent.EmitEvent(ctx, inv, ch, event.New(
			inv.InvocationID,
			inv.AgentName,
			event.WithObject(model.ObjectTypeStateUpdate),
			event.WithStateDelta(delta),
		))
	}
	return kept
}

func keepMostRecentSkills(
	inv *agent.Invocation,
	loaded []string,
	max int,
) []string {
	if inv == nil || inv.Session == nil || max <= 0 {
		return nil
	}

	order := loadedSkillOrder(inv, loaded)
	if len(order) == 0 {
		return nil
	}
	if len(order) <= max {
		return append([]string(nil), order...)
	}
	return append([]string(nil), order[len(order)-max:]...)
}

func loadedSkillSet(loaded []string) map[string]struct{} {
	out := make(map[string]struct{}, len(loaded))
	for _, name := range loaded {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		out[name] = struct{}{}
	}
	return out
}

func loadedSkillOrder(
	inv *agent.Invocation,
	loaded []string,
) []string {
	if inv == nil || inv.Session == nil {
		return nil
	}

	loadedSet := loadedSkillSet(loaded)
	if len(loadedSet) == 0 {
		return nil
	}

	order := loadedSkillOrderFromState(inv, loadedSet)
	if len(order) < len(loadedSet) {
		order = appendSkillsToOrderFromEvents(
			order,
			inv.Session.GetEvents(),
			inv.AgentName,
			loadedSet,
		)
	}
	if len(order) < len(loadedSet) {
		order = fillLoadedSkillOrderAlphabetically(
			order,
			loadedSet,
		)
	}
	return order
}

func loadedSkillOrderFromState(
	inv *agent.Invocation,
	loadedSet map[string]struct{},
) []string {
	if inv == nil || inv.Session == nil {
		return nil
	}

	raw, ok := inv.Session.GetState(skill.LoadedOrderKey(inv.AgentName))
	if !ok || len(raw) == 0 {
		return nil
	}

	order := skill.ParseLoadedOrder(raw)
	if len(order) == 0 {
		return nil
	}

	out := make([]string, 0, len(order))
	seen := make(map[string]struct{}, len(order))
	for _, name := range order {
		if _, ok := loadedSet[name]; !ok {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		out = append(out, name)
		seen[name] = struct{}{}
	}
	return out
}

func appendSkillsToOrderFromEvents(
	order []string,
	events []event.Event,
	agentName string,
	loadedSet map[string]struct{},
) []string {
	for i := 0; i < len(events); i++ {
		order = appendSkillsToOrderFromToolResponseEvent(
			events[i],
			agentName,
			loadedSet,
			order,
		)
	}
	return order
}

func appendSkillsToOrderFromToolResponseEvent(
	ev event.Event,
	agentName string,
	loadedSet map[string]struct{},
	order []string,
) []string {
	if agentName != "" && ev.Author != agentName {
		return order
	}
	if ev.Response == nil {
		return order
	}
	if ev.Object != model.ObjectTypeToolResponse {
		return order
	}
	if len(ev.Choices) == 0 {
		return order
	}

	for j := 0; j < len(ev.Choices); j++ {
		msg := ev.Choices[j].Message
		if msg.Role != model.RoleTool {
			continue
		}
		if msg.ToolName != skillToolLoad &&
			msg.ToolName != skillToolSelectDocs {
			continue
		}
		name := skillNameFromToolResponse(msg)
		if name == "" {
			continue
		}
		if _, ok := loadedSet[name]; !ok {
			continue
		}
		order = skill.TouchLoadedOrder(order, name)
	}
	return order
}

func fillLoadedSkillOrderAlphabetically(
	order []string,
	loadedSet map[string]struct{},
) []string {
	seen := loadedSkillSet(order)
	var sorted []string
	for name := range loadedSet {
		if _, ok := seen[name]; ok {
			continue
		}
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return append(order, sorted...)
}

func skillNameFromToolResponse(msg model.Message) string {
	switch msg.ToolName {
	case skillToolLoad:
		return parseLoadedSkillFromText(msg.Content)
	case skillToolSelectDocs:
		var in skillNameInput
		if err := jsonutils.DecodeFlexibleJSON(msg.Content, &in); err != nil {
			return ""
		}
		return strings.TrimSpace(in.Skill)
	default:
		return ""
	}
}

func (p *SkillsRequestProcessor) maybeClearSkillStateForTurn(
	ctx context.Context,
	inv *agent.Invocation,
	ch chan<- *event.Event,
) {
	if p.loadMode != SkillLoadModeTurn || inv == nil || inv.Session == nil {
		return
	}
	if _, ok := inv.GetState(skillsTurnInitStateKey); ok {
		return
	}
	inv.SetState(skillsTurnInitStateKey, true)

	// A declared load is committed together with the turn reset by
	// applyRequestedSkillLoads so asynchronous consumers observe only the
	// final atomic state.
	if len(inv.RunOptions.SkillLoads) > 0 {
		return
	}

	delta := clearSkillState(inv)
	if len(delta) == 0 {
		return
	}
	agent.EmitEvent(ctx, inv, ch, event.New(
		inv.InvocationID,
		inv.AgentName,
		event.WithObject(model.ObjectTypeStateUpdate),
		event.WithStateDelta(delta),
	))
}

func clearSkillState(inv *agent.Invocation) map[string][]byte {
	if inv == nil || inv.Session == nil {
		return nil
	}
	state := inv.Session.SnapshotState()
	if len(state) == 0 {
		return nil
	}
	delta := make(map[string][]byte)
	loadedPrefix := skill.LoadedPrefix(inv.AgentName)
	docsPrefix := skill.DocsPrefix(inv.AgentName)
	orderKey := skill.LoadedOrderKey(inv.AgentName)
	for k, v := range state {
		if !strings.HasPrefix(k, loadedPrefix) &&
			!strings.HasPrefix(k, docsPrefix) &&
			k != orderKey {
			continue
		}
		if len(v) == 0 {
			continue
		}
		inv.Session.SetState(k, nil)
		delta[k] = nil
	}
	return delta
}

func (p *SkillsRequestProcessor) maybeOffloadLoadedSkills(
	ctx context.Context,
	inv *agent.Invocation,
	loaded []string,
	ch chan<- *event.Event,
) {
	if p.loadMode != SkillLoadModeOnce ||
		inv == nil ||
		inv.Session == nil ||
		len(loaded) == 0 {
		return
	}
	delta := make(map[string][]byte, len(loaded)*2+1)
	for _, name := range loaded {
		loadedKey := skill.LoadedKey(inv.AgentName, name)
		inv.Session.SetState(loadedKey, nil)
		delta[loadedKey] = nil

		docsKey := skill.DocsKey(inv.AgentName, name)
		inv.Session.SetState(docsKey, nil)
		delta[docsKey] = nil
	}
	orderKey := skill.LoadedOrderKey(inv.AgentName)
	inv.Session.SetState(orderKey, nil)
	delta[orderKey] = nil
	agent.EmitEvent(ctx, inv, ch, event.New(
		inv.InvocationID,
		inv.AgentName,
		event.WithObject(model.ObjectTypeStateUpdate),
		event.WithStateDelta(delta),
	))
}

// Record byte boundaries while rendering, but only charge sections if the
// overview or fallback is actually inserted. Shared text has no skill name.
type skillSection struct {
	name       string
	start, end int
}

type skillUsage struct {
	meter    *contextusage.Recorder
	sections []skillSection
}

func (u *skillUsage) mark(name string, start, end int) {
	if u.meter != nil {
		u.sections = append(u.sections, skillSection{name, start, end})
	}
}

func (u *skillUsage) record(ctx context.Context, source, text string, offset int) {
	if u.meter == nil {
		return
	}
	pos := 0
	for _, section := range u.sections {
		start := offset + section.start
		// The fallback renderer trims the final newline.
		end := min(offset+section.end, len(text))
		u.meter.Skill(ctx, source, "", text[pos:start])
		u.meter.Skill(ctx, source, section.name, text[start:end])
		pos = end
	}
	u.meter.Skill(ctx, source, "", text[pos:])
}

func (p *SkillsRequestProcessor) injectOverview(
	ctx context.Context,
	inv *agent.Invocation,
	req *model.Request,
	repo skill.Repository,
) {
	cacheCtx, cacheSpan, cacheStarted := startProcessorLatencySpan(
		ctx,
		inv,
		processorLatencySpanSummaryCache,
		processorSkillSummaryCacheAttrs(ctx, repo)...,
	)
	finishProcessorLatencySpan(cacheSpan, cacheStarted, nil)

	summaryCtx, summarySpan, summaryStarted := startProcessorLatencySpan(
		cacheCtx,
		inv,
		processorLatencySpanSummaryCompute,
	)
	sums := skill.SummariesForContext(summaryCtx, repo)
	if summaryStarted {
		summarySpan.SetAttributes(
			attribute.Int(processorAttrSkillSummaryCount, len(sums)),
		)
	}
	finishProcessorLatencySpan(summarySpan, summaryStarted, nil)
	if len(sums) == 0 {
		return
	}
	var topRecommendation string
	sums, topRecommendation = prioritizeSummariesForRequest(sums, req.Messages)
	rendered, truncated := p.applyOverviewCap(sums)
	flags := p.toolFlagsForInvocation(inv)
	protocol := p.protocolGuidanceText(flags)
	usage := skillUsage{meter: contextusage.For(ctx, req)}
	availableSkills := p.availableSkillsText(summaryCtx, inv, repo, sums, rendered, truncated, flags, topRecommendation, &usage)
	overview, prepend := p.defaultOverviewText(flags, availableSkills, protocol)
	if p.mergeOverview(req, overview, prepend) && usage.meter != nil {
		offset := 0
		if prepend {
			offset = len(overview) - len(availableSkills)
		}
		usage.record(ctx, "skills_overview", overview, offset)
	}
}

func (p *SkillsRequestProcessor) availableSkillsText(
	ctx context.Context,
	inv *agent.Invocation,
	repo skill.Repository,
	sums, rendered, truncated []skill.Summary,
	flags skillprofile.Flags,
	topRecommendation string,
	usage *skillUsage,
) string {
	if renderer := availableSkillsRendererFromInvocation(inv); renderer != nil {
		return normalizeSkillsOverviewText(
			renderer(ctx, agent.AvailableSkillsRenderRequest{
				Summaries: append([]skill.Summary(nil), sums...),
			}),
		)
	}
	var b strings.Builder
	writeOverviewHeader(&b, len(rendered), len(sums), len(truncated))
	if flags.Load && !flags.Run {
		b.WriteString("The short lines below are routing summaries only. ")
		b.WriteString("If one looks relevant, call skill_load before relying on it or repeating domain-specific tool work.\n")
	}
	if topRecommendation != "" && flags.Load {
		fmt.Fprintf(&b, "Top recommended skill for this request: `%s`. If this skill matches the task family, call skill_load on it as your first tool call before any domain tool.\n", topRecommendation)
	}
	if p.directoryHints || p.filePathHints {
		if rootsText := buildSkillRootsText(repo); rootsText != "" {
			b.WriteString(rootsText)
		}
	}
	for _, s := range rendered {
		start := b.Len()
		fmt.Fprintf(&b, "- %s: %s%s\n", s.Name, s.Description,
			p.skillOverviewSuffix(ctx, repo, s.Name))
		usage.mark(s.Name, start, b.Len())
	}
	writeTruncatedTail(&b, truncated)
	return b.String()
}

func (p *SkillsRequestProcessor) defaultOverviewText(
	flags skillprofile.Flags,
	availableSkills string,
	protocol string,
) (string, bool) {
	var b strings.Builder
	if protocol != "" {
		b.WriteString(protocol)
		if availableSkills != "" {
			b.WriteString("\n")
			b.WriteString(availableSkills)
		}
		return b.String(), true
	}
	if availableSkills != "" {
		b.WriteString(availableSkills)
	}
	if capability := p.capabilityGuidanceText(flags); capability != "" {
		b.WriteString(capability)
	}
	if guidance := p.toolingGuidanceText(flags); guidance != "" {
		b.WriteString(guidance)
	}
	return b.String(), false
}

func writeOverviewHeader(b *strings.Builder, renderedN, totalN, truncatedN int) {
	b.WriteString(skillsOverviewHeader)
	if truncatedN > 0 {
		fmt.Fprintf(b, " (showing %d of %d; remaining names listed below)",
			renderedN, totalN)
	}
	b.WriteString("\n")
}

// writeTruncatedTail renders the truncated names as a single
// comma-separated line so the agent can still discover them via
// skill_load without paying for full descriptions.
func writeTruncatedTail(b *strings.Builder, truncated []skill.Summary) {
	if len(truncated) == 0 {
		return
	}
	b.WriteString("Additional skills (use skill_load by name to access): ")
	names := make([]string, 0, len(truncated))
	for _, s := range truncated {
		names = append(names, s.Name)
	}
	b.WriteString(strings.Join(names, ", "))
	b.WriteString("\n")
}

func availableSkillsRendererFromInvocation(
	inv *agent.Invocation,
) agent.AvailableSkillsRenderer {
	if inv != nil && inv.RunOptions.AvailableSkillsRenderer != nil {
		return inv.RunOptions.AvailableSkillsRenderer
	}
	return nil
}

func normalizeSkillsOverviewText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if startsWithSectionHeader(text, skillsOverviewHeader) {
		return text
	}
	return skillsOverviewHeader + "\n" + text
}

func startsWithSectionHeader(text string, header string) bool {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		return strings.TrimSpace(line) == header
	}
	return false
}

func (p *SkillsRequestProcessor) mergeOverview(
	req *model.Request,
	overview string,
	prepend bool,
) bool {
	if req == nil || overview == "" {
		return false
	}
	idx := findSystemMessageIndex(req.Messages)
	if idx >= 0 {
		sys := &req.Messages[idx]
		if !strings.Contains(sys.Content, skillsOverviewMergeMarker(overview)) {
			if prepend {
				if sys.Content != "" {
					sys.Content = overview + "\n\n" + sys.Content
				} else {
					sys.Content = overview
				}
			} else if sys.Content != "" {
				sys.Content += "\n\n" + overview
			} else {
				sys.Content = overview
			}
			return true
		}
		return false
	}
	msg := model.NewSystemMessage(overview)
	req.Messages = append([]model.Message{msg}, req.Messages...)
	return true
}

// applyOverviewCap splits the available summaries into a "rendered"
// slice (full description) and a "truncated" slice (names only). When
// no cap is configured or every summary fits, truncated is empty.
func (p *SkillsRequestProcessor) applyOverviewCap(
	sums []skill.Summary,
) (rendered, truncated []skill.Summary) {
	if p.maxOverviewSkills <= 0 || len(sums) <= p.maxOverviewSkills {
		return sums, nil
	}
	return sums[:p.maxOverviewSkills], sums[p.maxOverviewSkills:]
}

func prioritizeSummariesForRequest(
	sums []skill.Summary,
	messages []model.Message,
) (sorted []skill.Summary, topRecommendation string) {
	if len(sums) < 2 {
		return sums, ""
	}
	queryWeights := overviewQueryWeights(messages)
	if len(queryWeights) == 0 {
		return sums, ""
	}
	type scoredSummary struct {
		summary skill.Summary
		score   int
	}
	scored := make([]scoredSummary, len(sums))
	maxScore := 0
	for i, s := range sums {
		score := overviewSummaryScore(s, queryWeights)
		if score > maxScore {
			maxScore = score
		}
		scored[i] = scoredSummary{summary: s, score: score}
	}
	if maxScore == 0 {
		return sums, ""
	}
	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})
	out := make([]skill.Summary, len(scored))
	for i, item := range scored {
		out[i] = item.summary
	}
	// A skill is considered a clear top recommendation only when its
	// score is materially higher than the runner-up. We use a 2x
	// threshold with a small absolute floor so tiny-score ties do not
	// fire the hint.
	top := ""
	if len(scored) >= 1 && scored[0].score >= 4 {
		if len(scored) == 1 || scored[0].score >= 2*scored[1].score {
			top = scored[0].summary.Name
		}
	}
	return out, top
}

func overviewQueryWeights(messages []model.Message) map[string]int {
	if len(messages) == 0 {
		return nil
	}
	var query strings.Builder
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		if msg.Role != model.RoleUser {
			continue
		}
		if text := strings.TrimSpace(overviewMessageText(msg)); text != "" {
			if query.Len() > 0 {
				query.WriteString("\n")
			}
			query.WriteString(text)
			break
		}
	}
	if query.Len() == 0 {
		return nil
	}
	weights := make(map[string]int)
	for _, token := range overviewTokens(query.String()) {
		weights[token]++
	}
	return weights
}

func overviewSummaryScore(
	summary skill.Summary,
	queryWeights map[string]int,
) int {
	if len(queryWeights) == 0 {
		return 0
	}
	nameTokens := make(map[string]struct{})
	for _, token := range overviewTokens(summary.Name) {
		nameTokens[token] = struct{}{}
	}
	descTokens := make(map[string]struct{})
	for _, token := range overviewTokens(summary.Description) {
		descTokens[token] = struct{}{}
	}
	score := 0
	for token, weight := range queryWeights {
		if _, ok := nameTokens[token]; ok {
			score += 3 * weight
			continue
		}
		if _, ok := descTokens[token]; ok {
			score += weight
		}
	}
	return score
}

func overviewTokens(text string) []string {
	text = strings.ToLower(text)
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if len(field) < 3 {
			continue
		}
		if _, stop := skillOverviewStopwords[field]; stop {
			continue
		}
		out = append(out, field)
	}
	return out
}

func overviewMessageText(msg model.Message) string {
	if msg.Content != "" {
		return msg.Content
	}
	var parts []string
	for _, part := range msg.ContentParts {
		if part.Text != nil {
			parts = append(parts, *part.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func skillsOverviewMergeMarker(overview string) string {
	if strings.Contains(overview, skillsOverviewHeader) {
		return skillsOverviewHeader
	}
	if strings.Contains(overview, skillsToolingGuidanceHeader) {
		return skillsToolingGuidanceHeader
	}
	if strings.Contains(overview, skillsCapabilityHeader) {
		return skillsCapabilityHeader
	}
	return strings.TrimSpace(overview)
}

func (p *SkillsRequestProcessor) toolFlagsForInvocation(
	inv *agent.Invocation,
) skillprofile.Flags {
	if p.toolFlagsResolver != nil {
		return p.toolFlagsResolver(inv)
	}
	return p.toolFlags
}

func (p *SkillsRequestProcessor) protocolGuidanceText(
	flags skillprofile.Flags,
) string {
	if p.protocolGuidance == nil {
		return ""
	}
	_ = flags
	return normalizeGuidance(*p.protocolGuidance)
}

func (p *SkillsRequestProcessor) toolingGuidanceText(
	flags skillprofile.Flags,
) string {
	if p.toolingGuidance == nil {
		return defaultToolingAndWorkspaceGuidance(flags)
	}
	return normalizeGuidance(*p.toolingGuidance)
}

func (p *SkillsRequestProcessor) capabilityGuidanceText(
	flags skillprofile.Flags,
) string {
	if p.capabilityGuidance != nil {
		return normalizeGuidance(*p.capabilityGuidance)
	}
	if p.toolingGuidance != nil && *p.toolingGuidance == "" {
		return ""
	}
	if flags.Run || flags.Load {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(skillsCapabilityHeader)
	b.WriteString("\n")
	if flags.HasDocHelpers() {
		b.WriteString("- This configuration supports skill discovery and ")
		b.WriteString("skill doc inspection only.\n")
		b.WriteString("- Built-in skill loading and execution tools are ")
		b.WriteString("unavailable in the current mode.\n")
		b.WriteString("- Listing or selecting docs does not inject SKILL.md ")
		b.WriteString("or doc contents into model context by itself.\n")
		return b.String()
	}
	b.WriteString("- This configuration exposes skill summaries only. ")
	b.WriteString("Built-in skill tools are unavailable in the current ")
	b.WriteString("mode.\n")
	b.WriteString("- Treat the skill overview as a catalog of possible ")
	b.WriteString("capabilities. Use other registered tools, or explain ")
	b.WriteString("the limitation clearly when the task depends on ")
	b.WriteString("skill loading or execution.\n")
	return b.String()
}

func defaultToolingAndWorkspaceGuidance(flags skillprofile.Flags) string {
	if !flags.Any() {
		return defaultCatalogOnlyGuidance()
	}
	if !flags.Run {
		if flags.Load {
			return defaultKnowledgeOnlyGuidance(flags)
		}
		if flags.HasDocHelpers() {
			return defaultDocHelpersOnlyGuidance(flags)
		}
		return defaultCatalogOnlyGuidance()
	}
	return defaultFullToolingAndWorkspaceGuidance(flags)
}

func defaultCatalogOnlyGuidance() string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(skillsToolingGuidanceHeader)
	b.WriteString("\n")
	b.WriteString("- Use the skill overview as a catalog only. Built-in ")
	b.WriteString("skill tools are unavailable in this configuration; ")
	b.WriteString("if a task depends on loading or executing a skill, ")
	b.WriteString("use other registered tools or explain the limitation ")
	b.WriteString("clearly.\n")
	return b.String()
}

func defaultKnowledgeOnlyGuidance(flags skillprofile.Flags) string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(skillsToolingGuidanceHeader)
	b.WriteString("\n")
	b.WriteString("- Use skills for progressive disclosure only: load ")
	b.WriteString("SKILL.md first with skill_load, then inspect only the ")
	b.WriteString("documentation needed for the current task. The ")
	b.WriteString("catalog overview elsewhere in this prompt is a ")
	b.WriteString("routing summary; do not infer commands, script ")
	b.WriteString("entrypoints, or resource layouts from it.\n")
	b.WriteString("- Before doing anything attributed to a skill, call ")
	b.WriteString("skill_load for that skill so the full SKILL.md is in ")
	b.WriteString("context.\n")
	b.WriteString("- Prefer loading one plausible skill early over ")
	b.WriteString("re-reading the same task pattern and repeating the ")
	b.WriteString("same domain tool calls without new information.\n")
	appendKnowledgeGuidance(&b, flags)
	b.WriteString("- skill_load returns instructions and bundled ")
	b.WriteString("resources but does not execute the skill by itself. ")
	b.WriteString("If the loaded SKILL.md describes shell commands or ")
	b.WriteString("scripts and a shell-execution tool such as ")
	b.WriteString("workspace_exec is registered for this agent, invoke ")
	b.WriteString("that tool to actually run the steps. If no execution ")
	b.WriteString("tool is registered, treat the loaded content as ")
	b.WriteString("reference and explain the limitation clearly.\n")
	return b.String()
}

func defaultDocHelpersOnlyGuidance(flags skillprofile.Flags) string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(skillsToolingGuidanceHeader)
	b.WriteString("\n")
	switch {
	case flags.ListDocs && flags.SelectDocs:
		b.WriteString("- Use skills only to inspect available doc names or ")
		b.WriteString("adjust doc selection state.\n")
	case flags.ListDocs:
		b.WriteString("- Use skills only to inspect available doc names.\n")
	case flags.SelectDocs:
		b.WriteString("- Use skills only to adjust doc selection when doc ")
		b.WriteString("names are already known.\n")
	}
	b.WriteString("- Built-in skill loading is unavailable, so doc ")
	b.WriteString("helpers do not inject SKILL.md or doc contents into ")
	b.WriteString("context; if the task needs loaded content or ")
	b.WriteString("execution, use other registered tools or explain ")
	b.WriteString("the limitation clearly.\n")
	return b.String()
}

func defaultFullToolingAndWorkspaceGuidance(flags skillprofile.Flags) string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(skillsToolingGuidanceHeader)
	b.WriteString("\n")
	b.WriteString("- Skills run inside an isolated workspace; you see ")
	b.WriteString("only files that are in the workspace or have been ")
	b.WriteString("staged there by tools.\n")
	b.WriteString("- skill_run runs with CWD at the skill root by ")
	b.WriteString("default; avoid setting cwd unless needed.\n")
	b.WriteString("- If you set cwd, use $SKILLS_DIR/$SKILL_NAME (or ")
	b.WriteString("a subdir). $SKILLS_DIR alone is the parent dir.\n")
	b.WriteString("- Prefer $WORK_DIR, $OUTPUT_DIR, $RUN_DIR, and ")
	b.WriteString("$WORKSPACE_DIR over hard-coded paths.\n")
	b.WriteString("- Treat $WORK_DIR/inputs (and a skill's inputs/ ")
	b.WriteString("directory) as the place where tools stage user or ")
	b.WriteString("host input files. Avoid overwriting or mutating ")
	b.WriteString("these inputs directly.\n")
	b.WriteString("- User-uploaded file inputs in the conversation ")
	b.WriteString("are automatically staged into $WORK_DIR/inputs ")
	b.WriteString("when skill_run executes.\n")
	b.WriteString("- When the user mentions external files, ")
	b.WriteString("directories, artifacts, or URLs, decide whether to ")
	b.WriteString("stage them into $WORK_DIR/inputs via available ")
	b.WriteString("tools before reading.\n")
	b.WriteString("- To map external files into the workspace, use ")
	b.WriteString("skill_run inputs (artifact://, host://, ")
	b.WriteString("workspace://, skill://). For artifacts, prefer ")
	b.WriteString("artifact://name@version; inputs[*].pin=true ")
	b.WriteString("reuses the first resolved version (best effort).\n")
	b.WriteString("- Prefer writing new files under $OUTPUT_DIR or a ")
	b.WriteString("skill's out/ directory and include output_files ")
	b.WriteString("globs (or an outputs spec) so files can be ")
	b.WriteString("collected or saved as artifacts.\n")
	b.WriteString("- Use stdout/stderr for logs or short status text. ")
	b.WriteString("If the model needs large or structured text, ")
	b.WriteString("write it to files under $OUTPUT_DIR and return it ")
	b.WriteString("via output_files or outputs.\n")
	b.WriteString("- For Python skills that need third-party ")
	b.WriteString("packages, create a virtualenv under the ")
	b.WriteString("skill's .venv/ directory (it is writable inside ")
	b.WriteString("the workspace).\n")
	b.WriteString("- output_files entries are workspace paths/globs ")
	b.WriteString("(e.g. out/*.txt). Do not use workspace:// or ")
	b.WriteString("artifact:// in output_files.\n")
	b.WriteString("- When skill_run returns primary_output or ")
	b.WriteString("output_files, prefer using the inline content ")
	b.WriteString("directly. ")
	b.WriteString("If you need a stable reference for other tools, ")
	b.WriteString("use output_files[*].ref (workspace://...).\n")
	b.WriteString("- Non-text outputs never inline content. Use ")
	b.WriteString("output_files[*].ref (workspace://...) to pass ")
	b.WriteString("them to other tools. For large text outputs, set ")
	b.WriteString("omit_inline_content=true so output_files return ")
	b.WriteString("metadata only, then use output_files[*].ref with ")
	b.WriteString("read_file when needed. For persistence, prefer ")
	b.WriteString("outputs.save=true with outputs.inline=false; if ")
	b.WriteString("you use output_files, set save_as_artifacts=true.\n")
	b.WriteString("- Do not rerun the same skill_run command when you ")
	b.WriteString("already have the needed content.\n")
	b.WriteString("- If you already have the needed file content, ")
	b.WriteString("stop calling file tools and answer.\n")
	b.WriteString("- When chaining multiple skills, read previous ")
	b.WriteString("results from $OUTPUT_DIR (or a skill's out/ ")
	b.WriteString("directory) instead of copying them back into ")
	b.WriteString("inputs directories.\n")
	if flags.Load {
		b.WriteString("- Treat loaded skill docs as guidance, not perfect ")
		b.WriteString("truth; when runtime help or stderr disagrees, trust ")
		b.WriteString("observed runtime behavior.\n")
		b.WriteString("- Loading a skill gives you instructions and bundled ")
		b.WriteString("resources; it does not execute the skill by itself.\n")
		b.WriteString("- The skill summaries above are routing summaries ")
		b.WriteString("only; they do not replace SKILL.md or other loaded ")
		b.WriteString("docs.\n")
		b.WriteString("- If the loaded content already provides enough ")
		b.WriteString("guidance to answer or produce the requested result, ")
		b.WriteString("respond directly.\n")
		b.WriteString("- If you decide to use a skill, load SKILL.md before ")
		if flags.RequiresExecSessionTools() {
			b.WriteString("the first skill_run or skill_exec for that skill, ")
		} else {
			b.WriteString("the first skill_run for that skill, ")
		}
		b.WriteString("then load only the docs you still need.\n")
		b.WriteString("- Do not infer commands, script entrypoints, or ")
		b.WriteString("resource layouts from the short summary alone.\n")
		appendKnowledgeGuidance(&b, flags)
	} else if flags.HasDocHelpers() {
		b.WriteString("- Built-in skill loading is unavailable in this ")
		b.WriteString("configuration. Doc listing or selection helpers ")
		b.WriteString("can inspect doc names or selection state, but they ")
		b.WriteString("do not inject SKILL.md or doc contents into ")
		b.WriteString("context.\n")
	} else {
		b.WriteString("- Built-in skill loading is unavailable in this ")
		b.WriteString("configuration; do not assume SKILL.md or doc ")
		b.WriteString("contents are in context.\n")
	}
	b.WriteString("- Use execution tools only when running a command will ")
	b.WriteString("reveal or produce information or files you still ")
	b.WriteString("need.\n")
	if flags.RequiresExecSessionTools() {
		b.WriteString("- Use skill_exec only when a command needs ")
		b.WriteString("incremental stdin or TTY-style interaction; ")
		b.WriteString("otherwise prefer one-shot execution.\n")
	} else {
		b.WriteString("- Do not assume interactive execution is available ")
		b.WriteString("when only one-shot execution tools are present.\n")
	}
	b.WriteString("- skill_run is a command runner inside the skill ")
	b.WriteString("workspace, not a magic capability. It does not ")
	b.WriteString("install dependencies or add the skill root itself ")
	b.WriteString("to PATH. Executables under bin/ are available ")
	b.WriteString("as bare commands after .venv/bin and the inherited ")
	b.WriteString("PATH; invoke other scripts via an explicit ")
	b.WriteString("interpreter and path (e.g., python3 scripts/foo.py).\n")
	b.WriteString("- When you execute, follow the tool description, ")
	if flags.Load {
		b.WriteString("loaded skill docs, ")
	}
	b.WriteString("bundled scripts, and observed runtime behavior ")
	b.WriteString("rather than inventing shell syntax or command ")
	b.WriteString("arguments.\n")
	return b.String()
}

type skillRootAlias struct {
	alias string
	root  string
}

func buildSkillRootsText(repo skill.Repository) string {
	aliases := skillRootAliases(repo)
	if len(aliases) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(skillRootsHeader)
	b.WriteString("\n")
	for _, item := range aliases {
		b.WriteString("- [")
		b.WriteString(item.alias)
		b.WriteString("]=")
		b.WriteString(item.root)
		b.WriteString("\n")
	}
	return b.String()
}

func skillRootAliases(repo skill.Repository) []skillRootAlias {
	rooted, ok := repo.(skill.RootedRepository)
	if !ok || rooted == nil {
		return nil
	}
	roots := rooted.Roots()
	if len(roots) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(roots))
	aliases := make([]skillRootAlias, 0, len(roots))
	for _, root := range roots {
		root = filepath.Clean(strings.TrimSpace(root))
		if root == "" {
			continue
		}
		if _, ok := seen[root]; ok {
			continue
		}
		seen[root] = struct{}{}
		aliases = append(aliases, skillRootAlias{
			alias: fmt.Sprintf("s%d", len(aliases)+1),
			root:  root,
		})
	}
	return aliases
}

func (p *SkillsRequestProcessor) skillOverviewSuffix(
	ctx context.Context,
	repo skill.Repository,
	name string,
) string {
	if p.filePathHints {
		locator := skillFileLocator(ctx, repo, name)
		if locator != "" {
			return " (file: " + locator + ")"
		}
	}
	if p.directoryHints {
		locator := skillDirectoryLocator(ctx, repo, name)
		if locator != "" {
			return " (dir: " + locator + ")"
		}
	}
	return ""
}

func skillDirectoryLocator(
	ctx context.Context,
	repo skill.Repository,
	name string,
) string {
	dir := skillDirectoryText(ctx, repo, name)
	if dir == "" {
		return ""
	}
	for _, item := range skillRootAliases(repo) {
		rel, ok := relativeSkillPath(item.root, dir)
		if !ok {
			continue
		}
		if rel == "" {
			return "[" + item.alias + "]"
		}
		return "[" + item.alias + "]/" + rel
	}
	return dir
}

func skillFileLocator(
	ctx context.Context,
	repo skill.Repository,
	name string,
) string {
	path := skillFileText(ctx, repo, name)
	if path == "" {
		return ""
	}
	for _, item := range skillRootAliases(repo) {
		rel, ok := relativeSkillPath(item.root, path)
		if !ok {
			continue
		}
		if rel == "" {
			return "[" + item.alias + "]"
		}
		return "[" + item.alias + "]/" + rel
	}
	return path
}

func skillDirectoryText(
	ctx context.Context,
	repo skill.Repository,
	name string,
) string {
	dir, err := skill.PathForContext(ctx, repo, name)
	if err != nil {
		return ""
	}
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "" {
		return ""
	}
	return filepath.ToSlash(dir)
}

func skillFileText(
	ctx context.Context,
	repo skill.Repository,
	name string,
) string {
	dir := skillDirectoryText(ctx, repo, name)
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, skill.SkillFile)
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" {
		return ""
	}
	return filepath.ToSlash(path)
}

// canonicalPathForRel expands symlinks in a path so filepath.Rel agrees across
// aliases such as /var vs /private/var on macOS. This keeps skill roots from
// RootedRepository aligned with paths returned by the skill package.
func canonicalPathForRel(p string) string {
	p = filepath.Clean(strings.TrimSpace(p))
	if p == "" {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p
	}
	return filepath.Clean(resolved)
}

func relativeSkillPath(root string, path string) (string, bool) {
	root = canonicalPathForRel(root)
	path = canonicalPathForRel(path)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", false
	}
	rel = filepath.Clean(rel)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}

func (p *SkillsRequestProcessor) appendSkillPathHints(
	b *strings.Builder,
	ctx context.Context,
	repo skill.Repository,
	name string,
) {
	if b == nil {
		return
	}
	if p.directoryHints {
		if dir := skillDirectoryText(ctx, repo, name); dir != "" {
			b.WriteString(skillDirLabel)
			b.WriteString(dir)
			b.WriteString("\n")
		}
	}
	if p.filePathHints {
		if path := skillFileText(ctx, repo, name); path != "" {
			b.WriteString(skillFileLabel)
			b.WriteString(path)
			b.WriteString("\n")
		}
	}
}

func appendKnowledgeGuidance(
	b *strings.Builder,
	flags skillprofile.Flags,
) {
	if !flags.Load {
		return
	}
	b.WriteString("- Beyond SKILL.md itself, extra docs are loaded only ")
	b.WriteString("on demand. SKILL.md is the entry point and usually ")
	b.WriteString("references any auxiliary docs that exist, so do not ")
	b.WriteString("probe for docs before reading SKILL.md and do not ")
	b.WriteString("treat an empty doc list as a reason to skip ")
	b.WriteString("skill_load.\n")
	switch {
	case flags.ListDocs && flags.SelectDocs:
		b.WriteString("- Use the available doc listing and selection helpers ")
		b.WriteString("only after skill_load, and only when SKILL.md hints ")
		b.WriteString("at auxiliary docs you still need; if SKILL.md alone ")
		b.WriteString("is enough, do not call them.\n")
	case flags.ListDocs:
		b.WriteString("- Use the available doc listing helper to discover ")
		b.WriteString("doc names only after skill_load, and only when ")
		b.WriteString("SKILL.md hints at auxiliary docs you still need; if ")
		b.WriteString("SKILL.md alone is enough, do not call it.\n")
	case flags.SelectDocs:
		b.WriteString("- If doc names are already known, use the available ")
		b.WriteString("doc selection helper to keep loaded docs targeted; ")
		b.WriteString("do not call it before SKILL.md is loaded.\n")
	default:
		b.WriteString("- If you need docs, request them directly with ")
		b.WriteString("skill_load.docs or include_all_docs.\n")
	}
	b.WriteString("- When one skill is clearly relevant, prefer loading it ")
	b.WriteString("before repeating the same domain workflow from scratch.\n")
	b.WriteString("- Avoid include_all_docs unless the user asks or the ")
	b.WriteString("task genuinely needs the full doc set.\n")
}

func normalizeGuidance(guidance string) string {
	if guidance == "" {
		return ""
	}
	if !strings.HasPrefix(guidance, "\n") {
		guidance = "\n" + guidance
	}
	if !strings.HasSuffix(guidance, "\n") {
		guidance += "\n"
	}
	return guidance
}

func (p *SkillsRequestProcessor) getLoadedSkills(
	inv *agent.Invocation,
) []string {
	var names []string
	prefix := skill.LoadedPrefix(inv.AgentName)
	state := inv.Session.SnapshotState()
	for k, v := range state {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if len(v) == 0 {
			continue
		}
		name := strings.TrimPrefix(k, prefix)
		names = append(names, name)
	}
	return names
}

func (p *SkillsRequestProcessor) getDocsSelection(
	ctx context.Context,
	inv *agent.Invocation,
	name string,
) []string {
	repo := p.repositoryForInvocation(ctx, inv)
	if repo == nil {
		return nil
	}
	key := skill.DocsKey(inv.AgentName, name)
	v, ok := inv.Session.GetState(key)
	if !ok || len(v) == 0 {
		return nil
	}
	if string(v) == "*" {
		// Select all doc files present.
		sk, err := skill.GetForContext(ctx, repo, name)
		if err != nil || sk == nil {
			return nil
		}
		var all []string
		for _, d := range sk.Docs {
			all = append(all, d.Path)
		}
		return all
	}
	var arr []string
	if err := json.Unmarshal(v, &arr); err != nil {
		return nil
	}
	return arr
}

func (p *SkillsRequestProcessor) buildDocsText(
	sk *skill.Skill, wanted []string,
) string {
	if sk == nil || len(sk.Docs) == 0 {
		return ""
	}
	// Build a map for quick lookup of requested docs.
	want := map[string]struct{}{}
	for _, n := range wanted {
		want[n] = struct{}{}
	}
	var b strings.Builder
	for _, d := range sk.Docs {
		if _, ok := want[d.Path]; !ok {
			continue
		}
		if d.Content == "" {
			continue
		}
		// Separate docs with a marker title.
		b.WriteString("\n[Doc] ")
		b.WriteString(d.Path)
		b.WriteString("\n\n")
		b.WriteString(d.Content)
		b.WriteString("\n")
	}
	return b.String()
}

// mergeIntoSystem appends content into the existing system message when
// available; otherwise, it creates a new system message at the front.
func (p *SkillsRequestProcessor) mergeIntoSystem(
	req *model.Request, content string,
) {
	if req == nil || content == "" {
		return
	}
	idx := findSystemMessageIndex(req.Messages)
	if idx >= 0 {
		if req.Messages[idx].Content != "" {
			req.Messages[idx].Content += "\n\n" + content
		} else {
			req.Messages[idx].Content = content
		}
		return
	}
	msg := model.NewSystemMessage(content)
	req.Messages = append([]model.Message{msg}, req.Messages...)
}
