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
	"errors"
	"image"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
)

const (
	metadataCall   = `{"type":"video_metadata_call","id":"m","call_id":"meta","execution":"client","video_id":"clip"}`
	intervalCall   = `{"type":"video_read_call","id":"r","call_id":"read","execution":"client","video_id":"clip","status":"completed","start_seconds":1.5,"end_seconds":2.5,"modalities":["frames"],"frames":{"fps":2,"crop":{"x":5,"y":6,"width":80,"height":100},"size":{"width":40,"height":50}},"compression":0.05}`
	soundCall      = `{"type":"video_read_call","id":"s","call_id":"sound","execution":"client","video_id":"clip","status":"completed","start_seconds":0,"end_seconds":1,"modalities":["audio"]}`
	searchForVideo = `{"type":"tool_search_call","call_id":"search","execution":"client","arguments":{"query":"find"}}`
)

func videoRequest() *model.Request {
	msg := model.NewUserMessage("inspect")
	msg.AddVideoAssetID("clip")
	return &model.Request{Messages: []model.Message{msg}}
}

func videoResponse(items ...string) *model.Response {
	msg := model.Message{Role: model.RoleAssistant, ProviderData: &model.ProviderData{
		Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage("[" + strings.Join(items, ",") + "]"),
	}}
	return &model.Response{Choices: []model.Choice{{Message: msg}}}
}

func TestClientVideoMixedActionsAndRecovery(t *testing.T) {
	var calls []string
	reader := &testVideoReader{
		metadata: func(_ context.Context, id string) (video.Metadata, error) {
			calls = append(calls, "meta:"+id)
			return video.Metadata{Duration: 3 * time.Second, Width: 100, Height: 120, SourceFPS: 23.976, HasAudio: true}, nil
		},
		read: func(_ context.Context, id string, req video.ReadRequest) (video.Segment, error) {
			if req.Frames == nil {
				calls = append(calls, "sound:"+id)
				require.Equal(t, video.ReadRequest{End: time.Second, Audio: true}, req)
				return video.Segment{Audio: &video.AudioClip{Data: []byte("m4a"), MIME: "audio/mp4"}}, nil
			}
			calls = append(calls, "read:"+id)
			crop, size := image.Rect(5, 6, 85, 106), image.Pt(40, 50)
			require.Equal(t, video.ReadRequest{Start: 1500 * time.Millisecond, End: 2500 * time.Millisecond,
				Frames: &video.FrameOptions{FPS: 2, Crop: &crop, Size: &size}}, req)
			return video.Segment{Diagnostic: "Try a shorter interval."}, nil
		},
	}
	handler := func(_ context.Context, req *ToolSearchRequest) ([]ToolSearchEntry, error) {
		calls = append(calls, req.CallID)
		return nil, nil
	}
	m := New("gpt-5", WithClientVideoRead(reader), WithClientToolSearch(handler))
	req := videoRequest()
	resp := videoResponse(metadataCall, searchForVideo, intervalCall, soundCall)
	ids, err := providerdata.RequestedActionIDs(resp.Choices[0].Message.ProviderData)
	require.NoError(t, err)
	require.Equal(t, []string{"meta", "search", "read", "sound"}, ids)
	got, err := m.CompleteProviderActions(t.Context(), req, resp)
	require.NoError(t, err)
	require.Len(t, got, 4)
	require.Equal(t, []string{"meta:clip", "search", "read:clip", "sound:clip"}, calls)
	for i, msg := range got {
		require.Equal(t, ids[i], msg.ToolID)
		require.Equal(t, model.RoleTool, msg.Role)
		require.NotContains(t, msg.Content, "base64")
		require.NoError(t, providerdata.ValidateMessage(msg, m.Info()))
	}
	require.Equal(t, VideoReadToolName, got[0].ToolName)
	require.JSONEq(t, `[{"type":"video_metadata_call_output","call_id":"meta","execution":"client",
		"output":{"duration_seconds":3,"width":100,"height":120,"has_audio":true,"source_fps":23.976}}]`, string(got[0].ProviderData.Payload))
	require.JSONEq(t, `[{"type":"video_read_call_output","call_id":"read","execution":"client","status":"completed",
		"output":"Try a shorter interval."}]`, string(got[2].ProviderData.Payload))
	require.JSONEq(t, `[{"type":"video_read_call_output","call_id":"sound","execution":"client","status":"completed",
		"output":{"audio":{"start_seconds":0,"audio_url":"data:audio/mp4;base64,bTRh"}}}]`, string(got[3].ProviderData.Payload))
	calls = nil
	ctx := providerdata.WithActionTools(t.Context(), &providerdata.ActionTools{SavedResults: got[:3]})
	rest, err := m.CompleteProviderActions(ctx, req, resp)
	require.NoError(t, err)
	require.Equal(t, got[3:], rest)
	require.Equal(t, []string{"sound:clip"}, calls)
	req.Messages = append(req.Messages, resp.Choices[0].Message)
	req.Messages = append(req.Messages, got...)
	body := captureRequest(t, req, WithClientVideoRead(reader), WithClientToolSearch(handler)).body
	require.Len(t, body["input"], 9)
	require.Len(t, body["tools"], 2)
	final := captureRequestWithContext(modelrequest.WithToolsDisabled(t.Context()), t, req,
		WithClientVideoRead(reader), WithClientToolSearch(handler)).body
	require.Equal(t, body["tools"], final["tools"])
	require.Equal(t, "none", final["tool_choice"])
	require.Equal(t, body["input"], final["input"])
	require.Len(t, calls, 1, "replay must not call the handler")
}

func TestClientVideoValidatesWholeResponseBeforeDispatch(t *testing.T) {
	var effects int
	m := New("gpt-5", WithClientVideoRead(&testVideoReader{}),
		WithClientToolSearch(func(context.Context, *ToolSearchRequest) ([]ToolSearchEntry, error) { effects++; return nil, nil }))
	for _, change := range [][2]string{
		{`"clip"`, `"unknown"`}, {`"read"`, `"search"`}, {`"completed"`, `"in_progress"`},
		{`"start_seconds":1.5`, `"start_seconds":null`}, {`"start_seconds":1.5`, `"start_seconds":-1`},
		{`"end_seconds":2.5`, `"end_seconds":1.5`}, {`"end_seconds":2.5`, `"end_seconds":1e20`},
		{`["frames"]`, `[]`}, {`["frames"]`, `["unknown"]`}, {`["frames"]`, `["audio","audio"]`},
		{`"frames":{`, `"unused":{`}, {`"fps":2`, `"fps":0`}, {`"x":5`, `"x":-1`},
		{`"x":5`, `"x":null`}, {`"height":50`, `"height":0`}, {`"compression":0.05`, `"compression":1.1`},
	} {
		bad := strings.Replace(intervalCall, change[0], change[1], 1)
		require.NotEqual(t, intervalCall, bad)
		_, err := m.CompleteProviderActions(t.Context(), videoRequest(), videoResponse(searchForVideo, bad))
		require.Error(t, err, bad)
	}
	require.Zero(t, effects)
	noRef := &model.Request{Messages: []model.Message{model.NewUserMessage(`{"video_id":"clip"}`)}}
	_, err := m.CompleteProviderActions(t.Context(), noRef, videoResponse(metadataCall))
	require.ErrorContains(t, err, "no matching client video reference")
	_, err = m.CompleteProviderActions(modelrequest.WithToolsDisabled(t.Context()), videoRequest(), videoResponse(metadataCall))
	require.ErrorContains(t, err, "tools are disabled")
	partial := videoResponse(intervalCall)
	partial.IsPartial = true
	got, err := m.CompleteProviderActions(t.Context(), videoRequest(), partial)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestVideoReaderErrorAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cause := errors.New("denied")
	reader := &testVideoReader{metadata: func(context.Context, string) (video.Metadata, error) {
		return video.Metadata{}, cause
	}}
	m := New("gpt-5", WithClientVideoRead(reader))
	msgs, err := m.CompleteProviderActions(ctx, videoRequest(), videoResponse(metadataCall))
	require.ErrorIs(t, err, cause)
	require.Empty(t, msgs)
	reader.metadata = func(context.Context, string) (video.Metadata, error) { return video.Metadata{}, nil }
	_, err = m.CompleteProviderActions(ctx, videoRequest(), videoResponse(metadataCall))
	require.ErrorContains(t, err, "invalid video metadata")
	reader.read = func(context.Context, string, video.ReadRequest) (video.Segment, error) {
		cancel()
		return video.Segment{Diagnostic: "ignore"}, nil
	}
	msgs, err = m.CompleteProviderActions(ctx, videoRequest(), videoResponse(intervalCall))
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, msgs)
	_, err = m.CompleteProviderActions(ctx, videoRequest(), videoResponse(metadataCall))
	require.ErrorIs(t, err, context.Canceled)
}

func TestVideoReaderRejectsBadSegments(t *testing.T) {
	frame := video.Frame{At: time.Second, MIME: "image/jpeg", Data: []byte("jpg")}
	clip := &video.AudioClip{Start: time.Second, MIME: "audio/wav", Data: []byte("wav")}
	req := video.ReadRequest{Start: time.Second, End: 2 * time.Second, Frames: &video.FrameOptions{FPS: 1}}
	for _, seg := range []video.Segment{
		{}, {Diagnostic: " "}, {Diagnostic: strings.Repeat("x", 2001)},
		{Diagnostic: "no", Audio: clip}, {Frames: []video.Frame{frame}, Audio: clip},
		{Frames: []video.Frame{frame, frame}},
		{Frames: []video.Frame{{At: 0}}}, {Frames: []video.Frame{{At: 2 * time.Second}}},
		{Frames: []video.Frame{{At: time.Second, MIME: "image/gif", Data: []byte("gif")}}},
		{Frames: []video.Frame{{At: time.Second, MIME: "image/png"}}},
	} {
		_, err := encodeVideoSegment(req, seg)
		require.Error(t, err)
	}
	req.Audio = true
	_, err := encodeVideoSegment(req, video.Segment{Frames: []video.Frame{frame}})
	require.NoError(t, err, "silent source")
	req.Frames = nil
	for _, seg := range []video.Segment{
		{}, {Frames: []video.Frame{frame}, Audio: clip},
		{Audio: &video.AudioClip{Start: time.Second, MIME: "audio/pcm", Data: []byte("pcm")}},
		{Audio: &video.AudioClip{Start: 0, MIME: "audio/wav", Data: []byte("wav")}},
	} {
		_, err := encodeVideoSegment(req, seg)
		require.Error(t, err)
	}
}
