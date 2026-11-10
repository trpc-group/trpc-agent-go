//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package providerdata

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

type infoModel struct {
	info model.Info
}

func (m infoModel) GenerateContent(context.Context, *model.Request) (<-chan *model.Response, error) {
	return nil, nil
}

func (m infoModel) Info() model.Info {
	return m.info
}

var nativeInfo = model.Info{Name: "native-model", ProviderDataProtocol: "test.native"}

func nativeMessage(t *testing.T) model.Message {
	t.Helper()
	msg := model.NewAssistantMessage("answer")
	msg.ProviderData = &model.ProviderData{
		Protocol: nativeInfo.ProviderDataProtocol,
		Model:    nativeInfo.Name,
		Payload:  json.RawMessage(`[{"type":"reasoning","id":"rs_1"}]`),
	}
	return msg
}

func TestCandidateInfo(t *testing.T) {
	legacyA := infoModel{info: model.Info{Name: "chat-a"}}
	legacyB := infoModel{info: model.Info{Name: "chat-b"}}

	info, err := CandidateInfo([]model.Model{legacyA, legacyB})
	require.NoError(t, err, "heterogeneous legacy candidates remain supported")
	require.Equal(t, legacyA.info, info)

	info, err = CandidateInfo([]model.Model{infoModel{info: nativeInfo}, infoModel{info: nativeInfo}})
	require.NoError(t, err)
	require.Equal(t, nativeInfo, info)

	_, err = CandidateInfo(nil)
	require.Error(t, err)
	for name, candidates := range map[string][]model.Model{
		"native then legacy": {infoModel{info: nativeInfo}, legacyA},
		"legacy then native": {legacyA, infoModel{info: nativeInfo}},
		"another model name": {
			infoModel{info: nativeInfo},
			infoModel{info: model.Info{Name: "other", ProviderDataProtocol: nativeInfo.ProviderDataProtocol}},
		},
		"another protocol": {
			infoModel{info: nativeInfo},
			infoModel{info: model.Info{Name: nativeInfo.Name, ProviderDataProtocol: "other"}},
		},
	} {
		_, err := CandidateInfo(candidates)
		require.Error(t, err, name)
	}
}

func TestValidateMessages(t *testing.T) {
	legacy := []model.Message{model.NewUserMessage("q"), model.NewAssistantMessage("a")}
	require.False(t, MessagesHaveData(legacy))
	require.NoError(t, ValidateMessages(legacy, model.Info{Name: "legacy"}),
		"legacy histories never fail validation")

	native := append(append([]model.Message(nil), legacy...), nativeMessage(t))
	require.True(t, MessagesHaveData(native))
	require.NoError(t, ValidateMessages(native, nativeInfo))
	require.ErrorContains(t, ValidateMessages(native, model.Info{Name: nativeInfo.Name}),
		"provider data message 2")
	require.Error(t, ValidateMessages(native, model.Info{
		Name:                 "other-model",
		ProviderDataProtocol: nativeInfo.ProviderDataProtocol,
	}))

	native[2].Content = "edited"
	require.NoError(t, ValidateMessages(native, nativeInfo))
	native[2].Role = model.RoleUser
	require.ErrorContains(t, ValidateMessages(native, nativeInfo), "assistant message")
	native[2].Role = model.RoleTool
	require.ErrorContains(t, ValidateMessages(native, nativeInfo), "requires a tool id",
		"a native tool record must name the action it answers")
	native[2].ToolID = "call-1"
	require.NoError(t, ValidateMessages(native, nativeInfo))
	native[2].ToolID = ""
	native[2].Role = model.RoleAssistant
	native[2].ProviderData.Payload = json.RawMessage(`{`)
	require.ErrorContains(t, ValidateMessages(native, nativeInfo), "valid JSON object or array")
}

type historyConsumer struct{ infoModel }

func (historyConsumer) SupportsProviderHistory(protocol string) bool {
	return protocol == nativeInfo.ProviderDataProtocol
}

func TestHistoryCompatibilityIsIndependentOfProducerValidation(t *testing.T) {
	message := nativeMessage(t)
	target := historyConsumer{infoModel{info: model.Info{Name: "another-model"}}}
	require.NoError(t, ValidateHistory([]model.Message{message}, target))
	require.ErrorContains(t, ValidateMessage(message, target.Info()), "belongs to protocol")
	require.True(t, CandidatesSupportHistory([]model.Model{target, target}, nativeInfo.ProviderDataProtocol))
	require.False(t, CandidatesSupportHistory([]model.Model{target, target.infoModel}, nativeInfo.ProviderDataProtocol))
	require.False(t, CandidatesSupportHistory([]model.Model{target}, "another-protocol"))

	message.ProviderData.Payload = json.RawMessage("null")
	require.ErrorContains(t, ValidateHistory([]model.Message{message}, target), "valid JSON object or array")
}

func TestValidateHistoryAcceptsCompletedToolActionFromAnotherProducer(t *testing.T) {
	target := historyConsumer{infoModel{info: model.Info{Name: "model-b", ProviderDataProtocol: nativeInfo.ProviderDataProtocol}}}
	result := model.NewToolMessage("search-1", "", "")
	result.ProviderData = &model.ProviderData{Protocol: nativeInfo.ProviderDataProtocol, Model: nativeInfo.Name,
		Payload: json.RawMessage(`[{"type":"tool_search_output","call_id":"search-1","tools":[]}]`)}
	require.NoError(t, ValidateHistory([]model.Message{result}, target))
	require.ErrorContains(t, ValidateMessage(result, target.Info()), "belongs to protocol")
	result.ToolID = ""
	require.ErrorContains(t, ValidateHistory([]model.Message{result}, target), "requires a tool id")
	result.Role = model.RoleUser
	require.ErrorContains(t, ValidateHistory([]model.Message{result}, target), "only valid on assistant")
}

func TestValidateHistoryRequiresProducerForUndeclaredProtocols(t *testing.T) {
	message := nativeMessage(t)
	legacy := model.NewUserMessage("ordinary message")
	consumer := historyConsumer{infoModel{info: nativeInfo}}
	require.NoError(t, ValidateHistory([]model.Message{legacy, message}, consumer))

	// An adapter that does not declare this protocol can still use history
	// from its own producer identity. A different producer remains rejected.
	message.ProviderData.Protocol = "other"
	otherInfo := model.Info{Name: message.ProviderData.Model, ProviderDataProtocol: "other"}
	otherConsumer := historyConsumer{infoModel{info: otherInfo}}
	require.NoError(t, ValidateHistory([]model.Message{legacy, message}, otherConsumer))
	message.ProviderData.Model = "different-model"
	require.ErrorContains(t, ValidateHistory([]model.Message{legacy, message}, otherConsumer),
		"provider data message 1: provider data belongs to protocol")

	// Models without the optional interface keep the exact producer check.
	plain := infoModel{info: otherInfo}
	require.ErrorContains(t, ValidateHistory([]model.Message{legacy, message}, plain),
		"provider data message 1: provider data belongs to protocol")
	message.ProviderData.Model = otherInfo.Name
	require.NoError(t, ValidateHistory([]model.Message{legacy, message}, plain))
	message.Role = model.RoleUser
	require.ErrorContains(t, ValidateHistory([]model.Message{legacy, message}, plain),
		"provider data is only valid on assistant messages")
	require.False(t, CandidatesSupportHistory(nil, "other"))
}

func TestDegradeMessagesFor(t *testing.T) {
	legacy := []model.Message{model.NewUserMessage("q"), model.NewAssistantMessage("a")}
	kept, degraded := DegradeMessagesFor(legacy, model.Info{Name: "legacy"})
	require.Zero(t, degraded, "legacy histories never degrade")
	require.Equal(t, legacy, kept)

	matching := nativeMessage(t)
	matching.ReasoningContent = "chain"
	out, degraded := DegradeMessagesFor(
		[]model.Message{model.NewUserMessage("q"), matching},
		nativeInfo,
	)
	require.Zero(t, degraded, "matching records replay natively")
	require.NotNil(t, out[1].ProviderData)
	require.Equal(t, "chain", out[1].ReasoningContent)

	foreign := nativeMessage(t)
	foreign.Content = "summary"
	foreign.ReasoningContent = "chain"
	foreign.ReasoningSignature = "sig"
	foreign.ToolCalls = []model.ToolCall{{ID: "call_1"}}
	source := []model.Message{model.NewUserMessage("q"), foreign}
	out, degraded = DegradeMessagesFor(source, model.Info{Name: "other-model"})
	require.Equal(t, 1, degraded)
	require.Nil(t, out[1].ProviderData, "foreign record degrades to ordinary history")
	require.Empty(t, out[1].ReasoningContent)
	require.Empty(t, out[1].ReasoningSignature)
	require.Equal(t, "summary", out[1].Content, "projected text survives")
	require.Len(t, out[1].ToolCalls, 1, "projected tool calls survive")
	require.NotNil(t, source[1].ProviderData, "input slice is never mutated")
	require.Equal(t, "chain", source[1].ReasoningContent)

	corrupt := nativeMessage(t)
	corrupt.ProviderData.Payload = json.RawMessage(`{`)
	out, degraded = DegradeMessagesFor([]model.Message{corrupt}, nativeInfo)
	require.Equal(t, 1, degraded, "corrupt records degrade instead of failing the call")
	require.Nil(t, out[0].ProviderData)

	misroled := model.NewUserMessage("q")
	misroled.ProviderData = &model.ProviderData{
		Protocol: nativeInfo.ProviderDataProtocol,
		Model:    nativeInfo.Name,
		Payload:  json.RawMessage(`[]`),
	}
	out, degraded = DegradeMessagesFor([]model.Message{misroled}, nativeInfo)
	require.Equal(t, 1, degraded, "records off assistant messages degrade")
	require.Nil(t, out[0].ProviderData)

	shared := []model.Message{nativeMessage(t), nativeMessage(t)}
	out, degraded = DegradeMessagesFor(shared, model.Info{Name: "other-model"})
	require.Equal(t, 2, degraded)
	require.Nil(t, out[0].ProviderData)
	require.Nil(t, out[1].ProviderData)
	require.NotNil(t, shared[0].ProviderData, "shared state stays intact")
}

func TestDegradeHistory(t *testing.T) {
	message := nativeMessage(t)
	message.ReasoningContent = "chain"
	out, degraded := DegradeHistory([]model.Message{message}, nil)
	require.Zero(t, degraded)
	require.NotNil(t, out[0].ProviderData)

	consumer := historyConsumer{infoModel{info: model.Info{Name: "another-model"}}}
	out, degraded = DegradeHistory([]model.Message{message}, consumer)
	require.Zero(t, degraded, "ProviderHistoryConsumer keeps supported protocol records")
	require.NotNil(t, out[0].ProviderData)
	require.Equal(t, "chain", out[0].ReasoningContent)

	undeclared := nativeMessage(t)
	undeclared.ProviderData.Protocol = "other.protocol"
	undeclared.ReasoningContent = "chain"
	out, degraded = DegradeHistory([]model.Message{undeclared}, consumer)
	require.Equal(t, 1, degraded, "undeclared protocol from another producer degrades")
	require.Nil(t, out[0].ProviderData)
	require.Empty(t, out[0].ReasoningContent)

	plain := infoModel{info: model.Info{Name: "plain-model"}}
	out, degraded = DegradeHistory([]model.Message{message}, plain)
	require.Equal(t, 1, degraded, "non-consumer model degrades foreign records")
	require.Nil(t, out[0].ProviderData)

	actionReq := model.NewAssistantMessage("")
	actionReq.ProviderData = &model.ProviderData{
		Protocol: nativeInfo.ProviderDataProtocol,
		Model:    nativeInfo.Name,
		Payload:  json.RawMessage(`[{"type":"tool_search_call","call_id":"search-1"},{"type":"tool_search_call","call_id":"search-2"}]`),
	}
	actionRes := model.NewToolMessage("search-1", "tool_search", "non-empty action summary")
	actionRes.ProviderData = &model.ProviderData{
		Protocol: nativeInfo.ProviderDataProtocol,
		Model:    nativeInfo.Name,
		Payload:  json.RawMessage(`[{"type":"tool_search_output","call_id":"search-1","tools":[]}]`),
	}
	plainActionRes := model.NewToolMessage("search-2", "tool_search", "plain paired result")
	ordinaryCall := nativeMessage(t)
	ordinaryCall.Content = ""
	ordinaryCall.ToolCalls = []model.ToolCall{{ID: "call-1"}}
	ordinaryCall.ProviderData = &model.ProviderData{
		Protocol: nativeInfo.ProviderDataProtocol,
		Model:    nativeInfo.Name,
		Payload:  json.RawMessage(`[{"type":"tool_search_call","call_id":"search-3"},{"type":"function_call","call_id":"call-1"}]`),
	}
	mixedActionRes := model.NewToolMessage("search-3", "tool_search", "mixed action result")
	ordinaryRes := model.NewToolMessage("call-1", "lookup", "120")
	withActions := []model.Message{
		model.NewUserMessage("find tool"),
		actionReq,
		actionRes,
		plainActionRes,
		ordinaryCall,
		mixedActionRes,
		ordinaryRes,
		message,
	}
	out, degraded = DegradeHistory(withActions, plain)
	require.Equal(t, 4, degraded)
	require.Len(t, out, 4, "dropped action turns and their paired results are omitted while ordinary tool pairs survive")
	require.Equal(t, model.RoleUser, out[0].Role)
	require.Equal(t, model.RoleAssistant, out[1].Role)
	require.Len(t, out[1].ToolCalls, 1)
	require.Equal(t, "call-1", out[1].ToolCalls[0].ID)
	require.Equal(t, model.RoleTool, out[2].Role)
	require.Equal(t, "call-1", out[2].ToolID)
	require.Equal(t, "120", out[2].Content)
	require.Equal(t, "answer", out[3].Content)
	require.Nil(t, out[3].ProviderData)
}

func TestValidateResponse(t *testing.T) {
	require.False(t, ResponseHasData(nil))
	require.NoError(t, ValidateResponse(nil, nativeInfo))

	legacy := &model.Response{Choices: []model.Choice{{Message: model.NewAssistantMessage("a")}}}
	require.False(t, ResponseHasData(legacy))
	require.NoError(t, ValidateResponse(legacy, model.Info{Name: "legacy"}))

	response := &model.Response{Choices: []model.Choice{
		{Message: model.NewAssistantMessage("legacy choice")},
		{Message: nativeMessage(t)},
	}}
	require.True(t, ResponseHasData(response))
	require.NoError(t, ValidateResponse(response, nativeInfo))
	require.ErrorContains(t, ValidateResponse(response, model.Info{Name: "legacy"}),
		"invalid model response")

	response.Choices[1].Message.ToolCalls = []model.ToolCall{{ID: "call_injected"}}
	require.NoError(t, ValidateResponse(response, nativeInfo),
		"ToolCalls is the current execution projection")

	delta := &model.Response{Choices: []model.Choice{{Delta: nativeMessage(t)}}}
	require.True(t, ResponseHasData(delta))
	require.NoError(t, ValidateResponse(delta, nativeInfo))
	delta.Choices[0].Delta.Content = "edited"
	require.NoError(t, ValidateResponse(delta, nativeInfo))
}
