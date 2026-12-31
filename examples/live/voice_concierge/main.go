//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Command voice_concierge demonstrates Mode 3 Dual-Layer Delegation:
// a low-latency real-time voice front-end paired with an asynchronous
// backend trpc-agent-go Runner (LLMAgent) for heavy multi-step reasoning.
//
//   - With -provider=gptlive: uses OpenAI GPT-Live native client delegation
//     (session.delegation.created -> backend Runner -> session.instructions.append).
//   - With -provider=gemini|openai|hunyuan: LiveRunner automatically registers
//     delegate_task, steer_task, and cancel_task tools backed by SteerableRunner.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
	geminilive "trpc.group/trpc-go/trpc-agent-go/model/gemini/live"
	openairealtime "trpc.group/trpc-go/trpc-agent-go/model/realtime/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

// slowBackendCoderModel simulates a heavy background coding/research agent that
// takes a few seconds to analyze a repository and produce a structured summary.
// In production, replace this with model/openai, model/gemini, agent/codex, or agent/claudecode.
type slowBackendCoderModel struct {
	delay time.Duration
}

func (m *slowBackendCoderModel) Info() model.Info { return model.Info{Name: "simulated-backend-coder"} }

func (m *slowBackendCoderModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 2)
	go func() {
		defer close(ch)
		var lastPrompt string
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == model.RoleUser {
				lastPrompt = req.Messages[i].Content
				break
			}
		}
		log.Printf("[backend LLMAgent] started heavy task: %q", lastPrompt)
		select {
		case <-ctx.Done():
			log.Printf("[backend LLMAgent] task canceled: %v", ctx.Err())
			return
		case <-time.After(m.delay):
		}
		reply := fmt.Sprintf("Analysis finished for %q: found 2 flaky tests in auth_test.go and prepared a clean patch.", lastPrompt)
		log.Printf("[backend LLMAgent] completed -> injecting summary back to voice front-end")
		ch <- &model.Response{
			ID:      "backend-resp-1",
			Object:  model.ObjectTypeChatCompletion,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage(reply)}},
		}
	}()
	return ch, nil
}

func main() {
	provider := flag.String("provider", "gemini", "Front-end live provider: gptlive | gemini | openai | hunyuan")
	modelName := flag.String("model", "", "Override front-end model name")
	taskPrompt := flag.String("prompt", "Please inspect the failing auth tests in the repository and summarize the root cause.", "User request to delegate to the backend agent")
	backendDelay := flag.Duration("backend-delay", 2*time.Second, "Simulated heavy backend agent runtime")
	flag.Parse()

	frontModel, delegationMode, err := buildFrontModel(*provider, *modelName)
	if err != nil {
		log.Fatalf("init front-end model: %v", err)
	}

	// 1. Build the asynchronous backend brain (any trpc-agent-go Runner works here:
	// LLMAgent, GraphAgent, agent/codex, agent/claudecode, or a2aagent).
	backendAgent := llmagent.New("backend-coder",
		llmagent.WithModel(&slowBackendCoderModel{delay: *backendDelay}),
	)
	backendRunner := runner.NewRunner("concierge-backend", backendAgent)
	defer func() { _ = backendRunner.Close() }()

	// 2. Build the real-time voice front-end LiveRunner wired to the backend via DelegationTarget.
	frontRunner := runner.NewRunner("concierge-front", llmagent.New("voice-concierge"), runner.WithLiveModel(frontModel))
	defer func() { _ = frontRunner.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ls, events, err := frontRunner.(runner.LiveRunner).RunLive(ctx, "concierge-user", "concierge-sess-1", live.RunConfig{
		Session: live.SessionConfig{
			Instructions: "You are a real-time Voice Concierge. For any coding, repository inspection, or multi-step analysis request, immediately delegate it to the background specialist and reassure the user briefly while waiting for the result.",
			Delegation: &live.DelegationConfig{
				Mode:             delegationMode,
				Target:           runner.NewDelegationTarget(backendRunner),
				ProgressInterval: 3 * time.Second,
			},
		},
		IdleTimeout: 2 * time.Minute,
	})
	if err != nil {
		log.Fatalf("start concierge session: %v", err)
	}
	defer func() { _ = ls.Close() }()

	log.Printf("Voice Concierge ready (provider=%s, nativeDelegation=%v)", *provider, frontModel.Capabilities().SupportsDelegation)
	if err := ls.SendMessage(ctx, model.NewUserMessage(*taskPrompt)); err != nil {
		log.Fatalf("send user request: %v", err)
	}

	observeConciergeEvents(ctx, events)
}

func buildFrontModel(provider, modelName string) (live.Model, live.DelegationMode, error) {
	switch provider {
	case "gptlive":
		if modelName == "" {
			modelName = "gpt-live-1.2"
		}
		m, err := openairealtime.NewGPTLive(modelName)
		return m, live.DelegationModeClient, err
	case "gemini":
		if modelName == "" {
			modelName = "gemini-4-live"
		}
		m, err := geminilive.New(modelName)
		return m, live.DelegationModeNone, err
	case "openai":
		if modelName == "" {
			modelName = "gpt-realtime-2.1-mini"
		}
		m, err := openairealtime.NewOpenAIRealtime(modelName)
		return m, live.DelegationModeNone, err
	case "hunyuan":
		m, err := openairealtime.NewHunyuanRealtime()
		return m, live.DelegationModeNone, err
	default:
		return nil, live.DelegationModeNone, fmt.Errorf("unsupported provider %q", provider)
	}
}

func observeConciergeEvents(ctx context.Context, events <-chan *live.Event) {
	var turns int
	var transcript strings.Builder
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			switch ev.Type {
			case live.EventDelegationRequested:
				if ev.Delegation != nil {
					fmt.Printf("[native delegation] call_id=%s intent=%q\n", ev.Delegation.CallID, ev.Delegation.Intent)
				}
			case live.EventToolCall:
				if ev.ToolCall != nil {
					fmt.Printf("[concierge tool] %s(%s)\n", ev.ToolCall.Name, ev.ToolCall.Arguments)
				}
			case live.EventToolResult:
				if ev.ToolResult != nil {
					fmt.Printf("[concierge ack] %s => %s\n", ev.ToolResult.Name, ev.ToolResult.Output)
				}
			case live.EventTranscriptDelta:
				if ev.Transcript != nil && ev.Transcript.Role == model.RoleAssistant {
					transcript.WriteString(ev.Transcript.Text)
				}
			case live.EventTurnComplete:
				turns++
				if text := strings.TrimSpace(transcript.String()); text != "" {
					fmt.Printf("[voice turn #%d] %s\n", turns, text)
					transcript.Reset()
				}
				if turns >= 2 {
					return
				}
			case live.EventError:
				if ev.Error != nil {
					log.Printf("[error] %s: %s", ev.Error.Code, ev.Error.Message)
				}
			}
		}
	}
}
