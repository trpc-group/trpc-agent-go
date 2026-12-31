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
		{"unfinished call", `[{"type":"function_call","status":"in_progress"}]`, "want completed"},
		{"unfinished message", `[{"type":"message","role":"assistant","status":"incomplete","content":[]}]`, "want completed"},
		{"null message status", `[{"type":"message","role":"assistant","status":null,"content":[]}]`, "want completed"},
		{"empty message status", `[{"type":"message","role":"assistant","status":"","content":[]}]`, "want completed"},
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

func TestHostedSearchOnlyExposesToolsFromUsableResults(t *testing.T) {
	for _, tc := range []struct {
		status string
		count  int
	}{
		{``, 1},
		{`"status":"completed",`, 1},
		{`"status":"failed",`, 0},
		{`"status":"in_progress",`, 0},
		{`"status":"vendor_status",`, 0},
		{`"status":null,`, 1},
		{`"status":"",`, 1},
	} {
		raw := `{"type":"tool_search_output","execution":"server",` + tc.status + `"tools":[{"type":"function","name":"lookup"}]}`
		item, err := ReadCompletedItem(json.RawMessage(raw))
		require.NoError(t, err, raw)
		require.Equal(t, raw, string(item.Raw))
		require.Len(t, item.Tools, tc.count, raw)
	}
}

func TestHostedSearchCallsLimitOnlyTheirOwnResults(t *testing.T) {
	const definitions = `"tools":[{"type":"function","name":"lookup"}]`
	const payload = `[
		{"type":"tool_search_call","execution":"server","call_id":"bad","status":"in_progress"},
		{"type":"tool_search_call","execution":"server","call_id":"ok","status":null},
		{"type":"tool_search_output","execution":"server","call_id":"ok",` + definitions + `},
		{"type":"tool_search_output","execution":"server","call_id":"bad","status":"completed",` + definitions + `},
		{"type":"tool_search_call","execution":"server","call_id":null,"status":"failed"},
		{"type":"tool_search_call","execution":"client","call_id":"bad","arguments":{}},
		{"type":"tool_search_call","execution":"server","status":""},
		{"type":"tool_search_output","execution":"server","id":"first",` + definitions + `},
		{"type":"tool_search_output","execution":"server","id":"second","call_id":null,` + definitions + `},
		{"type":"tool_search_output","execution":"client","call_id":"bad",` + definitions + `}
	]`
	items, err := ReadCompletedWithToolSearch(json.RawMessage(payload))
	require.NoError(t, err)
	require.Len(t, items[2].Tools, 1)
	require.Empty(t, items[3].Tools)
	require.Empty(t, items[7].Tools)
	require.Len(t, items[8].Tools, 1)
	require.Len(t, items[9].Tools, 1)
	require.Contains(t, string(items[3].Raw), definitions)
	require.Contains(t, string(items[7].Raw), definitions)
}

func TestHostedSearchReservesExactMatchesBeforeUsingOrder(t *testing.T) {
	const payload = `[
		{"type":"tool_search_call","execution":"server","call_id":"exact","status":"failed"},
		{"type":"tool_search_call","execution":"server","call_id":"other","status":"completed"},
		{"type":"tool_search_call","execution":"server","status":"incomplete"},
		{"type":"tool_search_output","execution":"server","call_id":"result","tools":[{"name":"partial"}]},
		{"type":"tool_search_output","execution":"server","tools":[{"name":"usable"}]},
		{"type":"tool_search_output","execution":"server","call_id":"exact","tools":[{"name":"failed"}]},
		{"type":"tool_search_output","execution":"server","id":"independent","tools":[{"name":"standalone"}]},
		{"type":"tool_search_output","execution":"server","tools":[{"name":"ambiguous"}]}
	]`
	items, err := ReadCompletedWithToolSearch(json.RawMessage(payload))
	require.NoError(t, err)
	require.Empty(t, items[3].Tools)
	require.Len(t, items[4].Tools, 1)
	require.Empty(t, items[5].Tools)
	require.Len(t, items[6].Tools, 1)
	require.Empty(t, items[7].Tools)
}

func TestHostedSearchPairing(t *testing.T) {
	const failed = `{"type":"tool_search_call","execution":"server","status":"failed"}`
	const named = `{"type":"tool_search_call","execution":"server","status":"in_progress","call_id":"a"}`
	const success = `{"type":"tool_search_call","execution":"server","status":"completed"}`
	const bad = `{"type":"tool_search_call","execution":"server","id":"bad","status":"failed"}`
	const ok = `{"type":"tool_search_call","execution":"server","id":"ok","status":"completed"}`
	const linked = `{"type":"tool_search_call","execution":"server","id":"bad","call_id":"a"}`
	const result = `{"type":"tool_search_output","execution":"server","tools":[{"name":"partial"}]}`
	const reordered = `{"tools":[{"name":"partial"}],"type":"tool_search_output","execution":"server"}`
	const null = `{"type":"tool_search_output","execution":"server","call_id":null,"status":null,"tools":[{"name":"partial"}]}`
	const identified = `{"type":"tool_search_output","execution":"server","id":"out","tools":[{"name":"partial"}]}`
	const repeated = `{"type":"tool_search_output","execution":"server","id":"out","status":"completed","tools":[{"name":"partial"}]}`
	const exact = `{"type":"tool_search_output","execution":"server","id":"out","call_id":"a","tools":[{"name":"partial"}]}`
	const unfinished = `{"type":"tool_search_output","execution":"server","id":"out","status":"incomplete","tools":[{"name":"partial"}]}`
	const fresh = `{"type":"tool_search_output","execution":"server","id":"new","tools":[{"name":"other"}]}`
	const other = `{"type":"tool_search_output","execution":"server","call_id":"b","tools":[{"name":"other"}]}`
	const conflict = `{"type":"tool_search_output","execution":"server","id":"out","call_id":"b","tools":[{"name":"other"}]}`
	const sameID = `{"type":"tool_search_output","execution":"server","id":"bad","call_id":"b","tools":[{"name":"other"}]}`
	for _, tc := range []struct {
		name  string
		items []string
		want  []int
	}{
		{"no IDs", []string{failed, result, result}, []int{0, 0}},
		{"anonymous key order", []string{failed, result, reordered}, []int{0, 0}},
		{"anonymous null metadata", []string{failed, success, result, null, fresh}, []int{0, 0, 1}},
		{"anonymous new search", []string{bad, result, null, ok, reordered}, []int{0, 0, 1}},
		{"standalone without failure", []string{result}, []int{1}},
		{"result loses both IDs", []string{named, exact, result}, []int{0, 0}},
		{"result gains both IDs", []string{named, result, exact}, []int{0, 0}},
		{"result gains item ID", []string{bad, result, identified}, []int{0, 0}},
		{"independent result after failure", []string{bad, identified, fresh}, []int{0, 1}},
		{"unidentified call before failure", []string{success, fresh, success, fresh, bad, identified}, []int{1, 1, 0}},
		{"unidentified call with pending failure", []string{success, success, fresh, bad, result}, []int{1, 0}},
		{"distinct calls in order", []string{ok, bad, fresh, identified}, []int{1, 0}},
		{"repeated success call", []string{ok, ok, fresh, bad, identified}, []int{1, 0}},
		{"repeated failed call", []string{bad, bad, identified, ok, fresh}, []int{0, 1}},
		{"repeated successful pair", []string{ok, fresh, ok, fresh, bad, identified}, []int{1, 1, 0}},
		{"repeated failed pair", []string{bad, identified, bad, identified, ok, fresh}, []int{0, 0, 1}},
		{"call gains call ID", []string{bad, linked, exact, ok, fresh}, []int{0, 1}},
		{"call loses call ID", []string{linked, exact, bad, ok, fresh}, []int{0, 1}},
		{"output gains call ID", []string{named, identified, exact}, []int{0, 0}},
		{"output loses call ID", []string{named, exact, identified}, []int{0, 0}},
		{"only output has call ID", []string{bad, exact, identified, ok, fresh}, []int{0, 0, 1}},
		{"both gain call ID", []string{bad, identified, ok, fresh, linked, exact}, []int{0, 1, 0}},
		{"conflicting call IDs", []string{named, exact, conflict, other}, []int{0, 0, 0}},
		{"separate call and output IDs", []string{bad, linked, exact, sameID}, []int{0, 1}},
		{"unfinished copy last", []string{ok, exact, unfinished}, []int{0, 0}},
		{"unfinished copy first", []string{ok, unfinished, exact}, []int{0, 0}},
		{"anonymous duplicate while another call is pending", []string{failed, success, result, result, other}, []int{0, 0, 1}},
		{"fresh call with identical payload", []string{failed, result, success, result}, []int{0, 1}},
		{"early result must not steal a failure", []string{other, failed, result}, []int{0, 0}},
		{"same output ID", []string{failed, identified, repeated}, []int{0, 0}},
		{"duplicate before another result", []string{failed, success, identified, repeated, other}, []int{0, 0, 1}},
		{"result before call", []string{result, failed}, []int{0}},
		{"early duplicate", []string{identified, failed, repeated}, []int{0, 0}},
		{"result alone has ID", []string{other, failed}, []int{0}},
		{"call alone has ID", []string{result, named}, []int{0}},
		{"different call IDs", []string{other, named}, []int{1}},
		{"separate success", []string{identified, failed, success, repeated, other}, []int{0, 0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, err := ReadCompletedWithToolSearch(json.RawMessage("[" + strings.Join(tc.items, ",") + "]"))
			require.NoError(t, err)
			require.Len(t, items, len(tc.items))
			var got []int
			for i, item := range items {
				require.Equal(t, tc.items[i], string(item.Raw))
				if item.Type == ToolSearchOutput {
					got = append(got, len(item.Tools))
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}
