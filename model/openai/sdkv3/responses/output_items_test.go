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

func TestUnknownOutputIsOpaqueDuringProjectionAndReplay(t *testing.T) {
	const payload = `[{"type":"vendor_result","content":"opaque","count":9007199254740993,"data":{"type":"nested","Type":"preserved"}},
        {"type":"vendor_trace","execution":{"remote":true},"status":42,"tools":{"name":"hidden"}},
        {"type":"custom_tool_call","name":"weather","call_id":"fake","input":"never execute"},
        {"type":"mcp_approval_request","id":"ask","name":"send"},
        {"type":"message","role":"assistant","id":"m","status":"completed","content":[{"type":"output_text","text":"answer"}]}]`
	data := &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(payload)}
	msg, err := New("gpt-5").ProjectProviderData(data)
	require.NoError(t, err)
	require.Equal(t, "answer", msg.Content)
	require.Empty(t, msg.ToolCalls)
	require.Equal(t, payload, string(msg.ProviderData.Payload))

	// A different Responses model can replay the original items without
	// interpreting an extension, calling a tool or sending an approval.
	items, err := New("another-model").convertMessages([]model.Message{msg})
	require.NoError(t, err)
	body, err := json.Marshal(items)
	require.NoError(t, err)
	require.JSONEq(t, payload, string(body))
	require.Contains(t, string(body), "9007199254740993")

	var projector responseshistory.Projector
	_, _, err = projector.ProjectMessage(msg)
	require.Error(t, err)
}

func TestItemReferenceSurvivesProjectionAndReplay(t *testing.T) {
	const payload = `[{"type":"item_reference","id":"msg_saved","vendor":{"revision":2}}]`
	m := New("gpt-5")
	data := &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(payload)}
	msg, err := m.ProjectProviderData(data)
	require.NoError(t, err)
	require.Empty(t, msg.Content)
	require.Empty(t, msg.ToolCalls)
	require.NotNil(t, msg.ProviderData)
	require.Equal(t, payload, string(msg.ProviderData.Payload))

	items, err := m.convertMessages([]model.Message{msg})
	require.NoError(t, err)
	body, err := json.Marshal(items)
	require.NoError(t, err)
	require.Equal(t, payload, string(body))
}

func TestProjectProviderDataWithoutItemIDs(t *testing.T) {
	const payload = `[
		{"type":"reasoning","status":"incomplete","summary":[{"type":"summary_text","text":"summary"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}
	]`
	data := &model.ProviderData{Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(payload)}
	msg, err := New("gpt-5").ProjectProviderData(data)
	require.NoError(t, err)
	require.Equal(t, "summary", msg.ReasoningContent)
	require.Equal(t, "answer", msg.Content)
	require.Equal(t, payload, string(msg.ProviderData.Payload))
}

func TestOutputReplayValidatesKnownItems(t *testing.T) {
	for _, tc := range []struct{ kind, fields, want string }{
		{"function_call", `"name":"bad","arguments":"{}"`, "empty call_id"},
		{"tool_search_call", `"execution":"client"`, "empty call_id"},
		{"tool_search_output", `"execution":"invalid"`, "unsupported execution"},
		{"message", `"role":"user","id":"m","status":"completed"`, "want assistant"},
		{"reasoning", `"summary":{}`, "decode:"},
		{"function_call_output", `"call_id":"c","output":"bad"`, "unsupported native item"},
		{"mcp_approval_response", `"approval_request_id":"ask","approve":true`, "unsupported native item"},
		{"", `"id":"empty"`, "empty type"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			m := New("gpt-5")
			data := &model.ProviderData{Protocol: responseProvider, Model: "gpt-5",
				Payload: json.RawMessage(`[{"type":"` + tc.kind + `",` + tc.fields + `}]`)}
			_, err := m.ProjectProviderData(data)
			require.ErrorContains(t, err, tc.want)
			_, err = m.convertMessages([]model.Message{{Role: model.RoleAssistant, ProviderData: data}})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestOutputItemTypeMustBeUnambiguous(t *testing.T) {
	m := New("gpt-5")
	for _, tc := range []struct{ name, raw string }{
		{"approval", `{"type":"mcp_approval_response","approval_request_id":"a","approve":true,"Type":"vendor"}`},
		{"result", `{"type":"function_call_output","call_id":"c","output":"ok","TYPE":"vendor"}`},
		{"reversed", `{"Type":"function_call","type":"vendor"}`},
		{"missing lowercase", `{"Type":"vendor"}`},
		{"duplicate", `{"type":"function_call_output","type":"vendor"}`},
		{"escaped duplicate", `{"type":"vendor","t\u0079pe":"vendor"}`},
		{"non-string", `{"type":42}`},
		{"known call", `{"type":"vendor","Type":"function_call","call_id":"c","name":"weather","arguments":"{}"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := &model.ProviderData{Protocol: responseProvider, Model: "gpt-5",
				Payload: json.RawMessage("[" + tc.raw + "]")}
			_, err := m.ProjectProviderData(data)
			require.ErrorContains(t, err, "type")
			_, err = m.convertMessages([]model.Message{{Role: model.RoleAssistant, ProviderData: data}})
			require.ErrorContains(t, err, "type")
		})
	}
}

func TestUnknownOutputKeepsClientSearchPending(t *testing.T) {
	const output = `{"status":"completed","output":[
        {"type":"vendor_record","execution":"server","call_id":"ignored"},
        {"type":"tool_search_call","execution":"client","call_id":"search","arguments":{"query":"invoice"}}]}`
	m := New("gpt-5", WithClientToolSearch(
		func(_ context.Context, req *ToolSearchRequest) ([]ToolSearchEntry, error) {
			require.Equal(t, "invoice", req.Query)
			return nil, nil
		}))
	resp, err := projectResponse(decodeResponse(t, output), "gpt-5")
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

func TestStreamReplaysUnknownDoneItems(t *testing.T) {
	const record = `{"type":"vendor_record","status":"not_a_standard_status","id":"fs"}`
	const state = `{"type":"compaction","id":"cmp","encrypted_content":"opaque"}`
	done := `{"type":"response.output_item.done","output_index":0,"item":` + record + `}`
	compact := `{"type":"response.output_item.done","output_index":1,"item":` + state + `}`
	got := collectStream(t, done, compact, emptyCompletedEvent)
	require.Len(t, got, 1)
	require.Nil(t, got[0].Error)
	require.True(t, got[0].Done)
	msg := got[0].Choices[0].Message
	require.Empty(t, msg.Content)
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

func TestStreamSkipsUnknownItemPresentOnlyInTerminalOutput(t *testing.T) {
	const record = `{"type":"vendor_lookup_call","id":"lookup"}`
	const answer = `{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Sunny"}]}`
	got := collectStream(t,
		`{"type":"response.output_item.done","output_index":1,"item":`+answer+`}`,
		`{"type":"response.completed","response":{"id":"r","status":"completed","output":[`+record+`,`+answer+`]}}`,
	)
	require.Len(t, got, 1)
	require.Nil(t, got[0].Error)
	require.True(t, got[0].Done)
	msg := got[0].Choices[0].Message
	require.NotNil(t, msg.ProviderData)
	require.JSONEq(t, "["+answer+"]", string(msg.ProviderData.Payload))

	next := captureRequest(t, &model.Request{Messages: []model.Message{msg, model.NewUserMessage("continue")}})
	input, ok := next.body["input"].([]any)
	require.True(t, ok)
	require.Len(t, input, 2)
	requireJSONField(t, answer, input[0])
}
