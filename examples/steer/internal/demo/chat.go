//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package demo

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func runChat(ctx context.Context, c config, input io.Reader, output io.Writer) error {
	slow := function.NewFunctionTool(func(ctx context.Context, in workArgs) (string, error) {
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
			return "completed " + in.Job, nil
		}
	}, function.WithName("work"), function.WithDescription("Perform a local slow job. Use when asked for a slow job."))
	ag := llmagent.New(
		"chat",
		llmagent.WithModel(openai.New(c.model)),
		llmagent.WithInterruptOnUserMessage(true),
		llmagent.WithTools([]tool.Tool{slow}),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
	)
	r := runner.NewRunner("steer-chat", ag, runner.WithPersistInterruptedAssistant(c.persist))
	defer r.Close()
	return chatLoop(ctx, r, input, output)
}

type chatSession struct {
	r         runner.Runner
	managed   runner.ManagedRunner
	output    io.Writer
	sessionID string
	active    <-chan *event.Event
	requestID string
	pending   []string
}

func (s *chatSession) maybeStartNextRun(ctx context.Context) error {
	if s.active != nil || len(s.pending) == 0 {
		return nil
	}
	text := s.pending[0]
	s.pending = s.pending[1:]
	s.requestID = fmt.Sprintf("chat-run-%d", time.Now().UnixNano())
	active, err := s.r.Run(ctx, "demo-user", s.sessionID, model.NewUserMessage(text), agent.WithRequestID(s.requestID))
	if err != nil {
		return err
	}
	s.active = active
	fmt.Fprintf(s.output, "[run] started %s\n", s.requestID)
	for len(s.pending) > 0 {
		err = runner.EnqueueUserMessage(s.r, s.requestID, model.NewUserMessage(s.pending[0]))
		if errors.Is(err, runner.ErrRunNotFound) {
			break
		}
		if err != nil {
			return err
		}
		s.pending = s.pending[1:]
	}
	return nil
}

func (s *chatSession) handleLine(line string) (quit bool, err error) {
	text := strings.TrimSpace(line)
	switch text {
	case "":
		return false, nil
	case "/quit":
		return true, nil
	case "/cancel":
		if s.active != nil {
			s.managed.Cancel(s.requestID)
			fmt.Fprintln(s.output, "[run] cancellation requested")
		}
		return false, nil
	}
	if s.active == nil || len(s.pending) > 0 {
		s.pending = append(s.pending, text)
		return false, nil
	}
	err = runner.EnqueueUserMessage(s.r, s.requestID, model.NewUserMessage(text))
	if errors.Is(err, runner.ErrRunNotFound) {
		s.pending = append(s.pending, text)
		fmt.Fprintln(s.output, "[queue] run already closing; buffered for next run")
		return false, nil
	}
	if err != nil {
		return false, err
	}
	fmt.Fprintln(s.output, "[queue] accepted")
	return false, nil
}

func (s *chatSession) printEvent(evt *event.Event) {
	if evt.Response == nil {
		return
	}
	if evt.Error != nil {
		fmt.Fprintf(s.output, "[error] %s\n", evt.Error.Message)
		return
	}
	if evt.IsRunnerCompletion() {
		fmt.Fprintln(s.output, "\n[run] completion")
		return
	}
	if evt.Object == model.ObjectTypeModelInterrupted {
		fmt.Fprintf(s.output, "\n[model] interrupted %s\n", evt.Response.ID)
		return
	}
	for _, choice := range evt.Choices {
		if evt.IsPartial {
			fmt.Fprint(s.output, choice.Delta.Content)
		}
		if choice.Message.Role == model.RoleUser {
			fmt.Fprintf(s.output, "\n[queue] consumed %s\n", choice.Message.Content)
		}
		if choice.Message.Role == model.RoleTool {
			fmt.Fprintf(s.output, "\n[tool] %s\n", choice.Message.Content)
		}
		if len(choice.Message.ToolCalls) > 0 {
			fmt.Fprintf(s.output, "\n[tool] accepted %d calls\n", len(choice.Message.ToolCalls))
		}
	}
}

// chatLoop reads terminal input concurrently while streaming events from the
// active Run. When EnqueueUserMessage returns runner.ErrRunNotFound, the input
// is buffered in pending and only launched as the next Run in the same session
// after the previous Run's event channel closes.
func chatLoop(ctx context.Context, r runner.Runner, input io.Reader, output io.Writer) error {
	lines := make(chan string)
	inputErrors := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	if closer, ok := input.(io.Closer); ok {
		defer closer.Close()
	}
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(input)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-done:
				return
			}
		}
		inputErrors <- scanner.Err()
	}()
	sess := &chatSession{
		r:         r,
		managed:   r.(runner.ManagedRunner),
		output:    output,
		sessionID: fmt.Sprintf("chat-%d", time.Now().UnixNano()),
	}
	defer func() {
		if sess.active != nil {
			sess.managed.Cancel(sess.requestID)
		}
	}()
	fmt.Fprintln(output, "Type while the agent is working. /cancel stops the run; /quit exits. Ask for a slow job to try tool-boundary steering.")
	for {
		if err := sess.maybeStartNextRun(ctx); err != nil {
			return err
		}
		if lines == nil && sess.active == nil {
			return <-inputErrors
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			quit, err := sess.handleLine(line)
			if err != nil {
				return err
			}
			if quit {
				return nil
			}
		case evt, ok := <-sess.active:
			if !ok {
				sess.active = nil
				continue
			}
			sess.printEvent(evt)
		}
	}
}
