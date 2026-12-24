//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package llmflow

import (
	"context"
	"fmt"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	imodelrequest "trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	itelemetry "trpc.group/trpc-go/trpc-agent-go/internal/telemetry"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

var (
	// benchCountSink and benchRespSink prevent the compiler from optimizing away the benchmarked work.
	benchRespSink  *model.Response
	benchCountSink int
)

type benchChanModel struct {
	responses []*model.Response
}

func (m *benchChanModel) GenerateContent(ctx context.Context, request *model.Request) (<-chan *model.Response, error) {
	ch := make(chan *model.Response)
	go func() {
		for _, resp := range m.responses {
			ch <- resp
		}
		close(ch)
	}()
	return ch, nil
}

func (m *benchChanModel) Info() model.Info {
	return model.Info{Name: "benchChanModel"}
}

type benchIterModel struct {
	responses []*model.Response
}

func (m *benchIterModel) GenerateContent(ctx context.Context, request *model.Request) (<-chan *model.Response, error) {
	ch := make(chan *model.Response)
	close(ch)
	return ch, nil
}

func (m *benchIterModel) GenerateContentIter(ctx context.Context, request *model.Request) (model.Seq[*model.Response], error) {
	return func(yield func(*model.Response) bool) {
		for _, resp := range m.responses {
			if !yield(resp) {
				return
			}
		}
	}, nil
}

func (m *benchIterModel) Info() model.Info {
	return model.Info{Name: "benchIterModel"}
}

type benchTailoringIterModel struct {
	record *imodelrequest.TokenTailoringRecord
}

func (m *benchTailoringIterModel) GenerateContent(
	context.Context,
	*model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response)
	close(ch)
	return ch, nil
}

func (m *benchTailoringIterModel) GenerateContentIter(
	ctx context.Context,
	_ *model.Request,
) (model.Seq[*model.Response], error) {
	if m.record != nil {
		imodelrequest.RecordTokenTailoring(ctx, *m.record)
	}
	return func(yield func(*model.Response) bool) {
		yield(&model.Response{Done: true})
	}, nil
}

func (m *benchTailoringIterModel) Info() model.Info {
	return model.Info{Name: "benchTailoringIterModel"}
}

func makeBenchResponses(n int) []*model.Response {
	responses := make([]*model.Response, n)
	for i := 0; i < n; i++ {
		responses[i] = &model.Response{Created: int64(i + 1)}
	}
	return responses
}

func consumeSeq(seq model.Seq[*model.Response]) (checksum int, last *model.Response) {
	seq(func(resp *model.Response) bool {
		checksum += int(resp.Created)
		last = resp
		return true
	})
	return checksum, last
}

func BenchmarkGenerateContentSeq(b *testing.B) {
	ctx := context.Background()
	f := new(Flow)
	invocation := &agent.Invocation{AgentName: "bench"}
	request := &model.Request{
		Messages: []model.Message{model.NewUserMessage("benchmark request")},
	}

	for _, n := range []int{1, 16, 256, 1024} {
		b.Run(fmt.Sprintf("Channel/n=%d", n), func(b *testing.B) {
			invocation.Model = &benchChanModel{responses: makeBenchResponses(n)}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				seq, _, err := f.generateContentSeq(ctx, invocation, request, invocation.Model)
				if err != nil {
					b.Fatal(err)
				}
				benchCountSink, benchRespSink = consumeSeq(seq)
			}
		})

		b.Run(fmt.Sprintf("Iter/n=%d", n), func(b *testing.B) {
			invocation.Model = &benchIterModel{responses: makeBenchResponses(n)}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				seq, _, err := f.generateContentSeq(ctx, invocation, request, invocation.Model)
				if err != nil {
					b.Fatal(err)
				}
				benchCountSink, benchRespSink = consumeSeq(seq)
			}
		})
	}
}

func BenchmarkStreamingResponseProcessorUpdateMetricsState(b *testing.B) {
	for _, itemCount := range []int{16, 256} {
		b.Run(fmt.Sprintf("SummaryItems/%d", itemCount), func(b *testing.B) {
			base := &agent.Invocation{
				InvocationID: "invocation-id",
				AgentName:    "bench-agent",
				Session: &session.Session{
					ID:      "session-id",
					UserID:  "user-id",
					AppName: "app-name",
				},
			}
			items := make([]summaryview.Item, itemCount)
			for i := range items {
				items[i] = summaryview.Item{
					Message: model.Message{
						Role:    model.RoleUser,
						Content: "benchmark model-visible history",
					},
					EffectiveEvent: event.Event{
						ID: fmt.Sprintf("event-%d", i),
						StateDelta: map[string][]byte{
							"benchmark": make([]byte, 1024),
						},
					},
					RequestIndex: i,
				}
			}
			summaryview.AttachProjection(base, &summaryview.View{
				SessionID: "session-id",
				Items:     items,
			})
			current := &agent.Invocation{
				Session: &session.Session{
					ID:      "updated-session-id",
					UserID:  "updated-user-id",
					AppName: "updated-app-name",
				},
			}
			processor := &streamingResponseProcessor{
				currentInvocation:       current,
				observabilityInvocation: base,
				tracker: itelemetry.NewChatMetricsTracker(
					context.Background(),
					base,
					&model.Request{},
					nil,
					nil,
					nil,
				),
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				processor.updateMetricsState()
			}
		})
	}
}

func BenchmarkCallLLMTokenTailoringDiagnostics(b *testing.B) {
	oldDebugfContext := log.DebugfContext
	oldInfofContext := log.InfofContext
	oldWarnfContext := log.WarnfContext
	log.DebugfContext = func(context.Context, string, ...any) {}
	log.InfofContext = func(context.Context, string, ...any) {}
	log.WarnfContext = func(context.Context, string, ...any) {}
	b.Cleanup(func() {
		log.DebugfContext = oldDebugfContext
		log.InfofContext = oldInfofContext
		log.WarnfContext = oldWarnfContext
	})

	for _, messageCount := range []int{16, 256} {
		messages := make([]model.Message, messageCount)
		items := make([]summaryview.Item, 0, messageCount-2)
		for i := range messages {
			messages[i] = model.NewUserMessage("benchmark model-visible history")
			if i > 0 && i < messageCount-1 {
				items = append(items, summaryview.Item{
					Message:      messages[i],
					RequestIndex: i,
				})
			}
		}
		request := &model.Request{Messages: messages}

		for _, tc := range []struct {
			name   string
			record *imodelrequest.TokenTailoringRecord
		}{
			{name: "Unchanged"},
			{
				name: "Collapsed",
				record: &imodelrequest.TokenTailoringRecord{
					Provider:       "bench.Model",
					MaxInputTokens: 1024,
					BeforeMessages: messageCount,
					AfterMessages:  2,
				},
			},
		} {
			b.Run(fmt.Sprintf("%s/Messages=%d", tc.name, messageCount), func(b *testing.B) {
				ctx := context.Background()
				callModel := &benchTailoringIterModel{record: tc.record}
				invocation := agent.NewInvocation(
					agent.WithInvocationModel(callModel),
				)
				summaryview.AttachProjection(invocation, &summaryview.View{
					ContentRequestLength: len(messages),
					Items:                items,
				})
				f := new(Flow)

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_, seq, _, err := f.callLLM(
						ctx,
						invocation,
						request,
						callModel,
					)
					if err != nil {
						b.Fatal(err)
					}
					benchCountSink, benchRespSink = consumeSeq(seq)
				}
			})
		}
	}
}
