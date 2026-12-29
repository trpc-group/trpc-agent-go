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
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	renderFirst = `[{"type":"function_call","id":"fc1","call_id":"render1","name":"render","arguments":"{\"prompt\":\"yellow\"}"}]`
	renderAgain = `[{"type":"function_call","id":"fc2","call_id":"render2","name":"render","arguments":"{\"prompt\":\"stay yellow after 2s\"}"}]`
	videoMeta   = `[{"type":"reasoning","id":"r","summary":[],"encrypted_content":"opaque"},
		{"type":"video_metadata_call","id":"vm","call_id":"meta","execution":"client","video_id":"v1"}]`
	videoReadItem = `{"type":"video_read_call","id":"vr","call_id":"read","execution":"client","video_id":"v1",
		"status":"completed","start_seconds":1.96,"end_seconds":2.04,"compression":0.05,
		"frames":{"fps":25},"modalities":["frames","audio"],"future":9007199254740993}`
	videoRead = "[" + videoReadItem + "]"
)

type renderReader struct {
	calls    []string
	fail     bool
	failMeta bool
}

func (r *renderReader) Metadata(_ context.Context, id string) (video.Metadata, error) {
	r.calls = append(r.calls, "metadata:"+id)
	if r.failMeta {
		return video.Metadata{}, errors.New("metadata unavailable")
	}
	return video.Metadata{Duration: 4 * time.Second, Width: 640, Height: 360, SourceFPS: 25, HasAudio: true}, nil
}

func (r *renderReader) Read(_ context.Context, id string, req video.ReadRequest) (video.Segment, error) {
	r.calls = append(r.calls, "read:"+id)
	if r.fail {
		return video.Segment{}, errors.New("reader unavailable")
	}
	if req.Start != 1960*time.Millisecond || req.End != 2040*time.Millisecond || req.Frames == nil || req.Frames.FPS != 25 || !req.Audio {
		return video.Segment{}, fmt.Errorf("unexpected read request %+v", req)
	}
	return video.Segment{
		Frames: []video.Frame{
			{At: req.Start, MIME: "image/png", Data: []byte("a")},
			{At: 2 * time.Second, MIME: "image/jpeg", Data: []byte("b")},
		},
		Audio: &video.AudioClip{Start: req.Start, MIME: "audio/wav", Data: []byte("c")},
	}, nil
}

func TestRunnerVideoToolResultAndSQLiteReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, renderFirst, videoMeta, videoRead, renderAgain, messageOutput("m", "revised"))
			var prompts []string
			render := function.NewFunctionTool(func(ctx context.Context, in struct {
				Prompt string `json:"prompt"`
			}) (model.ToolResultContent, error) {
				prompts = append(prompts, in.Prompt)
				id := fmt.Sprintf("v%d", len(prompts))
				text := fmt.Sprintf(`{"asset_id":%q}`, id)
				result := model.ToolResultContent{{Type: model.ContentTypeText, Text: &text}}
				if len(prompts) == 1 {
					result = append(result, model.ContentPart{Type: model.ContentTypeVideo, Video: &model.Video{AssetID: id}})
				}
				return result, nil
			}, function.WithName("render"), function.WithDescription("Render the requested scene."))
			reader := &renderReader{}
			a := llmagent.New("editor", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithTools([]tool.Tool{render}), llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
			path := filepath.Join(t.TempDir(), "renders.db")
			svc := openToolResultNativeSQLite(t, path)
			r := runner.NewRunner("editor", a, runner.WithSessionService(svc))
			events, failures := runSearch(t, r, model.NewUserMessage("render and check the background"))
			require.Empty(t, failures)
			require.Equal(t, "revised", finalText(events))
			require.Equal(t, []string{"yellow", "stay yellow after 2s"}, prompts)
			require.Equal(t, []string{"metadata:v1", "read:v1"}, reader.calls)
			requests := server.requests()
			require.Len(t, requests, 5)
			require.Equal(t, []string{"function:render", "video_read:client"}, toolSummary(t, requests[0]["tools"]))
			require.NotContains(t, string(requests[0]["input"]), "input_video_reference")
			requireAppendOnlySearchRequests(t, requests)
			input := conversationItems(t, requests[4]["input"])
			require.Equal(t, []string{"message:user", "function_call", "function_call_output", "message:user", "reasoning",
				"video_metadata_call", "video_metadata_call_output", "video_read_call", "video_read_call_output",
				"function_call", "function_call_output"}, inputTypes(input))
			require.Equal(t, "render1", input[2].CallID)
			require.JSONEq(t, `[
				{"type":"input_text","text":"{\"asset_id\":\"v1\"}"},
				{"type":"input_text","text":"{\"video_ids\":[\"v1\"]}"}
			]`, string(input[2].Output))
			require.JSONEq(t, `[{"type":"input_video_reference","video_id":"v1","execution":"client"}]`, string(input[3].Content))
			require.Equal(t, "meta", input[6].CallID)
			require.JSONEq(t, `{"width":640,"height":360,"source_fps":25,"duration_seconds":4,"has_audio":true}`, string(input[6].Output))
			require.Equal(t, "read", input[8].CallID)
			require.JSONEq(t, `{"frames":[{"timestamp_seconds":1.96,"image_url":"data:image/png;base64,YQ=="},
				{"timestamp_seconds":2,"image_url":"data:image/jpeg;base64,Yg=="}],
				"audio":{"start_seconds":1.96,"audio_url":"data:audio/wav;base64,Yw=="}}`, string(input[8].Output))
			require.Contains(t, string(requests[4]["input"]), `"future":9007199254740993`)
			require.Contains(t, string(requests[4]["input"]), `"compression":0.05`)
			require.Contains(t, string(requests[4]["input"]), `"encrypted_content":"opaque"`)
			require.JSONEq(t, `"{\"asset_id\":\"v2\"}"`, string(input[10].Output))
			require.NoError(t, r.Close())
			require.NoError(t, svc.Close())

			// The attachment is a wire projection. The database must retain the
			// actual tool origin and must not contain a synthetic user turn.
			svc = openToolResultNativeSQLite(t, path)
			sess, err := svc.GetSession(t.Context(), session.Key{AppName: "editor", UserID: "user", SessionID: "session"})
			require.NoError(t, err)
			require.NotNil(t, sess)
			users, assets := 0, 0
			for _, evt := range sess.Events {
				if evt.Response == nil {
					continue
				}
				for _, c := range evt.Choices {
					msg := c.Message
					if msg.Role == model.RoleUser {
						users++
					}
					if msg.Role == model.RoleTool && msg.ToolID == "render1" {
						assets++
						require.Len(t, msg.ContentParts, 2)
						require.Equal(t, `{"asset_id":"v1"}`, *msg.ContentParts[0].Text)
						require.Equal(t, "v1", msg.ContentParts[1].Video.AssetID)
					}
				}
			}
			require.Equal(t, 1, users)
			require.Equal(t, 1, assets)
			server.script(messageOutput("m2", "answered"))
			r = runner.NewRunner("editor", a, runner.WithSessionService(svc))
			defer r.Close()
			events, failures = runSearch(t, r, model.NewUserMessage("what changed?"))
			require.Empty(t, failures)
			require.Equal(t, "answered", finalText(events))
			require.Len(t, reader.calls, 2, "replay must not decode old intervals")
			requests = server.requests()
			require.Len(t, requests, 6)
			requireAppendOnlySearchRequests(t, requests)
		})
	}
}

func TestRunnerVideoFirstAttachedOnFollowUp(t *testing.T) {
	server, srv := newSearchServer(t, messageOutput("m1", "ready"), videoRead, messageOutput("m2", "done"))
	reader := &renderReader{}
	a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))))
	r := runner.NewRunner("watch", a)
	defer r.Close()

	_, failures := runSearch(t, r, model.NewUserMessage("I will send a video."))
	require.Empty(t, failures)
	require.Empty(t, reader.calls)
	user := model.NewUserMessage("Inspect this clip.")
	user.AddVideoAssetID("v1")
	events, failures := runSearch(t, r, user)
	require.Empty(t, failures)
	require.Equal(t, "done", finalText(events))
	require.Equal(t, []string{"read:v1"}, reader.calls)
	requests := server.requests()
	require.Len(t, requests, 3)
	require.Equal(t, []string{"video_read:client"}, toolSummary(t, requests[0]["tools"]))
	require.NotContains(t, string(requests[0]["input"]), "input_video_reference")
	require.Contains(t, string(requests[1]["input"]), "input_video_reference")
	requireAppendOnlySearchRequests(t, requests)
}

func TestRunnerAfterModelAddsClientVideoRead(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, clearDone := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/clearDone=%t", stream, clearDone), func(t *testing.T) {
				server, srv := newSearchServer(t, messageOutput("first", "initial"), messageOutput("answer", "done"))
				reader := &renderReader{}
				var originalDone bool
				callbacks := model.NewCallbacks().RegisterAfterModel(func(_ context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
					rsp := args.Response
					if rsp == nil || rsp.IsPartial || len(rsp.Choices) == 0 {
						return nil, nil
					}
					msg := &rsp.Choices[0].Message
					if msg.Content != "initial" || msg.ProviderData == nil {
						return nil, nil
					}
					originalDone = rsp.Done
					msg.ProviderData.Payload = json.RawMessage(videoRead)
					if clearDone {
						rsp.Done = false
					}
					return nil, nil
				})
				a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
					llmagent.WithModelCallbacks(callbacks), llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
				r := runner.NewRunner("watch", a)
				defer r.Close()
				user := model.NewUserMessage("Inspect this clip.")
				user.AddVideoAssetID("v1")
				events, failures := runSearch(t, r, user)
				require.Empty(t, failures)
				require.True(t, originalDone, "the callback must start from a completed text response")
				requests := server.requests()
				if !clearDone {
					require.Empty(t, reader.calls)
					require.Len(t, requests, 1)
					// Done controls execution. An unanswered callback-injected
					// call still cannot be replayed on the next real turn.
					_, failures = runSearch(t, r, model.NewUserMessage("new topic"))
					require.Empty(t, failures)
					require.Empty(t, reader.calls)
					requests = server.requests()
					require.Len(t, requests, 2)
					require.NotContains(t, string(requests[1]["input"]), "video_read_call")
					require.Contains(t, string(requests[1]["input"]), "input_video_reference")
					return
				}
				require.Equal(t, []string{"read:v1"}, reader.calls)
				require.Equal(t, "done", finalText(events))
				require.Len(t, requests, 2)
				input := conversationItems(t, requests[1]["input"])
				require.Equal(t, []string{"message:user", "video_read_call", "video_read_call_output"}, inputTypes(input))
				require.Equal(t, "read", input[1].CallID)
				require.Equal(t, input[1].CallID, input[2].CallID)
			})
		}
	}
}

func TestRunnerUserVideoFailureAndResume(t *testing.T) {
	server, srv := newSearchServer(t, videoRead, messageOutput("answer", "done"))
	reader := &renderReader{fail: true}
	a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))))
	r := runner.NewRunner("watch", a)
	defer r.Close()
	user := model.NewUserMessage("analyze")
	user.AddVideoAssetID("v1")
	_, failures := runSearch(t, r, user)
	require.Contains(t, fmt.Sprint(failures), "reader unavailable")
	require.Len(t, server.requests(), 1)
	reader.fail = false
	events, failures := runSearch(t, r, model.Message{}, agent.WithResume(true))
	require.Empty(t, failures)
	require.Equal(t, "done", finalText(events))
	require.Equal(t, []string{"read:v1", "read:v1"}, reader.calls)
	requests := server.requests()
	require.Len(t, requests, 2)
	requireAppendOnlySearchRequests(t, requests)
	require.Equal(t, []string{"message:user", "video_read_call", "video_read_call_output"}, inputTypes(inputItems(t, requests[1]["input"])))
}

func TestRunnerVideoFailureThenNewUserMessage(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, videoMeta, videoRead, messageOutput("next", "new topic"), messageOutput("again", "ok"))
			reader := &renderReader{fail: true}
			a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
			svc := openToolResultNativeSQLite(t, filepath.Join(t.TempDir(), "video.db"))
			defer svc.Close()
			r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
			defer r.Close()
			user := model.NewUserMessage("analyze")
			user.AddVideoAssetID("v1")
			_, failures := runSearch(t, r, user)
			require.Contains(t, fmt.Sprint(failures), "reader unavailable")
			require.Len(t, server.requests(), 2)

			events, failures := runSearch(t, r, model.NewUserMessage("change topic"))
			require.Empty(t, failures)
			require.Equal(t, "new topic", finalText(events))
			_, failures = runSearch(t, r, model.NewUserMessage("another question"))
			require.Empty(t, failures)
			require.Equal(t, []string{"metadata:v1", "read:v1"}, reader.calls)
			requests := server.requests()
			require.Len(t, requests, 4)
			for _, request := range requests[2:] {
				input := conversationItems(t, request["input"])
				require.NotContains(t, inputTypes(input), "video_read_call")
				require.NotContains(t, inputTypes(input), "video_read_call_output")
				require.GreaterOrEqual(t, len(input), 5)
				require.Equal(t, []string{"message:user", "reasoning", "video_metadata_call", "video_metadata_call_output", "message:user"}, inputTypes(input[:5]))
				require.Contains(t, string(input[0].Content), "input_video_reference")
				require.Contains(t, string(input[4].Content), "change topic")
			}
			sess, err := svc.GetSession(t.Context(), session.Key{AppName: "watch", UserID: "user", SessionID: "session"})
			require.NoError(t, err)
			var saved []string
			for _, evt := range sess.Events {
				if evt.Response == nil {
					continue
				}
				for _, choice := range evt.Choices {
					if data := choice.Message.ProviderData; data != nil {
						saved = append(saved, string(data.Payload))
					}
				}
			}
			require.Len(t, saved, 5)
			require.JSONEq(t, videoRead, saved[2], "request repair must leave the failed call in the session")
		})
	}
}

func TestRunnerVideoMetadataFailureThenNewMessageWithResume(t *testing.T) {
	server, srv := newSearchServer(t, videoMeta, messageOutput("next", "new topic"))
	reader := &renderReader{failMeta: true}
	a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))))
	r := runner.NewRunner("watch", a)
	defer r.Close()
	user := model.NewUserMessage("analyze")
	user.AddVideoAssetID("v1")
	_, failures := runSearch(t, r, user)
	require.Contains(t, fmt.Sprint(failures), "metadata unavailable")
	reader.failMeta = false
	events, failures := runSearch(t, r, model.NewUserMessage("change topic"), agent.WithResume(true))
	require.Empty(t, failures)
	require.Equal(t, "new topic", finalText(events))
	require.Equal(t, []string{"metadata:v1"}, reader.calls)
	requests := server.requests()
	require.Len(t, requests, 2)
	input := conversationItems(t, requests[1]["input"])
	require.Equal(t, []string{"message:user", "reasoning", "message:user"}, inputTypes(input))
	require.Contains(t, string(requests[1]["input"]), `"encrypted_content":"opaque"`)
}

func TestRunnerVideoReadIDReusedAfterInterruption(t *testing.T) {
	// The second read has the same wire ID. Its saved output belongs only
	// to the new request and cannot make the old call replayable.
	server, srv := newSearchServer(t, videoRead, videoRead, messageOutput("next", "done"))
	reader := &renderReader{fail: true}
	a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))))
	r := runner.NewRunner("watch", a)
	defer r.Close()
	user := model.NewUserMessage("analyze")
	user.AddVideoAssetID("v1")
	_, failures := runSearch(t, r, user)
	require.Contains(t, fmt.Sprint(failures), "reader unavailable")
	reader.fail = false
	events, failures := runSearch(t, r, model.NewUserMessage("inspect the previous clip again"))
	require.Empty(t, failures)
	require.Equal(t, "done", finalText(events))
	require.Equal(t, []string{"read:v1", "read:v1"}, reader.calls)
	requests := server.requests()
	require.Len(t, requests, 3)
	require.Equal(t, []string{"message:user", "message:user", "video_read_call", "video_read_call_output"},
		inputTypes(conversationItems(t, requests[2]["input"])))
}

func TestRunnerVideoInterruptionPreservesOtherCalls(t *testing.T) {
	for _, search := range []bool{false, true} {
		t.Run(fmt.Sprintf("search=%t", search), func(t *testing.T) {
			output := "[" + videoReadItem + "," + weatherCallItem
			if search {
				output += "," + clientSearchItem
			}
			server, srv := newSearchServer(t, output+"]", messageOutput("next", "done"))
			reader := &renderReader{fail: true}
			searches := 0
			m := newSearchModel(srv, responses.WithClientVideoRead(reader),
				responses.WithClientToolSearch(func(context.Context, *responses.ToolSearchRequest) ([]responses.ToolSearchEntry, error) {
					searches++
					return nil, nil
				}))
			executions := &searchExecutions{}
			r := runner.NewRunner("search", newSearchAgent(m, executions, false))
			defer r.Close()
			user := model.NewUserMessage("inspect and check weather")
			user.AddVideoAssetID("v1")
			_, failures := runSearch(t, r, user)
			require.Contains(t, fmt.Sprint(failures), "reader unavailable")
			_, failures = runSearch(t, r, model.NewUserMessage("change topic"))
			require.Equal(t, []string{"read:v1"}, reader.calls)
			require.Empty(t, executions.executed())
			require.Zero(t, searches)
			if search {
				require.Contains(t, fmt.Sprint(failures), `client tool_search_call "search_1" has no tool_search_output`)
				require.Len(t, server.requests(), 1)
				return
			}
			require.Empty(t, failures)
			require.Len(t, server.requests(), 2)
			input := conversationItems(t, server.requests()[1]["input"])
			require.Equal(t, []string{"message:user", "function_call", "function_call_output", "message:user"}, inputTypes(input))
			require.Equal(t, missingInterruptedToolResult, inputToolOutputs(t, input)["weather_1"])
		})
	}
}

func TestRunnerVideoReferencesStayInTheirSession(t *testing.T) {
	server, srv := newSearchServer(t, videoRead, messageOutput("m", "done"), videoRead, videoRead)
	reader := &renderReader{}
	a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))))
	r := runner.NewRunner("review", a)
	defer r.Close()
	first := model.NewUserMessage("inspect")
	first.AddVideoAssetID("v1")
	_, failures := runSearchSession(t, r, "first", first)
	require.Empty(t, failures)
	require.Equal(t, []string{"read:v1"}, reader.calls)

	// The provider asks to read v1 again. Neither mentioning the ID in
	// text nor attaching a different asset makes v1 available here.
	next := model.NewUserMessage("inspect v1")
	for _, id := range []string{"text", "other"} {
		if id == "other" {
			next.AddVideoAssetID("v2")
		}
		_, failures = runSearchSession(t, r, id, next)
		require.Contains(t, fmt.Sprint(failures), "no matching client video reference")
	}
	require.Equal(t, []string{"read:v1"}, reader.calls)
	requests := server.requests()
	require.Len(t, requests, 4)
	require.Equal(t, []string{"video_read:client"}, toolSummary(t, requests[2]["tools"]))
	require.NotContains(t, string(requests[2]["input"]), "input_video_reference")
	require.NotContains(t, string(requests[3]["input"]), "video_read_call_output")
}

func TestRunnerVideoHonorsModelCallBudget(t *testing.T) {
	server, srv := newSearchServer(t, videoMeta, videoRead, messageOutput("m", "out of budget"))
	reader := &renderReader{}
	a := llmagent.New("watch",
		llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
		llmagent.WithMaxLLMCalls(2))
	r := runner.NewRunner("review", a)
	defer r.Close()
	user := model.NewUserMessage("inspect")
	user.AddVideoAssetID("v1")
	_, failures := runSearch(t, r, user)
	require.Contains(t, fmt.Sprint(failures), "max LLM calls (2) exceeded")
	require.Len(t, server.requests(), 2)
	require.Equal(t, []string{"metadata:v1", "read:v1"}, reader.calls)
}

func TestRunnerVideoCallLimitFinalization(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, videoMeta, videoRead, messageOutput("m", "cut at 2s"))
			reader := &renderReader{}
			a := llmagent.New("watch",
				llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
				llmagent.WithMaxLLMCalls(3), llmagent.WithLLMCallLimitFinalization(""))
			r := runner.NewRunner("review", a)
			defer r.Close()
			user := model.NewUserMessage("when does the shot change?")
			user.AddVideoAssetID("v1")
			user.AddVideoAssetID("v2")
			events, failures := runSearch(t, r, user)
			require.Empty(t, failures)
			require.Equal(t, "cut at 2s", finalText(events))
			require.Equal(t, []string{"metadata:v1", "read:v1"}, reader.calls)

			requests := server.requests()
			require.Len(t, requests, 3)
			require.Equal(t, []string{"video_read:client"}, toolSummary(t, requests[1]["tools"]))
			last := requests[2]
			require.JSONEq(t, string(requests[1]["tools"]), string(last["tools"]))
			require.JSONEq(t, `"none"`, string(last["tool_choice"]))
			require.NotContains(t, last, "parallel_tool_calls")
			input := conversationItems(t, last["input"])
			require.Equal(t, []string{"message:user", "reasoning", "video_metadata_call",
				"video_metadata_call_output", "video_read_call", "video_read_call_output", "message:user"}, inputTypes(input))
			require.Contains(t, string(input[0].Content), "input_video_reference")
			require.Contains(t, string(input[0].Content), "v2")
			require.Equal(t, "read", input[5].CallID)
			require.Contains(t, string(input[5].Output), "data:image/png;base64,YQ==")
			require.Contains(t, string(input[5].Output), "data:audio/wav;base64,Yw==")
		})
	}
}

func TestRunnerVideoAtToolIterationLimit(t *testing.T) {
	server, srv := newSearchServer(t, renderFirst, messageOutput("m", "rendered but not inspected"))
	reader := &renderReader{}
	render := function.NewFunctionTool(func(context.Context, struct {
		Prompt string `json:"prompt"`
	}) (model.ToolResultContent, error) {
		return model.ToolResultContent{{Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "v1"}}}, nil
	}, function.WithName("render"), function.WithDescription("Render a video."))
	a := llmagent.New("editor", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))),
		llmagent.WithTools([]tool.Tool{render}), llmagent.WithMaxToolIterations(1), llmagent.WithToolIterationLimitFinalization(""))
	r := runner.NewRunner("editor", a)
	defer r.Close()
	events, failures := runSearch(t, r, model.NewUserMessage("render a video"))
	require.Empty(t, failures)
	require.Equal(t, "rendered but not inspected", finalText(events))
	require.Empty(t, reader.calls)
	requests := server.requests()
	require.Len(t, requests, 2)
	require.Equal(t, []string{"function:render", "video_read:client"}, toolSummary(t, requests[0]["tools"]))
	require.JSONEq(t, string(requests[0]["tools"]), string(requests[1]["tools"]))
	require.JSONEq(t, `"none"`, string(requests[1]["tool_choice"]))
	input := conversationItems(t, requests[1]["input"])
	require.Equal(t, []string{"message:user", "function_call", "function_call_output", "message:user", "message:user"}, inputTypes(input))
	require.Equal(t, "render1", input[2].CallID)
	require.Contains(t, string(input[2].Output), "v1")
	require.JSONEq(t, `[{"type":"input_video_reference","execution":"client","video_id":"v1"}]`, string(input[3].Content))
}

func TestRunnerHostedVideoFinalizesBeforeFirstRead(t *testing.T) {
	server, srv := newSearchServer(t, messageOutput("answer", "not inspected"))
	m := newSearchModel(srv, responses.WithHostedTools(responses.WebSearch{}))
	a := llmagent.New("watch", llmagent.WithModel(m), llmagent.WithMaxLLMCalls(1),
		llmagent.WithLLMCallLimitFinalization(""))
	r := runner.NewRunner("watch", a)
	defer r.Close()
	user := model.NewUserMessage("inspect")
	user.AddVideoFileID("file-demo")
	events, failures := runSearch(t, r, user)
	require.Empty(t, failures)
	require.Equal(t, "not inspected", finalText(events))
	requests := server.requests()
	require.Len(t, requests, 1)
	require.Equal(t, []string{"video_read:server", "web_search"}, toolSummary(t, requests[0]["tools"]))
	require.JSONEq(t, `"none"`, string(requests[0]["tool_choice"]))
	require.Contains(t, string(requests[0]["input"]), "file-demo")
}

func TestRunnerVideoFinalizationRejectsNewCalls(t *testing.T) {
	for _, tc := range []struct{ name, output, want string }{
		{"read", videoRead, "no matching client video reference"},
		{"search", clientSearchRound, "tools are disabled"},
		{"function", `[{"type":"function_call","call_id":"c","name":"weather","arguments":"{}"}]`, "tool calls are disabled"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				server, srv := newSearchServer(t, tc.output)
				reader := &renderReader{}
				executions := &searchExecutions{}
				searches := 0
				m := newSearchModel(srv, responses.WithClientVideoRead(reader),
					responses.WithClientToolSearch(func(context.Context, *responses.ToolSearchRequest) ([]responses.ToolSearchEntry, error) {
						searches++
						return nil, nil
					}))
				callbacks := model.NewCallbacks().RegisterBeforeModel(
					func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
						// The callback may restrict declarations but cannot force a call.
						delete(args.Request.Tools, "unused")
						args.Request.ExtraFields = map[string]any{"tool_choice": "required"}
						return nil, nil
					})
				a := llmagent.New("review", llmagent.WithModel(m),
					llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
					llmagent.WithTools([]tool.Tool{
						executions.tool("weather", "Current weather.", "weather"),
						executions.tool("unused", "Removed by the callback.", "unused"),
					}),
					llmagent.WithMaxLLMCalls(1),
					llmagent.WithLLMCallLimitFinalization(""), llmagent.WithModelCallbacks(callbacks))
				r := runner.NewRunner("review", a)
				defer r.Close()
				user := model.NewUserMessage("inspect")
				user.AddVideoAssetID("v1")
				_, failures := runSearch(t, r, user)
				require.Contains(t, fmt.Sprint(failures), tc.want)
				require.Empty(t, reader.calls)
				require.Empty(t, executions.executed())
				require.Zero(t, searches)
				requests := server.requests()
				require.Len(t, requests, 1)
				require.JSONEq(t, `"none"`, string(requests[0]["tool_choice"]))
				require.Equal(t, []string{"function:weather", "tool_search:client", "video_read:client"},
					toolSummary(t, requests[0]["tools"]))
			})
		}
	}
}

func TestRunnerAudioUserAndStructuredToolResult(t *testing.T) {
	server, srv := newSearchServer(t, `[{"type":"function_call","id":"fc","name":"listen","call_id":"c","arguments":"{}"}]`, messageOutput("a", "compared"))
	listen := function.NewFunctionTool(func(context.Context, struct{}) (model.ToolResultContent, error) {
		return model.ToolResultContent{{Type: model.ContentTypeAudio, Audio: &model.Audio{Data: []byte("mp3"), Format: "mp3"}}}, nil
	}, function.WithName("listen"), function.WithDescription("Return the audio sample."))
	a := llmagent.New("audio", llmagent.WithModel(newSearchModel(srv)), llmagent.WithTools([]tool.Tool{listen}))
	r := runner.NewRunner("audio", a)
	defer r.Close()
	msg := model.NewUserMessage("")
	msg.AddAudioData([]byte("wav"), "wav")
	events, failures := runSearch(t, r, msg)
	require.Empty(t, failures)
	require.Equal(t, "compared", finalText(events))
	requests := server.requests()
	require.Len(t, requests, 2)
	input := conversationItems(t, requests[1]["input"])
	require.Equal(t, []string{"message:user", "function_call", "function_call_output"}, inputTypes(input))
	require.JSONEq(t, `[{"type":"input_audio","audio_url":"data:audio/wav;base64,d2F2"}]`, string(input[0].Content))
	require.Equal(t, "c", input[2].CallID)
	require.JSONEq(t, `[{"type":"input_audio","audio_url":"data:audio/mpeg;base64,bXAz"}]`, string(input[2].Output))
}

const hostedVideoRound = `[
		{"type":"video_metadata_call","id":"vm","execution":"server","file_id":"file-demo","call_id":"m1"},
		{"type":"video_metadata_call_output","id":"vmo","execution":"server","call_id":"m1",
		 "output":{"width":160,"height":120,"duration_seconds":3,"has_audio":true}},
		{"type":"video_read_call","id":"vr","execution":"server","file_id":"file-demo","call_id":"r1",
		 "status":"completed","start_seconds":0,"end_seconds":3,"modalities":["audio"]},
		{"type":"video_read_call_output","id":"vro","execution":"server","call_id":"r1","status":"completed",
		 "output":{"audio":{"audio_url":"data:audio/pcm;base64,AQID","start_seconds":0.01},"future":true}},
		{"type":"message","id":"done","status":"completed","role":"assistant","content":[{"type":"output_text","text":"spoken","annotations":[],"logprobs":[]}]}]`

func TestRunnerVideoHostedTranscriptReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, hostedVideoRound, messageOutput("next", "answered"))
			a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv)), llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
			r := runner.NewRunner("hosted", a)
			defer r.Close()
			msg := model.NewUserMessage("what was said?")
			msg.AddVideoFileID("file-demo")
			events, failures := runSearch(t, r, msg)
			require.Empty(t, failures)
			require.Equal(t, "spoken", finalText(events))
			require.Len(t, server.requests(), 1)
			events, failures = runSearch(t, r, model.NewUserMessage("when?"))
			require.Empty(t, failures)
			require.Equal(t, "answered", finalText(events))
			requests := server.requests()
			require.Len(t, requests, 2)
			require.Equal(t, []string{"video_read:server"}, toolSummary(t, requests[1]["tools"]))
			requireAppendOnlySearchRequests(t, requests)
			var items []json.RawMessage
			require.NoError(t, json.Unmarshal(requests[1]["input"], &items))
			require.GreaterOrEqual(t, len(items), 7)
			replayed, err := json.Marshal(items[len(items)-6 : len(items)-1])
			require.NoError(t, err)
			require.JSONEq(t, hostedVideoRound, string(replayed))
		})
	}
}

func TestRunnerHostedVideoKeepsAnswerWhenReadResultsAreMissing(t *testing.T) {
	const read = `{"type":"video_read_call","id":"vr%[1]s","execution":"server","file_id":"file-demo","call_id":"%[1]s",
		"status":"completed","start_seconds":0,"end_seconds":3,"modalities":["audio"]}`
	const reasoning = `{"type":"reasoning","id":"r","summary":[],"encrypted_content":"opaque"}`
	const omitted = `{"type":"video_read_call_output","id":"vro2","execution":"server","call_id":"2","status":"completed"}`
	const diagnostic = `{"type":"video_read_call_output","id":"vro3","execution":"server","call_id":"3","status":"completed","output":"No audio"}`
	const message = `{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"uncertain","annotations":[],"logprobs":[]}]}`
	// Interleave the calls so matching adjacent items would drop the diagnostic.
	firstRead, secondRead, thirdRead := fmt.Sprintf(read, "1"), fmt.Sprintf(read, "2"), fmt.Sprintf(read, "3")
	original := fmt.Sprintf("[%s,%s,%s,%s,%s,%s,%s]", reasoning, firstRead, secondRead, thirdRead, omitted, diagnostic, message)
	want := fmt.Sprintf("[%s,%s,%s,%s]", reasoning, thirdRead, diagnostic, message)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, original, messageOutput("next", "answered"))
			a := llmagent.New("watch", llmagent.WithModel(newSearchModel(srv)),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
			svc := openToolResultNativeSQLite(t, filepath.Join(t.TempDir(), "reads.db"))
			defer svc.Close()
			r := runner.NewRunner("watch", a, runner.WithSessionService(svc))
			defer r.Close()
			msg := model.NewUserMessage("what was said?")
			msg.AddVideoFileID("file-demo")
			events, failures := runSearch(t, r, msg)
			require.Empty(t, failures)
			require.Equal(t, "uncertain", finalText(events))
			events, failures = runSearch(t, r, model.NewUserMessage("when?"))
			require.Empty(t, failures)
			require.Equal(t, "answered", finalText(events))
			requests := server.requests()
			require.Len(t, requests, 2)
			requireAppendOnlySearchRequests(t, requests)
			var items []json.RawMessage
			require.NoError(t, json.Unmarshal(requests[1]["input"], &items))
			var first []json.RawMessage
			require.NoError(t, json.Unmarshal(requests[0]["input"], &first))
			require.Len(t, items, len(first)+5)
			replayed, err := json.Marshal(items[len(first) : len(items)-1])
			require.NoError(t, err)
			require.JSONEq(t, want, string(replayed))

			sess, err := svc.GetSession(t.Context(), session.Key{AppName: "watch", UserID: "user", SessionID: "session"})
			require.NoError(t, err)
			for _, evt := range sess.Events {
				if evt.Response != nil && len(evt.Choices) > 0 && evt.Choices[0].Message.Content == "uncertain" {
					data := evt.Choices[0].Message.ProviderData
					require.NotNil(t, data)
					require.JSONEq(t, original, string(data.Payload))
					return
				}
			}
			t.Fatal("missing original assistant message")
		})
	}
}

func TestRunnerVideoMixedFunctionAndReadOrder(t *testing.T) {
	// The model asks the ordinary function first. LLMAgent completes client
	// actions first. The next HTTP request must still follow call order.
	mixed := renderFirst[:len(renderFirst)-1] + "," + videoRead[1:]
	s, srv := newSearchServer(t, mixed, messageOutput("m", "done"))
	reader := &renderReader{}
	render := function.NewFunctionTool(func(context.Context, struct {
		Prompt string `json:"prompt"`
	}) (model.ToolResultContent, error) {
		return model.ToolResultContent{{Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "v2"}}}, nil
	}, function.WithName("render"), function.WithDescription("Generate another asset."))
	a := llmagent.New("mix", llmagent.WithModel(newSearchModel(srv, responses.WithClientVideoRead(reader))), llmagent.WithTools([]tool.Tool{render}))
	r := runner.NewRunner("mix", a)
	defer r.Close()
	user := model.NewUserMessage("check and create")
	user.AddVideoAssetID("v1")
	events, failures := runSearch(t, r, user)
	require.Empty(t, failures)
	require.Equal(t, "done", finalText(events))
	require.Equal(t, []string{"read:v1"}, reader.calls)
	requests := s.requests()
	require.Len(t, requests, 2)
	input := conversationItems(t, requests[1]["input"])
	require.Equal(t, []string{"message:user", "function_call", "video_read_call", "function_call_output", "video_read_call_output", "message:user"}, inputTypes(input))
	require.Equal(t, "render1", input[3].CallID)
	require.Equal(t, "read", input[4].CallID)
	require.JSONEq(t, `[{"type":"input_video_reference","execution":"client","video_id":"v2"}]`, string(input[5].Content))
}
