//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
// Copyright (C) 2026 Tencent. All rights reserved.
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package responses

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestProjectProviderDataPreservesNativeRecord(t *testing.T) {
	adapter := New("model", WithAPIKey("test"))
	const raw = `[
		{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"opaque"},
		{"type":"message","id":"msg_1","status":"completed","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"edited","annotations":[]}]},
		{"type":"function_call","call_id":"call_1","name":"calculator","arguments":"{\"a\":9}","extension":{"key":1}}
	]`
	data := &model.ProviderData{Protocol: responseProvider, Model: "model", Payload: json.RawMessage(raw)}
	message, err := adapter.ProjectProviderData(data)
	require.NoError(t, err)
	require.Equal(t, "edited", message.Content)
	require.Equal(t, "thinking", message.ReasoningContent)
	require.Equal(t, "call_1", message.ToolCalls[0].ID)
	require.JSONEq(t, `{"a":9}`, string(message.ToolCalls[0].Function.Arguments))
	require.Equal(t, raw, string(data.Payload))
	require.Same(t, data, message.ProviderData)

	data.Payload = json.RawMessage(`[]`)
	message, err = adapter.ProjectProviderData(data)
	require.NoError(t, err)
	require.Empty(t, message.ToolCalls)
	require.Empty(t, message.Content)
	data.Model = "another-model"
	_, err = adapter.ProjectProviderData(data)
	require.ErrorContains(t, err, "belongs to protocol")
	data.Model = "model"
	_, err = adapter.ProjectProviderData(nil)
	require.Error(t, err)
	data.Payload = json.RawMessage(`[{"type":"function_call","call_id":"bad","name":"f","arguments":"{"}]`)
	message, err = adapter.ProjectProviderData(data)
	require.NoError(t, err)
	require.Equal(t, "{", string(message.ToolCalls[0].Function.Arguments))
}

func TestSupportsProviderHistory(t *testing.T) {
	adapter := New("target", WithAPIKey("test"))
	require.True(t, adapter.SupportsProviderHistory(responseProvider))
	require.False(t, adapter.SupportsProviderHistory("another.protocol"))
	require.False(t, adapter.SupportsProviderHistory(""))
}

func TestCallbackEditsCannotIntroduceMalformedArguments(t *testing.T) {
	adapter := New("model", WithAPIKey("test"))
	record := func(name, arguments string) *model.ProviderData {
		payload := fmt.Sprintf(`[{"type":"function_call","call_id":"call_1","name":%q,"arguments":%q}]`, name, arguments)
		return &model.ProviderData{Protocol: responseProvider, Model: "model", Payload: json.RawMessage(payload)}
	}
	for _, tc := range []struct {
		name          string
		before, after *model.ProviderData
		wantError     bool
	}{
		{"original malformed arguments survive unrelated edits", record("f", "{"), record("f", "{"), false},
		{"callback corrects malformed arguments", record("f", "{"), record("f", "{}"), false},
		{"callback introduces malformed arguments", record("f", "{}"), record("f", "{"), true},
		{"callback changes malformed arguments", record("f", "{"), record("f", "["), true},
		{"new malformed call", nil, record("f", "{"), true},
		{"arguments not transferable between tools", record("f", "{"), record("g", "{"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var before model.Message
			var err error
			if tc.before != nil {
				before, err = adapter.ProjectProviderData(tc.before)
				require.NoError(t, err)
			}
			after, err := adapter.ProjectProviderData(tc.after)
			require.NoError(t, err)
			err = reconcileProjectedToolNames(nil, tc.before, tc.after, before.ToolCalls, after.ToolCalls)
			if tc.wantError {
				require.ErrorContains(t, err, "call_1")
				return
			}
			require.NoError(t, err)
		})
	}
}
