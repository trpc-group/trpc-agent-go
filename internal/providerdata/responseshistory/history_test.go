//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responseshistory

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestReadCompletedPreservesNativeRecords(t *testing.T) {
	const (
		reasoning = `{"type":"reasoning","id":"r","encrypted_content":"opaque","future":9007199254740993}`
		call      = `{"type":"function_call","call_id":"c","name":"lookup","arguments":"{}"}`
		message   = `{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"source","annotations":[{"type":"url_citation"}]}]}`
	)
	// Both annotated text and a message following a call are valid native
	// records, even for a target that cannot represent them in this order.
	input := json.RawMessage("[" + reasoning + "," + call + "," + message + "]")
	items, err := ReadCompleted(input)
	require.NoError(t, err)
	require.Len(t, items, 3)
	require.Equal(t, reasoning, string(items[0].Raw))
	require.Equal(t, call, string(items[1].Raw))
	require.Empty(t, items[1].ID)
	require.Equal(t, "c", items[1].CallID)
	require.Equal(t, message, string(items[2].Raw))
	require.Len(t, items[2].Content, 1)
	require.Equal(t, "source", items[2].Content[0].Text)
	require.JSONEq(t, `[{"type":"url_citation"}]`, string(items[2].Content[0].Annotations))
}

func TestReadCompletedRejectsInvalidHistory(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"missing payload", "", "payload is empty"},
		{"null array", "null", "must be an item array"},
		{"object instead of array", "{}", "must be an item array"},
		{"invalid second item", `[{"type":"reasoning","id":"r"},42]`, "item 1: decode:"},
		{"unknown type", `[{"type":"other"}]`, "unsupported native item type"},
		{"missing reasoning id", `[{"type":"reasoning"}]`, "empty id"},
		{"unfinished call", `[{"type":"function_call","status":"in_progress"}]`, "want completed"},
		{"missing message status", `[{"type":"message","id":"m","role":"assistant"}]`, "want completed"},
		{"wrong role", `[{"type":"message","id":"m","status":"completed","role":"user"}]`, "want assistant"},
		{"unsupported content", `[{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"other"}]}]`, "unsupported content type"},
		{"missing call id", `[{"type":"function_call","id":"item","name":"f","arguments":"{}"}]`, "empty call_id"},
		{"missing function name", `[{"type":"function_call","call_id":"c","arguments":"{}"}]`, "empty name"},
		{"non-string arguments", `[{"type":"function_call","call_id":"c","name":"f","arguments":[]}]`, "arguments must be a string"},
		{"null arguments", `[{"type":"function_call","call_id":"c","name":"f","arguments":null}]`, "arguments must be a string"},
		{"missing arguments", `[{"type":"function_call","call_id":"c","name":"f"}]`, "arguments must be a string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, err := ReadCompleted(json.RawMessage(tc.input))
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, items)
		})
	}
}

func TestReadWebSearchInCompletedResponse(t *testing.T) {
	for _, status := range []string{"", "completed", "failed", "incomplete", "searching", "in_progress", "vendor_status"} {
		raw := `{"type":"web_search_call","id":"ws","status":"` + status + `","action":{"type":"open_page","url":"https://example.org"}}`
		items, err := ReadCompleted(json.RawMessage("[" + raw + "]"))
		require.NoError(t, err, "status %q", status)
		require.Len(t, items, 1)
		require.Equal(t, WebSearchCall, items[0].Type)
		require.Equal(t, status, items[0].Status)
		require.Equal(t, raw, string(items[0].Raw))
	}
}

func TestReadToolSearchRequiresConsumerSupport(t *testing.T) {
	const call = `{"type":"tool_search_call","execution":"client","call_id":"s","arguments":{"query":"invoice"}}`
	const result = `{"type":"tool_search_output","execution":"client","call_id":"s","tools":[],"future":9007199254740993}`
	raw := json.RawMessage("[" + call + "," + result + "]")
	_, err := ReadCompleted(raw)
	require.ErrorContains(t, err, "unsupported native item type")
	items, err := ReadCompletedWithToolSearch(raw)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, call, string(items[0].Raw))
	require.JSONEq(t, `{"query":"invoice"}`, string(items[0].SearchArguments()))
	require.Equal(t, result, string(items[1].Raw))
}

func TestReadVideoRequiresConsumerSupport(t *testing.T) {
	const call = `{"type":"video_read_call","id":"vr","call_id":"r","status":"completed","execution":"client","video_id":"v1","start_seconds":0,"end_seconds":1,"modalities":["audio"],"future":9007199254740993}`
	const output = `{"type":"video_read_call_output","status":"completed","execution":"client","call_id":"r","output":"silent"}`
	raw := json.RawMessage("[" + call + "," + output + "]")
	for _, read := range []func(json.RawMessage) ([]Item, error){ReadCompleted, ReadCompletedWithToolSearch} {
		_, err := read(raw)
		require.ErrorContains(t, err, "unsupported native item type")
	}
	items, err := ReadCompletedWithActions(raw)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.True(t, items[0].IsVideoCall())
	require.True(t, items[1].IsVideoOutput())
	require.Equal(t, call, string(items[0].Raw))
	require.Equal(t, output, string(items[1].Raw))
	require.Equal(t, "v1", items[0].VideoID)
}

func TestFilterVideoItems(t *testing.T) {
	const (
		read      = `{"type":"video_read_call","id":"vr","call_id":"r","status":"completed","video_id":"v1","future":9007199254740993}`
		meta      = `{"type":"video_metadata_call","id":"vm","call_id":"m","execution":"client","video_id":"v1"}`
		hosted    = `{"type":"video_metadata_call","id":"vm2","call_id":"h","execution":"server","file_id":"file1"}`
		search    = `{"type":"tool_search_call","call_id":"s","execution":"client","arguments":{}}`
		extension = `{"type":"future_tool","status":17,"content":0,"extra":9007199254740993}`
		rest      = hosted + "," + search + "," + extension
		original  = "[" + read + "," + meta + "," + rest + "]"
	)
	data := &model.ProviderData{Protocol: Protocol, Model: "producer", Payload: json.RawMessage(original)}
	none := func(Item) bool { return false }
	require.Same(t, data, InspectVideo(data).Filter(func(Item) bool { return true }))
	for _, tc := range []struct{ answered, want string }{
		{"r", "[" + read + "," + rest + "]"},
		{"m", "[" + meta + "," + rest + "]"},
		{"", "[" + rest + "]"},
	} {
		got := InspectVideo(data).Filter(func(item Item) bool { return item.Execution == "server" || tc.answered == item.CallID })
		require.NotNil(t, got)
		require.Equal(t, data.Model, got.Model)
		require.Equal(t, data.Protocol, got.Protocol)
		require.Equal(t, tc.want, string(got.Payload))
		require.Equal(t, original, string(data.Payload))
	}
	data.Payload = json.RawMessage("[" + read + "," + meta + "]")
	require.Nil(t, InspectVideo(data).Filter(none))
	data.Protocol = "another.protocol"
	require.Nil(t, InspectVideo(data))
	data.Protocol = Protocol
	for _, payload := range []string{"", "video_", `[{"type":"message","text":"video_read_call"}]`, `[{"type":"message","text":"hello"}]`} {
		data.Payload = json.RawMessage(payload)
		require.Nil(t, InspectVideo(data))
	}
	data.Payload = json.RawMessage(strings.ReplaceAll(original, "video_", `v\u0069deo_`))
	record := InspectVideo(data)
	require.NotNil(t, record)
	var ids []string
	record.Visit(func(v Item) { ids = append(ids, v.CallID) })
	require.Equal(t, []string{"r", "m", "h"}, ids)
}

func TestReadVideoNormalizesImplicitExecution(t *testing.T) {
	const read = `{"type":"video_read_call","id":"vr","call_id":"r","status":"completed","video_id":"v1","future":9007199254740993}`
	raw := json.RawMessage(read)
	_, err := ReadCompletedItem(raw)
	require.ErrorContains(t, err, "unsupported native item type")
	item, err := ReadCompletedActionItem(raw)
	require.NoError(t, err)
	require.Equal(t, "client", item.Execution)
	require.Contains(t, string(item.Raw), `"execution":"client"`)
	require.Contains(t, string(item.Raw), `"future":9007199254740993`)
	require.Equal(t, read, string(raw))

	const hosted = `{"type":"video_read_call","id":"vr","call_id":"r","status":"completed","file_id":"file-demo"}`
	raw = json.RawMessage(hosted)
	item, err = ReadCompletedActionItem(raw)
	require.NoError(t, err)
	require.Equal(t, "server", item.Execution)
	require.Contains(t, string(item.Raw), `"execution":"server"`)
	require.Equal(t, hosted, string(raw))
}

func TestReadVideoRejectsInvalidRecords(t *testing.T) {
	for _, raw := range []string{
		`{"type":"video_metadata_call","id":"m","execution":"client","video_id":"v"}`,
		`{"type":"video_metadata_call","call_id":"c","execution":"client","video_id":"v"}`,
		`{"type":"video_metadata_call","id":"m","call_id":"c","execution":"server","video_id":"v"}`,
		`{"type":"video_metadata_call","id":"m","call_id":"c","execution":"client","file_id":"file-x","video_id":"v"}`,
		`{"type":"video_read_call","id":"r","call_id":"c","status":"in_progress","execution":"client","video_id":"v"}`,
		`{"type":"video_read_call","id":"r","call_id":"c","status":"completed","execution":"","video_id":"v"}`,
		`{"type":"video_read_call","id":"r","call_id":"c","status":"completed","execution":"","file_id":"file-demo"}`,
		`{"type":"video_read_call","id":"r","call_id":"c","status":"completed","file_id":"file-demo","video_id":"v"}`,
		`{"type":"video_read_call_output","call_id":"c","execution":"client","status":"completed"}`,
		`{"type":"video_metadata_call_output","call_id":"c","execution":"server"}`,
		`{"type":"video_read_call_output","call_id":"c","execution":"server","status":"completed","output":null}`,
		`{"type":"video_metadata_call_output","call_id":"c","execution":"client","output":"failed"}`,
	} {
		_, err := ReadCompletedActionItem(json.RawMessage(raw))
		require.Error(t, err, raw)
	}
}

func TestVideoReferenceLimits(t *testing.T) {
	asset := strings.Repeat("片", 21) + "1"
	file := "file-" + strings.Repeat("a", 59)
	require.NoError(t, ValidateVideoReference(&model.Video{AssetID: asset}))
	require.NoError(t, ValidateVideoReference(&model.Video{FileID: file}))
	for _, video := range []*model.Video{
		nil, {}, {AssetID: " "}, {AssetID: "\xff"}, {AssetID: asset + "2"},
		{FileID: "not-file"}, {FileID: file + "2"}, {AssetID: asset, FileID: file},
		{AssetID: asset, URL: "https://example.org"}, {FileID: file, Data: []byte("clip")},
	} {
		require.Error(t, ValidateVideoReference(video), "%+v", video)
	}
}

func TestReadVideoMediaMeasuresDecodedDataURLs(t *testing.T) {
	const prefix = `{"type":"video_read_call_output","status":"completed","call_id":"r","execution":"server","output":`
	const output = `{"frames":[{"image_url":"data:image\/png;base64,eA=="},{"image_url":"https://example.org/file"}],"audio":{"audio_url":"DATA:audio/wav;base64,eA=="}}`
	item, err := ReadCompletedActionItem(json.RawMessage(prefix + output + "}"))
	require.NoError(t, err)
	require.False(t, item.MissingVideoMedia)
	require.Equal(t, int64(len("data:image/png;base64,eA==")+len("DATA:audio/wav;base64,eA==")), item.InlineMediaBytes)

	for _, missing := range []string{`{}`, `{"frames":[{"image_url":null}]}`, `{"audio":{"audio_url":""}}`} {
		item, err := ReadCompletedActionItem(json.RawMessage(prefix + missing + "}"))
		require.NoError(t, err)
		require.True(t, item.MissingVideoMedia)
		require.Zero(t, item.InlineMediaBytes)
	}
}
