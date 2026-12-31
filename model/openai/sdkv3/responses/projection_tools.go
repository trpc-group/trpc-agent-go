//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package responses

import (
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	itool "trpc.group/trpc-go/trpc-agent-go/internal/tool"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// AfterModel reconciliation has the originating request. Unlike history
// projection, it can check video references even when the request was empty.
func reconcileProjectedTools(request *model.Request, before, after *model.ProviderData, beforeCalls, afterCalls []model.ToolCall) error {
	var oldItems []nativeItem
	var err error
	if before != nil {
		oldItems, err = readOutputItems(before.Payload)
		if err != nil {
			return err
		}
	}
	newItems, err := readOutputItems(after.Payload)
	if err != nil {
		return err
	}
	if err := validateEditedVideoCalls(request, newItems); err != nil {
		return err
	}

	// Reuse the original projection for unchanged native identities. Rebuilding
	// a plan after a callback cannot safely rerun contextual deferral.
	previous := previousToolNames(oldItems, beforeCalls)
	replacements := make(map[string]string)
	for _, item := range newItems {
		if item.Type != outputTypeFunctionCall {
			continue
		}
		fn := wireFunction{namespace: item.Namespace, name: item.Name}
		var name string
		var mapped bool
		old, ok := previous.byCall[item.CallID]
		sameCall := ok && old.identity == fn
		// Preserve a malformed string returned by the model across unrelated
		// edits, but never let a callback introduce one into a native record.
		arguments, _ := item.FunctionArguments() // readCompleted checked the wire string.
		if (!sameCall || arguments != old.arguments) && !responseshistory.ValidArguments([]byte(arguments)) {
			return fmt.Errorf("function call %q after callback: arguments must be a JSON object", item.CallID)
		}
		if sameCall {
			name, mapped = old.name, true
		}
		if !mapped && !previous.conflicting[fn] {
			name, mapped = previous.byIdentity[fn]
		}
		if !mapped && fn.namespace != "" && fn.namespace == fn.name &&
			(previous.conflicting[fn] || ambiguousSelfNamespace(request, fn)) {
			return fmt.Errorf("function call %q in namespace %q is ambiguous after callback: use an empty namespace for a top-level function", fn.name, fn.namespace)
		}
		if mapped {
			replacements[item.CallID] = name
		}
	}
	for i, call := range afterCalls {
		if name, ok := replacements[call.ID]; ok {
			afterCalls[i].Function.Name = name
		}
	}
	return nil
}

type projectedCallName struct {
	identity  wireFunction
	name      string
	arguments string
}

type projectedNames struct {
	byCall      map[string]projectedCallName
	byIdentity  map[wireFunction]string
	conflicting map[wireFunction]bool
}

func previousToolNames(items []nativeItem, calls []model.ToolCall) projectedNames {
	names := projectedNames{make(map[string]projectedCallName), make(map[wireFunction]string), make(map[wireFunction]bool)}
	callNames := make(map[string]string, len(calls))
	for _, call := range calls {
		callNames[call.ID] = call.Function.Name
	}
	for _, item := range items {
		name, ok := callNames[item.CallID]
		if !ok || item.Type != outputTypeFunctionCall {
			continue
		}
		fn := wireFunction{namespace: item.Namespace, name: item.Name}
		arguments, _ := item.FunctionArguments()
		names.byCall[item.CallID] = projectedCallName{identity: fn, name: name, arguments: arguments}
		if prior, exists := names.byIdentity[fn]; exists && prior != name {
			names.conflicting[fn] = true
		}
		names.byIdentity[fn] = name
	}
	return names
}

// No request-time context is available here. If a new self-namespaced call can
// refer to both a standalone function and a ToolSet member, their exposure at
// the original model call cannot be reconstructed by invoking deferral again.
func ambiguousSelfNamespace(request *model.Request, fn wireFunction) bool {
	if request == nil {
		return false
	}
	var topKey, memberKey string
	var hasTop, hasMember bool
	for key, candidate := range request.Tools {
		decl := toolDeclaration(candidate)
		if decl == nil {
			continue
		}
		namespace, member, _, isMember := itool.ToolSetMember(candidate)
		if isMember {
			if namespace == fn.namespace && member == fn.name {
				memberKey, hasMember = key, true
			}
		} else if decl.Name == fn.name {
			topKey, hasTop = key, true
		}
	}
	history := scanToolSearchHistory(request.Messages)
	loadedTop := history.loaded[wireFunction{name: fn.name}]
	loadedMember := history.loaded[fn]
	if loadedTop && (hasMember || loadedMember) {
		return true
	}
	if loadedMember && hasTop {
		return true
	}
	return hasTop && hasMember && topKey != memberKey
}
