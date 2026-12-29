//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	defaultCurrentDateFormat = "2006-01-02"

	// invocationTimeStateKey caches the wall-clock instant captured on the
	// first model request of an agent.Invocation so multi-turn tool loops and
	// compaction rebuilds keep prompt prefixes byte-identical for KV caching.
	invocationTimeStateKey = "__trpc_agent_internal_invocation_time__"
)

// TimeRequestProcessor implements time processing logic.
type TimeRequestProcessor struct {
	// AddCurrentTime controls whether to add current time to the system prompt.
	AddCurrentTime bool
	// Timezone specifies the timezone to use for time display.
	Timezone string
	// TimeFormat specifies the format for time display.
	TimeFormat string
	// CurrentTimeToolName is the exact-time tool the model should call when it
	// needs clock-level precision.
	CurrentTimeToolName string
	// CurrentTimeToolAvailable controls whether the system prompt should guide
	// the model to call CurrentTimeToolName for exact time.
	CurrentTimeToolAvailable bool

	nowFn func() time.Time
}

// TimeOption is a function that can be used to configure the time request processor.
type TimeOption func(*TimeRequestProcessor)

// WithAddCurrentTime enables or disables adding current time to the system prompt.
func WithAddCurrentTime(add bool) TimeOption {
	return func(p *TimeRequestProcessor) {
		p.AddCurrentTime = add
	}
}

// WithTimezone sets the timezone for time display.
func WithTimezone(tz string) TimeOption {
	return func(p *TimeRequestProcessor) {
		p.Timezone = tz
	}
}

// WithTimeFormat sets the format for time display.
func WithTimeFormat(format string) TimeOption {
	return func(p *TimeRequestProcessor) {
		p.TimeFormat = format
	}
}

// WithCurrentTimeTool configures the exact-time tool guidance.
func WithCurrentTimeTool(name string, available bool) TimeOption {
	return func(p *TimeRequestProcessor) {
		p.CurrentTimeToolName = strings.TrimSpace(name)
		p.CurrentTimeToolAvailable = available
	}
}

// NewTimeRequestProcessor creates a new time request processor.
func NewTimeRequestProcessor(opts ...TimeOption) *TimeRequestProcessor {
	p := &TimeRequestProcessor{
		AddCurrentTime:           false,
		Timezone:                 "",
		TimeFormat:               defaultCurrentDateFormat,
		CurrentTimeToolName:      "",
		CurrentTimeToolAvailable: false,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// ProcessRequest implements the flow.RequestProcessor interface.
// It adds current time information to the system prompt if enabled.
func (p *TimeRequestProcessor) ProcessRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	ch chan<- *event.Event,
) {
	if !p.AddCurrentTime {
		return
	}

	if req == nil {
		log.ErrorfContext(
			ctx,
			"Time request processor: request is nil",
		)
		return
	}

	agentName := ""
	if invocation != nil {
		agentName = invocation.AgentName
	}
	log.DebugfContext(
		ctx,
		"Time request processor: processing request for agent %s",
		agentName,
	)

	// Get current time with timezone support, pinned per invocation so
	// multi-turn tool loops and compaction rebuilds do not mutate the prompt
	// timestamp mid-invocation and invalidate provider KV prefix caches.
	currentTime := p.getCurrentTimeForInvocation(invocation)
	timeContent := p.formatTimePrompt(currentTime)

	// Add time information to the system message.
	p.addTimeToSystemMessage(req, timeContent)
}

// SupportsContextCompactionRebuild reports that time decoration can be safely
// replayed during the sync-summary rebuild path.
func (p *TimeRequestProcessor) SupportsContextCompactionRebuild(
	_ *agent.Invocation,
) bool {
	return true
}

// RebuildRequestForContextCompaction re-applies time decoration during the
// safe sync-summary rebuild path without replaying the full processor chain.
func (p *TimeRequestProcessor) RebuildRequestForContextCompaction(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
) {
	p.ProcessRequest(ctx, invocation, req, nil)
}

// getCurrentTimeForInvocation returns the formatted time string for invocation,
// pinning the wall-clock instant on the invocation across subsequent turns.
func (p *TimeRequestProcessor) getCurrentTimeForInvocation(invocation *agent.Invocation) string {
	return p.formatTime(p.invocationTime(invocation))
}

func (p *TimeRequestProcessor) invocationTime(invocation *agent.Invocation) time.Time {
	if invocation != nil {
		if cached, ok := agent.GetStateValue[time.Time](invocation, invocationTimeStateKey); ok && !cached.IsZero() {
			return cached
		}
	}
	now := p.now()
	if invocation != nil && !now.IsZero() {
		invocation.SetState(invocationTimeStateKey, now)
	}
	return now
}

func (p *TimeRequestProcessor) now() time.Time {
	if p != nil && p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

// getCurrentTime returns the current time string with timezone support.
func (p *TimeRequestProcessor) getCurrentTime() string {
	return p.formatTime(p.now())
}

func (p *TimeRequestProcessor) formatTime(now time.Time) string {
	var loc *time.Location
	var err error

	if p.Timezone != "" {
		loc, err = time.LoadLocation(p.Timezone)
		if err != nil {
			log.Warnf("Invalid timezone '%s', falling back to UTC: %v", p.Timezone, err)
			loc = time.UTC
		}
	} else {
		loc = time.Local
	}

	format := p.TimeFormat
	if format == "" {
		format = defaultCurrentDateFormat
	}

	return now.In(loc).Format(format)
}

func (p *TimeRequestProcessor) formatTimePrompt(currentTime string) string {
	label := "The current time is"
	if p.effectiveTimeFormat() == defaultCurrentDateFormat {
		label = "The current date is"
	}
	var b strings.Builder
	b.WriteString(label)
	b.WriteString(": ")
	b.WriteString(currentTime)
	if tz := strings.TrimSpace(p.Timezone); tz != "" {
		b.WriteString(" (timezone: ")
		b.WriteString(tz)
		b.WriteString(")")
	}
	if p.CurrentTimeToolAvailable && strings.TrimSpace(p.CurrentTimeToolName) != "" {
		b.WriteString("\n\n")
		b.WriteString("For exact current time or timezone-specific time, call the built-in ")
		b.WriteString(p.CurrentTimeToolName)
		b.WriteString(" tool. Treat its result as valid only for the current request; ")
		b.WriteString("do not reuse previous time tool results as current time.")
	}
	return b.String()
}

func (p *TimeRequestProcessor) effectiveTimeFormat() string {
	if p.TimeFormat == "" {
		return defaultCurrentDateFormat
	}
	return p.TimeFormat
}

// addTimeToSystemMessage adds time information to the system message.
func (p *TimeRequestProcessor) addTimeToSystemMessage(req *model.Request, timeContent string) {
	// Find existing system message or create new one.
	systemMsgIndex := findLastSystemMessageIndex(req.Messages)

	if systemMsgIndex >= 0 {
		// There's already a system message, check if it contains time info.
		if !containsTimeInfo(req.Messages[systemMsgIndex].Content, timeContent) {
			// Append time info to existing system message.
			if req.Messages[systemMsgIndex].Content == "" {
				req.Messages[systemMsgIndex].Content = timeContent
			} else {
				req.Messages[systemMsgIndex].Content += "\n\n" +
					timeContent
			}
		}
	} else {
		// No existing system message, create new one.
		timeMsg := model.NewSystemMessage(timeContent)
		req.Messages = append([]model.Message{timeMsg}, req.Messages...)
	}
}

// containsTimeInfo checks if the given content already contains the time information.
func containsTimeInfo(content, timeInfo string) bool {
	// Extract just the time part for comparison. The date-labeled context is
	// compared with its label intact so an unrelated date elsewhere in the
	// content is not mistaken for injected clock context.
	timePart := strings.TrimPrefix(timeInfo, "The current time is: ")
	return strings.Contains(content, timePart)
}
