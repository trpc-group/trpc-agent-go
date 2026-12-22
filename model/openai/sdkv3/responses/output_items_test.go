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
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestReplayOnlyOutputTypesAreModelScoped(t *testing.T) {
	const payload = `[{"type":"acme_result","content":"opaque","count":9007199254740993},
        {"type":"acme_trace","execution":"server","status":"completed","tools":{"name":"hidden"}},
        {"type":"message","role":"assistant","id":"m","status":"completed","content":[{"type":"output_text","text":"answer"}]}]`
	data := &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(payload)}
	kinds := []string{"acme_result"}
	opt := WithReplayOnlyOutputTypes(kinds...)
	kinds[0] = "other"
	m := New("gpt-5", opt, WithReplayOnlyOutputTypes("acme_trace"))
	msg, err := m.ProjectProviderData(data)
	require.NoError(t, err)
	require.Equal(t, "answer", msg.Content)
	require.Empty(t, msg.ToolCalls)
	require.Equal(t, payload, string(msg.ProviderData.Payload))
	items, err := m.convertMessages([]model.Message{msg})
	require.NoError(t, err)
	body, err := json.Marshal(items)
	require.NoError(t, err)
	require.JSONEq(t, payload, string(body))
	require.Contains(t, string(body), "9007199254740993")
	// Opting into native replay cannot grant permission to discard the
	// record when switching to another protocol.
	var projector responseshistory.Projector
	_, _, err = projector.ProjectMessage(msg)
	require.Error(t, err)
	other := New("gpt-5")
	_, err = other.ProjectProviderData(data)
	require.ErrorContains(t, err, `unsupported native item type "acme_result"`)
	_, err = other.convertMessages([]model.Message{msg})
	require.ErrorContains(t, err, `unsupported native item type "acme_result"`)
}

func TestReplayOnlyTypesCannotMaskActions(t *testing.T) {
	for _, tc := range []struct{ kind, fields, want string }{
		{"function_call", `"name":"bad","arguments":"{}"`, "empty call_id"},
		{"tool_search_call", `"execution":"client"`, "empty call_id"},
		{"message", `"role":"user","id":"m","status":"completed"`, "want assistant"},
		{"reasoning", `"summary":[]`, "empty id"},
		{"custom_tool_call", `"call_id":"c","name":"run","status":"completed"`, "unsupported native item"},
		{"mcp_approval_request", `"id":"ask","name":"send"`, "unsupported native item"},
		{"item_reference", `"id":"ref"`, "unsupported native item"},
		{"function_call_output", `"call_id":"c","output":"bad"`, "unsupported native item"},
		{"computer_call", `"status":"completed"`, "unsupported native item"},
		{"vendor_call", `"execution":"client"`, "unsupported execution"},
		{"web_search_call", `"execution":"client"`, "unsupported execution"},
		{"file_search_call", `"status":"searching"`, "nonterminal status"},
		{"image_generation_call", `"status":"generating"`, "nonterminal status"},
		{"code_interpreter_call", `"status":"interpreting"`, "nonterminal status"},
		{"compaction", `"id":"cmp"`, "encrypted content"},
		{"", `"id":"empty"`, "unsupported native item"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			m := New("gpt-5", WithReplayOnlyOutputTypes(tc.kind))
			data := &model.ProviderData{Protocol: responseProvider, Model: "gpt-5",
				Payload: json.RawMessage(`[{"type":"` + tc.kind + `",` + tc.fields + `}]`)}
			_, err := m.ProjectProviderData(data)
			require.ErrorContains(t, err, tc.want)
			_, err = m.convertMessages([]model.Message{{Role: model.RoleAssistant, ProviderData: data}})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestReplayOnlyItemsKeepClientSearchPending(t *testing.T) {
	const output = `{"status":"completed","output":[
        {"type":"vendor_record","execution":"server","call_id":"ignored"},
        {"type":"tool_search_call","execution":"client","call_id":"search","arguments":{"query":"invoice"}}]}`
	m := New("gpt-5", WithReplayOnlyOutputTypes("vendor_record"), WithClientToolSearch(
		func(_ context.Context, req *ToolSearchRequest) ([]ToolSearchEntry, error) {
			require.Equal(t, "invoice", req.Query)
			return nil, nil
		}))
	resp, err := m.projectRequestResponse(decodeResponse(t, output), nil)
	require.NoError(t, err)
	require.False(t, resp.Done)
	ids, err := providerdata.RequestedActionIDs(resp.Choices[0].Message.ProviderData)
	require.NoError(t, err)
	require.Equal(t, []string{"search"}, ids)
	results, err := m.CompleteProviderActions(context.Background(), &model.Request{}, resp)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "search", results[0].ToolID)
}

func TestHostedRecordsInStreamDoneFallback(t *testing.T) {
	const record = `{"type":"file_search_call","status":"incomplete","id":"fs"}`
	const state = `{"type":"compaction","id":"cmp","encrypted_content":"opaque"}`
	done := `{"type":"response.output_item.done","output_index":0,"item":` + record + `}`
	compact := `{"type":"response.output_item.done","output_index":1,"item":` + state + `}`
	got := collectStream(t, done, compact, emptyCompletedEvent)
	require.Len(t, got, 1)
	require.Nil(t, got[0].Error)
	msg := got[0].Choices[0].Message
	require.Empty(t, msg.ToolCalls)
	require.NotNil(t, msg.ProviderData)
	require.JSONEq(t, "["+record+","+state+"]", string(msg.ProviderData.Payload))
	items, err := New("gpt-5").convertMessages([]model.Message{msg})
	require.NoError(t, err)
	input, err := json.Marshal(items)
	require.NoError(t, err)
	require.JSONEq(t, "["+record+","+state+"]", string(input))
	requireTerminalError(t, collectStream(t, done, compact, `{"type":"response.failed","response":{"status":"failed","error":{"message":"failed"}}}`))
}
