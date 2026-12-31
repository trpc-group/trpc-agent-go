//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
)

func TestClientVideoPromptBeforeFirstReference(t *testing.T) {
	m := New("gpt-5", WithClientVideoRead(&testVideoReader{}))
	require.False(t, modelrequest.HasBuiltinTools(m, nil))
	text := &model.Request{Messages: []model.Message{model.NewUserMessage("clip")}}
	require.True(t, modelrequest.HasBuiltinTools(m, text))
	require.False(t, modelrequest.HasBuiltinTools(New("gpt-5"), text))
	require.False(t, modelrequest.HasBuiltinTools(New("gpt-5", WithClientVideoRead((*testVideoReader)(nil))), text))
	require.True(t, modelrequest.HasBuiltinTools(m, videoRequest()))
	hosted := model.NewUserMessage("inspect")
	hosted.AddVideoFileID("file-test")
	require.False(t, modelrequest.HasBuiltinTools(m, &model.Request{Messages: []model.Message{hosted}}))
}

func TestClientVideoStreamRequiresCompletion(t *testing.T) {
	done := `{"type":"response.output_item.done","output_index":0,"item":` + intervalCall + `}`
	for _, completed := range []bool{false, true} {
		t.Run(fmt.Sprintf("completed=%t", completed), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if completed {
					writeSSE(w, done, emptyCompletedEvent)
					return
				}
				writeSSE(w, done)
			}))
			defer srv.Close()
			var reads int
			reader := &testVideoReader{read: func(context.Context, string, video.ReadRequest) (video.Segment, error) {
				reads++
				return video.Segment{Diagnostic: "shorter please"}, nil
			}}
			m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL), WithClientVideoRead(reader))
			req := videoRequest()
			req.Stream = true
			ch, err := m.GenerateContent(t.Context(), req)
			require.NoError(t, err)
			got := collect(t, ch)
			require.NotEmpty(t, got)
			require.Zero(t, reads, "GenerateContent is exactly one request")
			last := got[len(got)-1]
			if completed {
				require.Nil(t, last.Error)
				require.False(t, last.Done)
				require.Empty(t, last.Choices[0].Message.ToolCalls)
				require.JSONEq(t, "["+intervalCall+"]", string(last.Choices[0].Message.ProviderData.Payload))
			} else {
				require.NotNil(t, last.Error)
			}
			for _, resp := range got {
				_, err = m.CompleteProviderActions(t.Context(), req, resp)
				require.NoError(t, err)
			}
			if completed {
				require.Equal(t, 1, reads)
			} else {
				require.Zero(t, reads)
			}
		})
	}
}

func TestImplicitClientExecutionOnlyChangesTheReplayCopy(t *testing.T) {
	call := strings.Replace(intervalCall, `"execution":"client",`, "", 1)
	response, err := projectResponse(decodeResponse(t, `{"status":"completed","output":[`+call+`]}`), "gpt-5")
	require.NoError(t, err)
	msg := response.Choices[0].Message
	original := "[" + call + "]"
	require.JSONEq(t, original, string(msg.ProviderData.Payload))

	option := WithClientVideoRead(&testVideoReader{read: func(context.Context, string, video.ReadRequest) (video.Segment, error) {
		return video.Segment{Diagnostic: "unavailable"}, nil
	}})
	req := videoRequest()
	results, err := New("gpt-5", option).CompleteProviderActions(t.Context(), req, response)
	require.NoError(t, err)
	require.Len(t, results, 1)
	req.Messages = append(req.Messages, msg, results[0])
	input := captureRequest(t, req, option).body["input"].([]any)
	requireJSONField(t, intervalCall, input[1])
	require.JSONEq(t, original, string(msg.ProviderData.Payload))
}

func TestVideoInvalidReplayAndUnsolicitedAccess(t *testing.T) {
	srv, hits := rejectingServer(t)
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL), WithClientVideoRead(&testVideoReader{}))
	user := videoRequest().Messages[0]
	call := videoResponse(intervalCall).Choices[0].Message
	result := model.NewToolMessage("read", VideoReadToolName, "skipped")
	result.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(
		`[{"type":"video_read_call_output","call_id":"read","execution":"client","status":"completed","output":"unable"}]`)}
	mismatch := result
	mismatch.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(
		`[{"type":"video_metadata_call_output","call_id":"read","execution":"client","output":{"width":4,"height":4,"duration_seconds":1,"source_fps":1,"has_audio":false}}]`)}
	foreign := result
	foreign.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: "other", Payload: result.ProviderData.Payload}
	for _, tc := range []struct {
		msgs []model.Message
		want string
	}{
		{[]model.Message{call, result}, "no matching client video reference"},
		{[]model.Message{call, user, result}, "no matching client video reference"},
		{[]model.Message{user, result}, "no matching preceding"},
		{[]model.Message{user, call, mismatch}, "no matching preceding"},
		{[]model.Message{user, call, foreign}, "belongs to model"},
		{[]model.Message{user, call, result, result}, "duplicate video_read_call_output"},
		{[]model.Message{user, call, call, result}, "duplicate video_read_call"},
	} {
		_, err := m.GenerateContent(t.Context(), &model.Request{Messages: tc.msgs})
		require.ErrorContains(t, err, tc.want)
	}
	require.Zero(t, hits.Load())
	ctx := providerdata.WithActionTools(t.Context(), &providerdata.ActionTools{SavedResults: []model.Message{mismatch}})
	_, err := m.CompleteProviderActions(ctx, videoRequest(), videoResponse(intervalCall))
	require.ErrorContains(t, err, "does not answer")
	bad := strings.Replace(intervalCall, `"clip"`, `"outside"`, 1)
	_, err = m.CompleteProviderActions(t.Context(), videoRequest(), videoResponse(bad))
	require.ErrorContains(t, err, "no matching client video reference")
	_, plan, err := m.buildParams(t.Context(), videoRequest())
	require.NoError(t, err)
	_, err = projectRequestResponse(decodeResponse(t, `{"status":"completed","output":[`+bad+`]}`), "gpt-5", plan)
	require.ErrorContains(t, err, "no matching client video reference")
}

func TestMixedVideoHistoryStillRequiresToolSearchResult(t *testing.T) {
	req := videoRequest()
	req.Messages = append(req.Messages, videoResponse(metadataCall, searchForVideo, intervalCall).Choices[0].Message)
	srv, hits := rejectingServer(t)
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL), WithClientVideoRead(&testVideoReader{}))
	_, err := m.GenerateContent(t.Context(), req)
	require.ErrorContains(t, err, `client tool_search_call "search" has no tool_search_output`)
	require.Zero(t, hits.Load())

	const output = `{"type":"tool_search_output","execution":"client","call_id":"search","status":"completed","tools":[]}`
	search := model.NewToolMessage("search", ToolSearchToolName, "")
	search.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage("[" + output + "]")}
	req.Messages = append(req.Messages, search, model.NewUserMessage("continue"))
	input := captureRequest(t, req, WithClientVideoRead(&testVideoReader{})).body["input"].([]any)
	require.Len(t, input, 6)
	requireJSONField(t, metadataCall, input[1])
	requireJSONField(t, searchForVideo, input[2])
	requireJSONField(t, intervalCall, input[3])
	requireJSONField(t, output, input[4])
}

func TestClientVideoFinalizationReplaysMetadataWithoutAuthorizingReads(t *testing.T) {
	ctx := modelrequest.WithToolsDisabled(t.Context())
	m := New("gpt-5")
	req := videoRequest()
	req.Messages = append(req.Messages, videoResponse(metadataCall).Choices[0].Message)
	unanswered := captureRequestWithContext(ctx, t, req).body
	requireJSONField(t, `[{"type":"video_read","execution":"client"}]`, unanswered["tools"])
	require.Equal(t, "none", unanswered["tool_choice"])
	requireJSONField(t, metadataCall, unanswered["input"].([]any)[1])

	// A duration question can be answered from metadata alone.
	result := model.NewToolMessage("meta", VideoReadToolName, "")
	result.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(
		`[{"type":"video_metadata_call_output","call_id":"meta","execution":"client","output":{"width":4,"height":4,"duration_seconds":1,"source_fps":1,"has_audio":false}}]`)}
	req.Messages = append(req.Messages, result)
	_, plan, err := m.buildParams(ctx, req)
	require.NoError(t, err)
	_, err = projectRequestResponse(decodeResponse(t, `{"status":"completed","output":[`+intervalCall+`]}`), "gpt-5", plan)
	require.ErrorContains(t, err, "no matching client video reference")
	_, _, err = New("gpt-5", WithStore(true)).buildParams(ctx, req)
	require.ErrorContains(t, err, "store=false")

	// A tool may refer to the same version again, or attach a new render.
	render := videoResponse(`{"type":"function_call","call_id":"r","name":"render","arguments":"{}"}`).Choices[0].Message
	asset := model.NewToolMessage("r", "render", "")
	asset.AddVideoAssetID("clip")
	req.Messages = append(req.Messages, render, asset)
	_, _, err = m.buildParams(ctx, req)
	require.NoError(t, err)
	req.Messages[len(req.Messages)-1].AddVideoAssetID("new-clip")
	final := captureRequestWithContext(ctx, t, req).body
	require.Equal(t, unanswered["tools"], final["tools"])
	require.Equal(t, "none", final["tool_choice"])
	input := final["input"].([]any)
	requireJSONField(t, `{"type":"message","role":"user","content":[
		{"type":"input_video_reference","execution":"client","video_id":"new-clip"}]}`, input[len(input)-1])
}

func TestVideoProjectionAndAfterModelEdits(t *testing.T) {
	m := New("gpt-5", WithClientVideoRead(&testVideoReader{}))
	call := videoResponse(intervalCall).Choices[0].Message.ProviderData
	// Recovery projects calls before the request history has been assembled.
	_, err := m.ProjectProviderData(call)
	require.NoError(t, err)
	_, err = m.ProjectProviderDataWithRequest(&model.Request{}, call)
	require.NoError(t, err)

	// Callback reconciliation has the original request, even if it was empty.
	edit := func(req *model.Request, items ...string) error {
		out := videoResponse(`{"type":"message","id":"msg","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ready"}]}`)
		before := providerdata.SnapshotResponse(out)
		out.Choices[0].Message.ProviderData = videoResponse(items...).Choices[0].Message.ProviderData
		return providerdata.ReprojectResponse(before, out, m, req)
	}
	require.NoError(t, edit(videoRequest(), intervalCall))
	require.ErrorContains(t, edit(&model.Request{}, intervalCall), "no matching client video reference")
	bad := strings.Replace(intervalCall, `"clip"`, `"outside"`, 1)
	err = edit(videoRequest(), metadataCall, bad)
	require.ErrorContains(t, err, "output item 1")
	require.ErrorContains(t, err, "no matching client video reference")

	// Hosted calls have no local Reader to check the file ID later.
	user := model.NewUserMessage("inspect")
	user.AddVideoFileID("file-demo")
	req := &model.Request{Messages: []model.Message{user}}
	require.NoError(t, edit(req, hostedMetadataCall, hostedMetadataOutput))
	other := strings.Replace(hostedMetadataCall, "file-demo", "file-other", 1)
	require.ErrorContains(t, edit(req, other, hostedMetadataOutput), "no matching server video reference")
}

const (
	hostedMetadataCall   = `{"type":"video_metadata_call","execution":"server","id":"vm","file_id":"file-demo","call_id":"hosted"}`
	hostedMetadataOutput = `{"type":"video_metadata_call_output","execution":"server","id":"vmo","call_id":"hosted","output":"unavailable"}`
	hostedReadCall       = `{"type":"video_read_call","id":"vr","file_id":"file-demo","call_id":"read","status":"completed","start_seconds":0,"end_seconds":1,"modalities":["audio","frames"],"frames":{"fps":1}}`
	hostedReadOutput     = `{"type":"video_read_call_output","id":"vro","execution":"server","call_id":"read","status":"completed","output":%s}`
)

func TestHostedVideoReadReplay(t *testing.T) {
	const frame = `{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,YQ=="}`
	const audio = `{"start_seconds":0,"audio_url":"data:audio/pcm;base64,AQID"}`
	user := model.NewUserMessage("inspect")
	user.AddVideoFileID("file-demo")
	for _, tc := range []struct {
		name, call, output string
		replay             bool
	}{
		{"audio alone", hostedReadCall, `{"audio":` + audio + `}`, true},
		{"frames alone", hostedReadCall, `{"frames":[` + frame + `]}`, true},
		{"no media", hostedReadCall, `{}`, false},
		{"missing audio URL", hostedReadCall, `{"audio":{"start_seconds":0}}`, false},
		{"missing one frame URL", hostedReadCall, `{"frames":[` + frame + `,{"timestamp_seconds":0.5}],"audio":` + audio + `}`, false},
		{"missing interval", strings.Replace(hostedReadCall, `"start_seconds":0,`, "", 1), `"diagnostic"`, false},
		{"missing sampling", strings.Replace(hostedReadCall, `,"frames":{"fps":1}`, "", 1), `"diagnostic"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := fmt.Sprintf(hostedReadOutput, tc.output)
			msg := videoResponse(tc.call, output).Choices[0].Message
			original := string(msg.ProviderData.Payload)
			req := &model.Request{Messages: []model.Message{user, msg, model.NewUserMessage("continue")}}
			input := captureRequest(t, req).body["input"].([]any)
			require.JSONEq(t, original, string(msg.ProviderData.Payload))
			final := captureRequestWithContext(modelrequest.WithToolsDisabled(t.Context()), t, req).body
			requireJSONField(t, `[{"type":"video_read","execution":"server"}]`, final["tools"])
			require.Equal(t, "none", final["tool_choice"])
			require.Equal(t, input, final["input"])
			if !tc.replay {
				require.Len(t, input, 2)
				return
			}
			require.Len(t, input, 4)
			requireJSONField(t, strings.Replace(tc.call, `"file_id":`, `"execution":"server","file_id":`, 1), input[1])
			requireJSONField(t, output, input[2])
		})
	}
}

func TestHostedVideoReadOmissionStillChecksReferencesAndPairing(t *testing.T) {
	user := model.NewUserMessage("inspect")
	user.AddVideoFileID("file-demo")
	call := videoResponse(hostedReadCall).Choices[0].Message
	result := videoResponse(fmt.Sprintf(hostedReadOutput, `"missing"`)).Choices[0].Message
	invalid := videoResponse(strings.Replace(hostedReadCall, `"end_seconds":1`, `"end_seconds":0`, 1)).Choices[0].Message
	incomplete := videoResponse(strings.Replace(intervalCall, `"start_seconds":1.5,`, "", 1)).Choices[0].Message
	m := New("gpt-5")
	for _, tc := range []struct {
		msgs []model.Message
		want string
	}{
		{[]model.Message{call}, "no matching server video reference"},
		{[]model.Message{user, result}, "no matching preceding"},
		{[]model.Message{user, call, call}, "duplicate video_read_call"},
		{[]model.Message{user, call, result}, "duplicate video_read_call_output"},
		{[]model.Message{user, invalid}, "invalid video read interval"},
		{[]model.Message{videoRequest().Messages[0], incomplete}, "missing video read parameters"},
	} {
		_, _, err := m.buildParams(t.Context(), &model.Request{Messages: tc.msgs})
		require.ErrorContains(t, err, tc.want)
	}
}

func TestVideoTranscriptPairsAndCallIDCollisions(t *testing.T) {
	const function = `{"type":"function_call","call_id":"read","name":"render","arguments":"{}"}`
	for _, tc := range []struct{ items, want string }{
		{hostedMetadataCall, "has no video_metadata_call_output"},
		{hostedMetadataOutput, "no matching preceding"},
		{hostedMetadataCall + "," + hostedMetadataOutput + "," + hostedMetadataOutput, "duplicate video_metadata_call_output"},
		{function + "," + intervalCall, "duplicate video_read_call"},
		{intervalCall + "," + function, "duplicate function call"},
		{metadataCall + `,{"type":"video_metadata_call_output","call_id":"meta","execution":"client","output":{"duration_seconds":1,"width":1,"height":1,"has_audio":false,"source_fps":1}}`, "must be recorded on a tool message"},
	} {
		_, err := projectResponse(decodeResponse(t, `{"status":"completed","output":[`+tc.items+`]}`), "gpt-5")
		require.ErrorContains(t, err, tc.want)
	}
}

func TestVideoPermissionErrorPreserved(t *testing.T) {
	const reason = "The video tool is not enabled for this organization."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"`+reason+`","type":"invalid_request_error","code":"invalid_value","param":"input"}}`)
	}))
	defer srv.Close()
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL), WithClientVideoRead(&testVideoReader{}))
	interrupted := videoRequest()
	interrupted.Messages = append(interrupted.Messages, videoResponse(intervalCall).Choices[0].Message, model.NewUserMessage("continue"))
	for _, req := range []*model.Request{videoRequest(), interrupted} {
		ch, err := m.GenerateContent(t.Context(), req)
		require.NoError(t, err)
		got := collect(t, ch)
		require.Len(t, got, 1)
		require.NotNil(t, got[0].Error)
		require.Equal(t, reason, got[0].Error.Message)
		require.Equal(t, "invalid_value", *got[0].Error.Code)
		require.Equal(t, "input", *got[0].Error.Param)
	}
}

func TestVideoInputMediaLimitAcrossMessagesAndReads(t *testing.T) {
	const img = "data:image/png;base64,YQ=="
	const audio = "data:audio/wav;base64,YQ=="
	user := videoRequest().Messages[0]
	user.AddImageData([]byte("a"), "", "png")
	user.AddAudioURL(audio, "wav")
	user.AddImageURL("https://example.org/image", "")
	fn := model.NewAssistantMessage("")
	fn.ToolCalls = []model.ToolCall{{ID: "render", Function: model.FunctionDefinitionParam{Name: "render"}}}
	tool := model.NewToolMessage("render", "render", img)
	tool.AddImageURL(img, "")
	tool.AddAudioData([]byte("a"), "wav")
	result := func(id, output string) model.Message {
		msg := model.NewToolMessage(id, VideoReadToolName, "")
		msg.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: "gpt-5",
			Payload: json.RawMessage(fmt.Sprintf(`[{"type":"video_read_call_output","call_id":"%s","execution":"client","status":"completed","output":%s}]`, id, output))}
		return msg
	}
	msgs := []model.Message{
		user, fn, tool,
		videoResponse(intervalCall).Choices[0].Message,
		result("read", `{"frames":[{"image_url":"data:image\/png;base64,YQ=="},{"image_url":"https://example.org/frame"}]}`),
		videoResponse(soundCall).Choices[0].Message,
		result("sound", `{"audio":{"audio_url":"`+audio+`"}}`),
	}
	m := New("gpt-5")
	// Simulate a long prefix, then measure every remaining URL via the real converters.
	total := int64(3 * (len(img) + len(audio)))
	for _, delta := range []int64{-1, 0, 1} {
		calls := newCallTracker()
		calls.inlineBytes = maxInlineMediaBytes - total + delta
		_, err := m.convertInput(msgs, calls)
		require.Equal(t, int64(maxInlineMediaBytes)+delta, calls.inlineBytes)
		if delta < 0 {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "less than 536870912 bytes")
		}
	}
}

func TestVideoMediaLimitOmitsUnreplayableHostedResults(t *testing.T) {
	user := model.NewUserMessage("inspect")
	user.AddVideoFileID("file-demo")
	const image = "data:image/png;base64,YQ=="
	const media = `{"frames":[{"image_url":"` + image + `"}]}`
	for _, tc := range []struct {
		call, output string
		size         int64
	}{
		{hostedReadCall, media, int64(len(image))},
		{hostedReadCall, `"diagnostic"`, 0},
		{strings.Replace(hostedReadCall, `"start_seconds":0,`, "", 1), media, 0},
		{hostedReadCall, `{"frames":[{"image_url":"` + image + `"},{}]}`, 0},
	} {
		calls := newCallTracker()
		msg := videoResponse(tc.call, fmt.Sprintf(hostedReadOutput, tc.output)).Choices[0].Message
		_, err := New("gpt-5").convertInput([]model.Message{user, msg}, calls)
		require.NoError(t, err)
		require.Equal(t, tc.size, calls.inlineBytes)
	}
}
