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

func TestClientVideoPromptOnlyForReferences(t *testing.T) {
	m := New("gpt-5", WithClientVideoRead(&testVideoReader{}))
	require.False(t, modelrequest.HasBuiltinTools(m, nil))
	require.False(t, modelrequest.HasBuiltinTools(m, &model.Request{Messages: []model.Message{model.NewUserMessage("clip")}}))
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
		{[]model.Message{user, call}, "has no video_read_call_output"},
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
	// An after-model edit may replace a native call. With the original
	// request available, reject an unreferenced asset during reprojection.
	data := videoResponse(bad).Choices[0].Message.ProviderData
	_, err = m.ProjectProviderDataWithRequest(videoRequest(), data)
	require.ErrorContains(t, err, "no matching client video reference")
	_, err = m.ProjectProviderData(data)
	require.NoError(t, err)
	_, err = m.ProjectProviderDataWithRequest(videoRequest(), call.ProviderData)
	require.NoError(t, err)
	_, plan, err := m.buildParams(t.Context(), videoRequest())
	require.NoError(t, err)
	_, err = projectRequestResponse(decodeResponse(t, `{"status":"completed","output":[`+bad+`]}`), "gpt-5", plan)
	require.ErrorContains(t, err, "no matching client video reference")
}

func TestVideoTranscriptPairsAndCallIDCollisions(t *testing.T) {
	const hosted = `{"type":"video_metadata_call","execution":"server","id":"vm","file_id":"file-demo","call_id":"hosted"}`
	const result = `{"type":"video_metadata_call_output","execution":"server","id":"vmo","call_id":"hosted","output":"unavailable"}`
	const function = `{"type":"function_call","call_id":"read","name":"render","arguments":"{}"}`
	for _, tc := range []struct{ items, want string }{
		{hosted, "has no video_metadata_call_output"},
		{result, "no matching preceding"},
		{hosted + "," + result + "," + result, "duplicate video_metadata_call_output"},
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
	ch, err := m.GenerateContent(t.Context(), videoRequest())
	require.NoError(t, err)
	got := collect(t, ch)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].Error)
	require.Equal(t, reason, got[0].Error.Message)
	require.Equal(t, "invalid_value", *got[0].Error.Code)
	require.Equal(t, "input", *got[0].Error.Param)
}
