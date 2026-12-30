//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openairesponses_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/sqlite"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestVideoWindowDuringReadAndNextTurn(t *testing.T) {
	t.Run("read", func(t *testing.T) { testVideoWindow(t, "read", videoRead) })
	t.Run("metadata", func(t *testing.T) { testVideoWindow(t, "metadata", videoMeta) })
}

func testVideoWindow(t *testing.T, action, output string) {
	callType := "video_" + action + "_call"
	readerCall := action + ":v1"
	for _, stream := range []bool{false, true} {
		for _, limit := range []int{0, 1, 2, 3} {
			t.Run(fmt.Sprintf("stream=%t/limit=%d", stream, limit), func(t *testing.T) {
				server, srv := newSearchServer(t, output)
				reader := &renderReader{}
				a := llmagent.New("watch",
					llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
					llmagent.WithMaxHistoryRuns(limit),
					llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
				r := runner.NewRunner("watch", a)
				defer r.Close()
				clip := model.NewUserMessage("read now")
				clip.AddVideoAssetID("v1")
				// This exchange needs a source, a call and its result.
				fits := limit == 0 || limit >= 3
				if fits {
					server.script(messageOutput("first", "ready"))
				}
				_, failures := runSearch(t, r, clip)
				if !fits {
					require.Contains(t, fmt.Sprint(failures), "no matching client video reference")
					require.Len(t, server.requests(), 1)
				} else {
					require.Empty(t, failures)
					requests := server.requests()
					require.Len(t, requests, 2)
					require.Contains(t, string(requests[1]["input"]), callType+"_output")
				}
				require.Equal(t, []string{readerCall}, reader.calls)
				server.script(messageOutput("next", "title"))
				events, failures := runSearch(t, r, model.NewUserMessage("write a title"))
				require.Empty(t, failures)
				require.Equal(t, "title", finalText(events))
				require.Equal(t, []string{readerCall}, reader.calls)
				requests := server.requests()
				raw := string(requests[len(requests)-1]["input"])
				require.Contains(t, raw, "write a title")
				if limit == 0 {
					require.Contains(t, raw, callType+"_output")
				} else {
					require.NotContains(t, raw, "input_video_reference")
					require.NotContains(t, raw, callType)
				}
				if fits {
					require.Contains(t, raw, "ready")
				}
				if limit == 3 {
					server.script(output, messageOutput("again", "ready again"))
					events, failures = runSearch(t, r, clip)
					require.Empty(t, failures)
					require.Equal(t, "ready again", finalText(events))
					require.Equal(t, []string{readerCall, readerCall}, reader.calls)
				}
			})
		}
	}
}

func TestVideoWindowKeepsAnswersAndLateAttachments(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, hosted := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/hosted=%t", stream, hosted), func(t *testing.T) {
				first := []string{videoMeta, videoRead, messageOutput("answer", "spoken")}
				limit := 6 // cut only the user message with the original source
				if hosted {
					first = []string{hostedVideoRound}
					limit = 2
				}
				server, srv := newSearchServer(t, first...)
				reader := &renderReader{}
				m := newSearchModel(srv)
				if !hosted {
					m = newSearchModel(srv, responses.WithClientVideoRead(reader))
				}
				a := llmagent.New("watch", llmagent.WithModel(m), llmagent.WithMaxHistoryRuns(limit),
					llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
				r := runner.NewRunner("watch", a)
				defer r.Close()
				msg := model.NewUserMessage("listen")
				if hosted {
					msg.AddVideoFileID("file-demo")
				} else {
					msg.AddVideoAssetID("v1")
				}
				_, failures := runSearch(t, r, msg)
				require.Empty(t, failures)
				msg.Content = "listen again"
				server.script(messageOutput("follow", "ok"))
				_, failures = runSearch(t, r, msg)
				require.Empty(t, failures)
				requests := server.requests()
				raw := string(requests[len(requests)-1]["input"])
				require.Contains(t, raw, "spoken")
				require.NotContains(t, raw, "video_read_call")
				require.NotContains(t, raw, "video_metadata_call")
				require.Equal(t, 1, strings.Count(raw, "input_video_reference"))
				if !hosted {
					require.Contains(t, raw, "opaque")
					require.Equal(t, []string{"metadata:v1", "read:v1"}, reader.calls)
				}
			})
		}
	}
}

func renderVideoTool(text string) tool.Tool {
	return function.NewFunctionTool(func(context.Context, struct{ Prompt string }) (model.ToolResultContent, error) {
		return model.ToolResultContent{
			{Type: model.ContentTypeText, Text: &text},
			{Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "v1"}},
		}, nil
	}, function.WithName("render"), function.WithDescription("Render the requested scene."))
}

func TestVideoWindowWithToolResultImage(t *testing.T) {
	server, srv := newSearchServer(t, renderFirst, videoRead, messageOutput("answer", "blue car"), messageOutput("next", "title"))
	reader := &renderReader{}
	const preview = "https://example.org/preview.png"
	callbacks := tool.NewCallbacks().RegisterToolResultMessages(func(_ context.Context, in *tool.ToolResultMessagesInput) (any, error) {
		// Responses keeps the image on the receipt. The adapter projects
		// the video reference after the function output on the wire.
		receipt := in.DefaultToolMessage.(model.Message)
		receipt.AddImageURL(preview, "")
		return receipt, nil
	})
	// Five slots fit the user prompt, render call and receipt with its
	// attached preview, and the native video read and result.
	a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
		llmagent.WithTools([]tool.Tool{renderVideoTool("ready")}), llmagent.WithToolCallbacks(callbacks),
		llmagent.WithMaxHistoryRuns(5))
	r := runner.NewRunner("watch", a)
	defer r.Close()
	_, failures := runSearch(t, r, model.NewUserMessage("check the render"))
	require.Empty(t, failures)
	_, failures = runSearch(t, r, model.NewUserMessage("write a title"))
	require.Empty(t, failures)
	requests := server.requests()
	require.Len(t, requests, 4)
	current := conversationItems(t, requests[2]["input"])
	require.Equal(t, []string{"message:user", "function_call", "function_call_output", "message:user",
		"video_read_call", "video_read_call_output"}, inputTypes(current))
	require.Contains(t, string(current[0].Content), "check the render")
	require.Contains(t, string(current[2].Output), preview)
	require.Contains(t, string(current[3].Content), "input_video_reference")
	next := string(requests[3]["input"])
	require.Contains(t, next, "blue car")
	require.NotContains(t, next, preview)
	require.NotContains(t, next, "video_read_call")
	require.NotContains(t, next, "input_video_reference")
	require.Equal(t, []string{"read:v1"}, reader.calls)
}

func TestVideoToolCompactionKeepsOnlyEligibleSources(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		force, keep, user    bool
		recent               int
		wantSource, wantText bool
	}{
		{name: "threshold", wantSource: true},
		{name: "explicit clean", force: true},
		{name: "independent user", force: true, user: true, wantSource: true},
		{name: "keep wins", force: true, keep: true, wantSource: true, wantText: true},
		{name: "protected", force: true, recent: 1, wantSource: true, wantText: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, srv := newSearchServer(t, renderFirst, videoRead, messageOutput("answer", "spoken"), messageOutput("next", "ok"))
			reader := &renderReader{}
			cfg := &llmagent.ToolResultCompactionConfig{}
			if tc.force {
				cfg.ForceCleanToolNames = []string{"render"}
			}
			if tc.keep {
				cfg.KeepToolNames = []string{"render"}
			}
			a := llmagent.New("watch",
				llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithTools([]tool.Tool{renderVideoTool(strings.Repeat("render-log ", 4096))}),
				llmagent.WithEnableContextCompaction(true),
				llmagent.WithContextCompactionKeepRecentRequests(tc.recent),
				llmagent.WithContextCompactionToolResultMaxTokens(512),
				llmagent.WithToolResultCompactionConfig(cfg))
			// Wait for the second turn so that the render result is historical
			// and the compaction policy has taken effect before summarizing.
			const followUp = "write a caption"
			svc := inmemory.NewSessionService(inmemory.WithCascadeFullSessionSummary(false),
				inmemory.WithSummarizer(videoSummary{after: followUp}))
			defer svc.Close()
			r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
			defer r.Close()
			msg := model.NewUserMessage("render and read")
			if tc.user {
				msg.AddVideoAssetID("v1")
			}
			_, failures := runSearch(t, r, msg)
			require.Empty(t, failures)
			_, failures = runSearch(t, r, model.NewUserMessage(followUp))
			require.Empty(t, failures)
			requests := server.requests()
			require.Len(t, requests, 4)
			raw := string(requests[3]["input"])
			require.Contains(t, raw, "spoken")
			require.Contains(t, raw, "function_call_output")
			require.Equal(t, tc.wantText, strings.Contains(raw, "render-log"))
			require.Equal(t, tc.wantSource, strings.Contains(raw, "input_video_reference"))
			require.Equal(t, tc.wantSource, strings.Contains(raw, "video_read_call_output"))
			require.Equal(t, []string{"read:v1"}, reader.calls)

			key := session.Key{AppName: "watch", UserID: "user", SessionID: "session"}
			var sum *session.Summary
			require.Eventually(t, func() bool {
				sess, err := svc.GetSession(t.Context(), key)
				if err != nil || sess == nil {
					return false
				}
				sum = sess.Summaries["watch"]
				return sum != nil
			}, 5*time.Second, 10*time.Millisecond)
			if tc.wantSource {
				require.Equal(t, []session.VideoReference{{AssetID: "v1"}}, sum.VideoRefs)
			} else {
				require.Empty(t, sum.VideoRefs)
			}
		})
	}
}

type videoSummary struct {
	resumeHistorySummarizer
	after       string
	afterRender bool
}

func (s videoSummary) ShouldSummarize(sess *session.Session) bool {
	for _, e := range sess.Events {
		if e.Response != nil && len(e.Choices) > 0 {
			msg := e.Choices[0].Message
			if s.afterRender && msg.Role == model.RoleTool && msg.ToolName == "render" {
				return true
			}
			if s.after != "" && msg.Role == model.RoleUser && msg.Content == s.after {
				return true
			}
		}
	}
	return false
}

func (videoSummary) Summarize(context.Context, *session.Session) (string, error) {
	return "Earlier work is complete.", nil
}

func TestSummaryVideoReopensAndResumes(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, renderFirst, messageOutput("first", "ready"), messageOutput("second", "next"),
				videoRead, messageOutput("third", "blue"))
			reader := &renderReader{}
			a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithAddSessionSummary(true), llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
				llmagent.WithTools([]tool.Tool{renderVideoTool("render-log")}))
			path := filepath.Join(t.TempDir(), "watch.db")
			key := session.Key{AppName: "watch", UserID: "user", SessionID: "session"}
			open := func(limit int) *sqlite.Service {
				db, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				svc, err := sqlite.NewService(db, sqlite.WithSummarizer(videoSummary{}),
					sqlite.WithSessionEventLimit(limit), sqlite.WithEnableAsyncPersist(false))
				require.NoError(t, err)
				return svc
			}
			for _, q := range []string{"render a clip", "continue"} {
				svc := open(100)
				r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
				_, failures := runSearch(t, r, model.NewUserMessage(q))
				require.Empty(t, failures)
				require.NoError(t, r.Close())
				sess, err := svc.GetSession(t.Context(), key)
				require.NoError(t, err)
				require.NoError(t, svc.CreateSessionSummary(t.Context(), sess, "watch", true))
				saved, err := svc.GetSession(t.Context(), key)
				require.NoError(t, err)
				sum := saved.Summaries["watch"]
				require.NotNil(t, sum)
				require.Equal(t, []session.VideoReference{{AssetID: "v1"}}, sum.VideoRefs)
				payload, err := json.Marshal(sum)
				require.NoError(t, err)
				require.NotContains(t, string(payload), "render-log")
				require.NoError(t, svc.Close())
			}
			// The original function result is outside the storage window.
			for _, resume := range []bool{false, true} {
				svc := open(3)
				sess, err := svc.GetSession(t.Context(), key)
				require.NoError(t, err)
				for _, evt := range sess.Events {
					if evt.Response != nil {
						for _, c := range evt.Choices {
							for _, part := range c.Message.ContentParts {
								require.Nil(t, part.Video)
							}
						}
					}
				}
				r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
				reader.fail = !resume
				if !resume {
					_, failures := runSearch(t, r, model.NewUserMessage("read it now"))
					require.Contains(t, fmt.Sprint(failures), "reader unavailable")
				} else {
					events, failures := runSearch(t, r, model.Message{}, agent.WithResume(true))
					require.Empty(t, failures)
					require.Equal(t, "blue", finalText(events))
				}
				require.NoError(t, r.Close())
				require.NoError(t, svc.Close())
			}
			require.Equal(t, []string{"read:v1", "read:v1"}, reader.calls)
			requests := server.requests()
			require.Len(t, requests, 5)
			for _, req := range requests[2:] {
				input := conversationItems(t, req["input"])
				require.NotEmpty(t, input)
				require.JSONEq(t, `[{"type":"input_video_reference","execution":"client","video_id":"v1"}]`, string(input[0].Content))
				require.Equal(t, 1, strings.Count(string(req["input"]), "input_video_reference"))
			}
		})
	}
}

func TestVideoToolResultSurvivesSummaryTailCompaction(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, renderFirst, videoRead, messageOutput("answer", "blue"),
				videoMeta, messageOutput("duration", "four seconds"))
			reader := &renderReader{}
			const prompt = "render and inspect"
			a := llmagent.New("watch",
				llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
				llmagent.WithTools([]tool.Tool{renderVideoTool(strings.Repeat("render-log ", 4096))}),
				llmagent.WithAddSessionSummary(true),
				llmagent.WithSyncSummaryIntraRun(true),
				llmagent.WithEnableContextCompaction(true),
				llmagent.WithContextCompactionToolResultMaxTokens(512))
			svc := inmemory.NewSessionService(inmemory.WithSummarizer(videoSummary{after: prompt}))
			defer svc.Close()
			r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
			defer r.Close()

			events, failures := runSearch(t, r, model.NewUserMessage(prompt))
			require.Empty(t, failures)
			require.Equal(t, "blue", finalText(events))
			require.Equal(t, []string{"read:v1"}, reader.calls)
			requests := server.requests()
			require.Len(t, requests, 3)
			raw := string(requests[1]["input"])
			require.NotContains(t, raw, "render-log")
			require.Contains(t, raw, "video_ids")
			require.Equal(t, 1, strings.Count(raw, "input_video_reference"))

			// The temporary tool round is gone. Only the summary can supply v1.
			events, failures = runSearch(t, r, model.NewUserMessage("how long is the clip?"))
			require.Empty(t, failures)
			require.Equal(t, "four seconds", finalText(events))
			require.Equal(t, []string{"read:v1", "metadata:v1"}, reader.calls)
			requests = server.requests()
			require.Len(t, requests, 5)
			next := string(requests[3]["input"])
			require.NotContains(t, next, "video_ids")
			require.Equal(t, 1, strings.Count(next, "input_video_reference"))
		})
	}
}

func TestConsecutiveRenderSummariesKeepBothVideos(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, renderFirst, renderAgain, messageOutput("done", "ready"),
				strings.ReplaceAll(videoMeta, "v1", "v2"), messageOutput("duration", "four seconds"))
			reader := &renderReader{}
			version := 0
			render := function.NewFunctionTool(func(context.Context, struct{ Prompt string }) (model.ToolResultContent, error) {
				version++
				return model.ToolResultContent{
					{Type: model.ContentTypeVideo, Video: &model.Video{AssetID: fmt.Sprintf("v%d", version)}},
				}, nil
			}, function.WithName("render"), function.WithDescription("Render a clip."))
			a := llmagent.New("watch",
				llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithTools([]tool.Tool{render}),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
				llmagent.WithAddSessionSummary(true),
				llmagent.WithSyncSummaryIntraRun(true))
			svc := inmemory.NewSessionService(inmemory.WithSummarizer(videoSummary{afterRender: true}))
			defer svc.Close()
			r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
			defer r.Close()

			events, failures := runSearch(t, r, model.NewUserMessage("render two versions"))
			require.Empty(t, failures)
			require.Equal(t, "ready", finalText(events))
			// Neither temporary tool result is present on the next user turn.
			events, failures = runSearch(t, r, model.NewUserMessage("how long is the second clip?"))
			requests := server.requests()
			require.GreaterOrEqual(t, len(requests), 4)
			input := conversationItems(t, requests[3]["input"])
			require.NotEmpty(t, input)
			require.Equal(t, "user", input[0].Role)
			require.JSONEq(t, `[
				{"type":"input_video_reference","execution":"client","video_id":"v1"},
				{"type":"input_video_reference","execution":"client","video_id":"v2"}
			]`, string(input[0].Content))
			require.Empty(t, failures)
			require.Equal(t, []string{"metadata:v2"}, reader.calls)
			require.Equal(t, "four seconds", finalText(events))
		})
	}
}

func TestSummarizedVideoReadBeforeRepeatedToolResult(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, messageOutput("saved", "saved"),
				videoMeta, videoRead, renderFirst, messageOutput("answer", "blue"))
			reader := &renderReader{}
			a := llmagent.New("watch",
				llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithAddSessionSummary(true),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
				llmagent.WithTools([]tool.Tool{renderVideoTool("ready again")}))
			svc := inmemory.NewSessionService(inmemory.WithSummarizer(videoSummary{}))
			defer svc.Close()
			r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
			defer r.Close()
			msg := model.NewUserMessage("save for later")
			msg.AddVideoAssetID("v1")
			_, failures := runSearch(t, r, msg)
			require.Empty(t, failures)
			key := session.Key{AppName: "watch", UserID: "user", SessionID: "session"}
			sess, err := svc.GetSession(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, svc.CreateSessionSummary(t.Context(), sess, "watch", true))

			events, failures := runSearch(t, r, model.NewUserMessage("inspect the video, then refresh its status"))
			require.Empty(t, failures)
			require.Equal(t, "blue", finalText(events))
			require.Equal(t, []string{"metadata:v1", "read:v1"}, reader.calls)
			requests := server.requests()
			require.Len(t, requests, 5)
			// The read must still follow its summary reference even after
			// the status tool returns the same asset.
			input := conversationItems(t, requests[4]["input"])
			require.Equal(t, []string{
				"message:user", "message:user", "reasoning", "video_metadata_call",
				"video_metadata_call_output", "video_read_call", "video_read_call_output",
				"function_call", "function_call_output",
			}, inputTypes(input))
			require.JSONEq(t, `[{"type":"input_video_reference","execution":"client","video_id":"v1"}]`, string(input[0].Content))
			require.Equal(t, 1, strings.Count(string(requests[4]["input"]), "input_video_reference"))
			require.Equal(t, "render1", input[8].CallID)
			require.JSONEq(t, `[
				{"type":"input_text","text":"ready again"},
				{"type":"input_text","text":"{\"video_ids\":[\"v1\"]}"}
			]`, string(input[8].Output))
		})
	}
}
