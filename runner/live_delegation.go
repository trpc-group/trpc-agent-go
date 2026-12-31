//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	delegationToolDelegate = "delegate_task"
	delegationToolSteer    = "steer_task"
	delegationToolCancel   = "cancel_task"

	defaultDelegationProgressInterval = 3 * time.Second
)

// delegationController bridges a real-time voice/video front-end with an
// asynchronous backend agent runner (Mode 3: Voice Concierge / Client Delegation).
type delegationController struct {
	handle           *liveSessionHandle
	cfg              *live.DelegationConfig
	progressInterval time.Duration

	mu    sync.Mutex
	tasks map[string]context.CancelFunc
}

func newDelegationController(h *liveSessionHandle, cfg *live.DelegationConfig) *delegationController {
	interval := cfg.ProgressInterval
	if interval <= 0 {
		interval = defaultDelegationProgressInterval
	}
	return &delegationController{
		handle:           h,
		cfg:              cfg,
		progressInterval: interval,
		tasks:            make(map[string]context.CancelFunc),
	}
}

func (c *delegationController) handleNativeDelegation(req live.DelegationRequest) {
	instruction := strings.TrimSpace(req.Intent)
	if instruction == "" {
		instruction = c.latestUserContext()
	}
	if instruction == "" {
		instruction = "handle the user's latest request"
	}
	taskID := req.CallID
	if taskID == "" {
		taskID = "dlg-" + uuid.NewString()
	}
	c.startTask(taskID, instruction)
}

func (c *delegationController) latestUserContext() string {
	c.handle.mu.Lock()
	defer c.handle.mu.Unlock()
	for i := len(c.handle.historySnapshot) - 1; i >= 0; i-- {
		if c.handle.historySnapshot[i].Role == model.RoleUser {
			return c.handle.historySnapshot[i].Content
		}
	}
	return ""
}

func (c *delegationController) startTask(taskID, instruction string) {
	taskCtx, cancel := context.WithCancel(c.handle.ctx)
	c.mu.Lock()
	c.tasks[taskID] = cancel
	c.mu.Unlock()

	c.handle.wg.Add(1)
	go func() {
		defer c.handle.wg.Done()
		defer func() {
			cancel()
			c.mu.Lock()
			delete(c.tasks, taskID)
			c.mu.Unlock()
		}()
		c.runTask(taskCtx, taskID, instruction)
	}()
}

func (c *delegationController) runTask(ctx context.Context, taskID, instruction string) {
	events, err := c.cfg.Target.RunDelegated(
		ctx,
		c.handle.userID,
		c.handle.sessionID,
		taskID,
		c.cfg.TargetAgentName,
		model.NewUserMessage(instruction),
	)
	if err != nil {
		c.sendUpdate(taskID, fmt.Sprintf("Background task %s failed to start: %v", taskID, err), true)
		return
	}

	var finalText strings.Builder
	lastProgress := time.Now()
	for ev := range events {
		if ev == nil || ev.Response == nil {
			continue
		}
		if ev.Error != nil {
			c.sendUpdate(taskID, fmt.Sprintf("Background task %s encountered an error: %s", taskID, ev.Error.Message), true)
			return
		}
		if len(ev.Choices) == 0 {
			continue
		}
		ch := ev.Choices[0]
		if ev.IsPartial {
			if ch.Delta.Content != "" && time.Since(lastProgress) >= c.progressInterval {
				lastProgress = time.Now()
				c.sendUpdate(taskID, fmt.Sprintf("Background task %s progress update: still working.", taskID), false)
			}
			continue
		}
		if ch.Message.Role == model.RoleAssistant && strings.TrimSpace(ch.Message.Content) != "" {
			finalText.Reset()
			finalText.WriteString(ch.Message.Content)
		}
	}

	summary := strings.TrimSpace(finalText.String())
	if summary == "" {
		summary = "Background task completed."
	}
	c.sendUpdate(taskID, fmt.Sprintf("Background task %s completed. Result: %s", taskID, summary), true)
}

func (c *delegationController) sendUpdate(callID, text string, final bool) {
	if c.handle.ctx.Err() != nil {
		return
	}
	in := live.Input{
		DelegationUpdate: &live.DelegationUpdate{
			CallID:       callID,
			Instructions: text,
			Final:        final,
		},
	}
	if err := c.handle.sendToModel(c.handle.ctx, in); err != nil {
		// Fallback for models that do not natively handle DelegationUpdate: inject as a system/user update message.
		msg := model.NewUserMessage("[System Delegation Update] " + text)
		if fbErr := c.handle.sendToModel(c.handle.ctx, live.Input{Message: &msg}); fbErr != nil && c.handle.ctx.Err() == nil {
			log.WarnfContext(c.handle.ctx, "live delegation update send failed: %v (fallback: %v)", err, fbErr)
		}
	}
}

func (c *delegationController) cancelAll() {
	c.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(c.tasks))
	ids := make([]string, 0, len(c.tasks))
	for id, fn := range c.tasks {
		ids = append(ids, id)
		cancels = append(cancels, fn)
		delete(c.tasks, id)
	}
	c.mu.Unlock()

	for _, id := range ids {
		c.cfg.Target.CancelDelegated(id)
	}
	for _, fn := range cancels {
		fn()
	}
}

func (c *delegationController) buildTools() []tool.Tool {
	return []tool.Tool{
		&delegationFuncTool{
			decl: &tool.Declaration{
				Name:        delegationToolDelegate,
				Description: "Dispatch a complex, multi-step, or long-running request to the asynchronous backend agent so the voice conversation stays responsive.",
				InputSchema: &tool.Schema{
					Type:     "object",
					Required: []string{"instruction"},
					Properties: map[string]*tool.Schema{
						"instruction": {Type: "string", Description: "Clear task instruction for the backend agent."},
					},
				},
			},
			fn: c.callDelegateTool,
		},
		&delegationFuncTool{
			decl: &tool.Declaration{
				Name:        delegationToolSteer,
				Description: "Send updated instructions to an active background task without restarting it.",
				InputSchema: &tool.Schema{
					Type:     "object",
					Required: []string{"task_id", "instruction"},
					Properties: map[string]*tool.Schema{
						"task_id":     {Type: "string", Description: "Active background task ID returned by delegate_task."},
						"instruction": {Type: "string", Description: "Updated steering instruction."},
					},
				},
			},
			fn: c.callSteerTool,
		},
		&delegationFuncTool{
			decl: &tool.Declaration{
				Name:        delegationToolCancel,
				Description: "Cancel an active background task by task ID.",
				InputSchema: &tool.Schema{
					Type:     "object",
					Required: []string{"task_id"},
					Properties: map[string]*tool.Schema{
						"task_id": {Type: "string", Description: "Active background task ID to cancel."},
					},
				},
			},
			fn: c.callCancelTool,
		},
	}
}

func (c *delegationController) callDelegateTool(_ context.Context, raw []byte) (any, error) {
	var req struct {
		Instruction string `json:"instruction"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("invalid delegate_task args: %w", err)
	}
	if strings.TrimSpace(req.Instruction) == "" {
		return nil, fmt.Errorf("instruction is required")
	}
	taskID := "task-" + uuid.NewString()
	c.startTask(taskID, req.Instruction)
	return map[string]string{
		"task_id": taskID,
		"status":  "accepted",
	}, nil
}

func (c *delegationController) callSteerTool(_ context.Context, raw []byte) (any, error) {
	var req struct {
		TaskID      string `json:"task_id"`
		Instruction string `json:"instruction"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("invalid steer_task args: %w", err)
	}
	if err := c.cfg.Target.SteerDelegated(req.TaskID, model.NewUserMessage(req.Instruction)); err != nil {
		return nil, err
	}
	return map[string]string{"task_id": req.TaskID, "status": "steered"}, nil
}

func (c *delegationController) callCancelTool(_ context.Context, raw []byte) (any, error) {
	var req struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("invalid cancel_task args: %w", err)
	}
	c.mu.Lock()
	cancelFn := c.tasks[req.TaskID]
	delete(c.tasks, req.TaskID)
	c.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	canceled := c.cfg.Target.CancelDelegated(req.TaskID)
	return map[string]any{"task_id": req.TaskID, "canceled": canceled || cancelFn != nil}, nil
}

type delegationFuncTool struct {
	decl *tool.Declaration
	fn   func(ctx context.Context, raw []byte) (any, error)
}

func (t *delegationFuncTool) Declaration() *tool.Declaration { return t.decl }
func (t *delegationFuncTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	return t.fn(ctx, jsonArgs)
}
