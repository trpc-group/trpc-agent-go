//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package processor

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestCancellationDispatch_ToolCallbacks(t *testing.T) {
	cases := []struct {
		name  string
		calls int
		err   error
	}{
		{"pre_cancelled", 0, context.Canceled},
		{"before_cancelled", 0, context.Canceled},
		{"inherited", 0, context.Canceled},
		{"background", 1, nil},
		{"without_cancel", 1, nil},
		{"cancelled_replacement", 0, context.Canceled},
		{"expired_replacement", 0, context.DeadlineExceeded},
		{"permission_error", 0, context.Canceled},
		{"permission_allow_cancelled", 0, context.Canceled},
		{"tool_cancelled", 1, context.Canceled},
		{"retry_cancelled", 1, context.Canceled},
		{"success", 1, nil},
	}
	for _, mode := range []string{"callable", "retry", "stream"} {
		for _, pluginBefore := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/plugin_before=%t/%s", mode, pluginBefore, tc.name), func(t *testing.T) {
					if tc.name == "retry_cancelled" && mode != "retry" {
						t.Skip("requires a retry policy")
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					beforeCalls, calls, pluginAfter, localAfter := 0, 0, 0, 0
					before := func(ctx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						beforeCalls++
						switch tc.name {
						case "before_cancelled":
							cancel()
						case "inherited":
							cancel()
							return &tool.BeforeToolResult{Context: context.WithValue(ctx, struct{}{}, "value")}, nil
						case "background":
							cancel()
							return &tool.BeforeToolResult{Context: context.Background()}, nil
						case "without_cancel":
							cancel()
							return &tool.BeforeToolResult{Context: context.WithoutCancel(ctx)}, nil
						case "cancelled_replacement":
							replacement, stop := context.WithCancel(context.Background())
							stop()
							return &tool.BeforeToolResult{Context: replacement}, nil
						case "expired_replacement":
							replacement, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
							defer stop()
							return &tool.BeforeToolResult{Context: replacement}, nil
						}
						return nil, nil
					}
					callbacks := tool.NewCallbacks()
					mgr := plugin.MustNewManager(&hookPlugin{name: "cancel", reg: func(r *plugin.Registry) {
						if pluginBefore {
							r.BeforeTool(before)
						}
						r.AfterTool(func(_ context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
							pluginAfter++
							require.ErrorIs(t, args.Error, tc.err)
							return nil, nil
						})
					}})
					if !pluginBefore {
						callbacks.RegisterBeforeTool(before)
					}
					callbacks.RegisterAfterTool(func(_ context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
						localAfter++
						require.ErrorIs(t, args.Error, tc.err)
						return nil, nil
					})
					inv := agent.NewInvocation(agent.WithInvocationPlugins(mgr), agent.WithInvocationRunOptions(agent.NewRunOptions(
						agent.WithToolPermissionPolicyFunc(func(ctx context.Context, _ *tool.PermissionRequest) (tool.PermissionDecision, error) {
							if tc.name == "permission_error" {
								cancel()
								return tool.PermissionDecision{}, ctx.Err()
							}
							if tc.name == "permission_allow_cancelled" {
								cancel()
							}
							return tool.PermissionDecision{Action: tool.PermissionActionAllow}, nil
						}),
					)))
					ctx = agent.NewInvocationContext(ctx, inv)
					if tc.name == "pre_cancelled" {
						cancel()
					}
					call := func(ctx context.Context, _ []byte) (any, error) {
						calls++
						require.NoError(t, ctx.Err())
						if tc.name == "tool_cancelled" {
							cancel()
							return nil, ctx.Err()
						}
						if tc.name == "retry_cancelled" {
							return nil, errors.New("retryable")
						}
						return "done", nil
					}
					var retry *tool.RetryPolicy
					if mode == "retry" {
						retry = &tool.RetryPolicy{MaxAttempts: 2, RetryOn: func(context.Context, *tool.RetryInfo) (bool, error) { cancel(); return true, nil }}
					}
					var tl tool.Tool = &mockCallableTool{declaration: &tool.Declaration{Name: "write"}, callFn: call}
					if mode == "stream" {
						tl = &cancellationStreamTool{call: func(ctx context.Context) error { _, err := call(ctx, nil); return err }}
					}
					p := NewFunctionCallResponseProcessor(false, callbacks)
					p.toolRetryPolicy = retry
					_, _, _, _, _, err := p.executeToolWithCallbacks(ctx, inv, model.ToolCall{ID: "call", Function: model.FunctionDefinitionParam{Name: "write"}}, tl, nil)
					require.ErrorIs(t, err, tc.err)
					require.Equal(t, tc.calls, calls)
					require.Equal(t, tc.calls, pluginAfter)
					require.Equal(t, tc.calls, localAfter)
					if tc.name == "pre_cancelled" {
						require.Zero(t, beforeCalls)
					} else {
						require.Equal(t, 1, beforeCalls)
					}
				})
			}
		}
	}
}

type cancellationPreparationStreamTool struct {
	cancel          context.CancelFunc
	capabilityCalls int
	calls           int
}

func (*cancellationPreparationStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: "probe"}
}

func (t *cancellationPreparationStreamTool) TRPCAgentGoStructuredStreamErrorsOptIn() bool {
	t.capabilityCalls++
	t.cancel()
	return true
}

func (t *cancellationPreparationStreamTool) StreamableCall(context.Context, []byte) (*tool.StreamReader, error) {
	t.calls++
	stream := tool.NewStream(0)
	stream.Writer.Close()
	return stream.Reader, nil
}

func TestCancellationDispatch_StreamPreparation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tl := &cancellationPreparationStreamTool{cancel: cancel}
	afterCalls := 0
	callbacks := tool.NewCallbacks().RegisterAfterTool(func(context.Context, *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
		afterCalls++
		return nil, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	_, _, _, _, _, err := p.executeToolWithCallbacks(ctx, agent.NewInvocation(), model.ToolCall{
		Function: model.FunctionDefinitionParam{Name: "probe"},
	}, tl, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, tl.capabilityCalls)
	require.Zero(t, tl.calls)
	require.Zero(t, afterCalls)
}

func TestCancellationDispatch_LiveContextCallbackTimeoutDoesNotAbortBatch(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		for _, source := range []string{"before_tool", "plugin_before_tool", "permission"} {
			t.Run(fmt.Sprintf("parallel=%t/%s", parallel, source), func(t *testing.T) {
				ctx := context.Background()
				rpcTimeoutErr := fmt.Errorf("policy service rpc: %w", context.DeadlineExceeded)
				callbacks := tool.NewCallbacks()
				var invOpts []agent.InvocationOptions
				if source == "before_tool" {
					callbacks.RegisterBeforeTool(func(_ context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						if args.ToolName == "A" {
							return nil, rpcTimeoutErr
						}
						return nil, nil
					})
				}
				if source == "plugin_before_tool" {
					mgr := plugin.MustNewManager(&hookPlugin{name: "rpc-timeout", reg: func(r *plugin.Registry) {
						r.BeforeTool(func(_ context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
							if args.ToolName == "A" {
								return nil, rpcTimeoutErr
							}
							return nil, nil
						})
					}})
					invOpts = append(invOpts, agent.WithInvocationPlugins(mgr))
				}
				if source == "permission" {
					invOpts = append(invOpts, agent.WithInvocationRunOptions(agent.NewRunOptions(
						agent.WithToolPermissionPolicyFunc(func(_ context.Context, req *tool.PermissionRequest) (tool.PermissionDecision, error) {
							if req.ToolName == "A" {
								return tool.PermissionDecision{}, rpcTimeoutErr
							}
							return tool.PermissionDecision{Action: tool.PermissionActionAllow}, nil
						}),
					)))
				}
				inv := agent.NewInvocation(invOpts...)
				var aCalls, bCalls atomic.Int32
				tools := map[string]tool.Tool{
					"A": &mockCallableTool{
						declaration: &tool.Declaration{Name: "A"},
						callFn: func(context.Context, []byte) (any, error) {
							aCalls.Add(1)
							return "unexpected-A", nil
						},
					},
					"B": &mockCallableTool{
						declaration: &tool.Declaration{Name: "B"},
						callFn: func(callCtx context.Context, _ []byte) (any, error) {
							require.NoError(t, callCtx.Err())
							bCalls.Add(1)
							return "ok-B", nil
						},
					},
				}
				p := NewFunctionCallResponseProcessor(parallel, callbacks)
				execA, errA := p.executeToolCall(
					ctx,
					inv,
					model.ToolCall{ID: "call-A", Function: model.FunctionDefinitionParam{Name: "A"}},
					tools,
					0,
					nil,
				)
				require.ErrorIs(t, errA, context.DeadlineExceeded)
				require.True(t, execA.shouldIgnoreError, "live-context RPC timeout must remain an ignorable tool error")
				var rejected *toolAdmissionError
				require.False(t, errors.As(errA, &rejected))

				calls := []model.ToolCall{
					{ID: "call-A", Function: model.FunctionDefinitionParam{Name: "A", Arguments: []byte(`{}`)}},
					{ID: "call-B", Function: model.FunctionDefinitionParam{Name: "B", Arguments: []byte(`{}`)}},
				}
				merged, err := p.handleFunctionCalls(
					ctx,
					inv,
					newToolCallResponseWithCalls(calls),
					tools,
					make(chan *event.Event, 4),
				)
				require.NoError(t, err)
				require.NotNil(t, merged)
				require.Zero(t, aCalls.Load())
				require.EqualValues(t, 1, bCalls.Load())
				require.Equal(t, []string{"call-A", "call-B"}, merged.GetToolResultIDs())
				require.Contains(t, merged.Choices[0].Message.Content, "policy service rpc")
				require.Contains(t, merged.Choices[1].Message.Content, "ok-B")
			})
		}
	}
}

func TestCancellationDispatch_BeforeToolMultiCallbackErrorUsesEffectiveContext(t *testing.T) {
	for _, source := range []string{"before_tool", "plugin_before_tool"} {
		t.Run(source+"/detached_then_rpc_timeout", func(t *testing.T) {
			parent, expire := context.WithCancel(context.Background())
			defer expire()
			ctx := controlledDeadlineContext{parent}
			rpcErr := fmt.Errorf("policy rpc: %w", context.DeadlineExceeded)

			var callbacks *tool.Callbacks
			var invOpts []agent.InvocationOptions
			if source == "before_tool" {
				callbacks = tool.NewCallbacks().
					RegisterBeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						return &tool.BeforeToolResult{Context: context.WithoutCancel(cbCtx)}, nil
					}).
					RegisterBeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						expire()
						require.NoError(t, cbCtx.Err())
						return nil, rpcErr
					})
			} else {
				mgr := plugin.MustNewManager(&hookPlugin{name: "detach-then-rpc-err", reg: func(r *plugin.Registry) {
					r.BeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						return &tool.BeforeToolResult{Context: context.WithoutCancel(cbCtx)}, nil
					})
					r.BeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						expire()
						require.NoError(t, cbCtx.Err())
						return nil, rpcErr
					})
				}})
				invOpts = append(invOpts, agent.WithInvocationPlugins(mgr))
			}

			p := NewFunctionCallResponseProcessor(false, callbacks)
			tools := map[string]tool.Tool{
				"A": &mockCallableTool{declaration: &tool.Declaration{Name: "A"}},
			}
			exec, err := p.executeToolCall(
				ctx,
				agent.NewInvocation(invOpts...),
				model.ToolCall{ID: "call-A", Function: model.FunctionDefinitionParam{Name: "A"}},
				tools,
				0,
				nil,
			)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.True(t, exec.shouldIgnoreError, "RPC timeout on a detached live effective context must remain ignorable")
			require.False(t, isToolAdmissionError(err))
		})

		t.Run(source+"/child_canceled_then_error", func(t *testing.T) {
			ctx := context.Background()
			var callbacks *tool.Callbacks
			var invOpts []agent.InvocationOptions
			if source == "before_tool" {
				callbacks = tool.NewCallbacks().
					RegisterBeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						child, stop := context.WithCancel(cbCtx)
						stop()
						return &tool.BeforeToolResult{Context: child}, nil
					}).
					RegisterBeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						return nil, cbCtx.Err()
					})
			} else {
				mgr := plugin.MustNewManager(&hookPlugin{name: "child-cancel-then-err", reg: func(r *plugin.Registry) {
					r.BeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						child, stop := context.WithCancel(cbCtx)
						stop()
						return &tool.BeforeToolResult{Context: child}, nil
					})
					r.BeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						return nil, cbCtx.Err()
					})
				}})
				invOpts = append(invOpts, agent.WithInvocationPlugins(mgr))
			}

			p := NewFunctionCallResponseProcessor(false, callbacks)
			tools := map[string]tool.Tool{
				"A": &mockCallableTool{declaration: &tool.Declaration{Name: "A"}},
			}
			exec, err := p.executeToolCall(
				ctx,
				agent.NewInvocation(invOpts...),
				model.ToolCall{ID: "call-A", Function: model.FunctionDefinitionParam{Name: "A"}},
				tools,
				0,
				nil,
			)
			require.ErrorIs(t, err, context.Canceled)
			require.False(t, exec.shouldIgnoreError, "cancellation of callback-replaced effective context must be treated as admission rejection")
			require.True(t, isToolAdmissionError(err))
		})
	}
}
