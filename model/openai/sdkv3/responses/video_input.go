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
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// Report a client action from the first matching request so LLMAgent's
// tool guidance stays stable when the first result arrives. Configuring a
// reader alone must not change ordinary text conversations.
func (o options) builtinTools() builtinTools {
	if o.toolSearch.mode == toolSearchClient {
		return func(*model.Request) bool { return true }
	}
	if o.videoReader == nil {
		return nil
	}
	return func(req *model.Request) bool {
		if req == nil {
			return false
		}
		for _, msg := range req.Messages {
			if msg.ProviderData != nil || (msg.Role != model.RoleUser && msg.Role != model.RoleTool) {
				continue
			}
			for _, part := range msg.ContentParts {
				if part.Type == model.ContentTypeVideo && part.Video != nil && part.Video.AssetID != "" {
					return true
				}
			}
		}
		return false
	}
}

// VideoReadToolName identifies native client video results in tool messages.
const VideoReadToolName = "video_read"

type videoReference struct {
	Type      string `json:"type"`
	Execution string `json:"execution"`
	VideoID   string `json:"video_id,omitempty"`
	FileID    string `json:"file_id,omitempty"`
}

var hostedFileID = regexp.MustCompile(`^file[a-zA-Z0-9_-]*$`)

func videoPart(v *model.Video) (videoReference, error) {
	if v == nil {
		return videoReference{}, errors.New("video content part is empty")
	}
	if v.URL != "" || len(v.Data) != 0 || (v.AssetID == "") == (v.FileID == "") {
		return videoReference{}, errors.New("video requires exactly one of AssetID or FileID, without URL or Data")
	}
	ref := videoReference{Type: "input_video_reference", VideoID: v.AssetID, FileID: v.FileID}
	if v.FileID != "" {
		if len(v.FileID) > 64 || !hostedFileID.MatchString(v.FileID) {
			return videoReference{}, errors.New("invalid video FileID, expected a Files API ID up to 64 bytes")
		}
		ref.Execution = executionServer
	} else {
		if strings.TrimSpace(v.AssetID) == "" || len(v.AssetID) > 64 || !utf8.ValidString(v.AssetID) {
			return videoReference{}, errors.New("invalid video AssetID, expected 1 to 64 UTF-8 bytes")
		}
		ref.Execution = executionClient
	}
	return ref, nil
}

// videoSources is scoped to one request. An ID in tool text or in a model
// response never grants access to an asset.
type videoSources struct {
	execution string
	ids       map[string]bool
}

func (s *videoSources) add(part model.ContentPart, role model.Role) (bool, error) {
	ref, err := videoPart(part.Video)
	if err != nil {
		return false, err
	}
	if role == model.RoleTool && ref.Execution == executionServer {
		return false, errors.New("a video tool result requires a client AssetID")
	}
	if s.execution != "" && s.execution != ref.Execution {
		return false, errors.New("cannot mix client and server video references")
	}
	if s.ids == nil {
		s.execution = ref.Execution
		s.ids = make(map[string]bool)
	}
	id := firstNonEmpty(ref.VideoID, ref.FileID)
	fresh := !s.ids[id]
	s.ids[id] = true
	return fresh, nil
}

func (s *videoSources) collect(msg model.Message) error {
	if msg.ProviderData != nil || (msg.Role != model.RoleUser && msg.Role != model.RoleTool) {
		return nil
	}
	for _, part := range msg.ContentParts {
		if part.Type == model.ContentTypeVideo {
			if _, err := s.add(part, msg.Role); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectVideoSources(messages []model.Message) (*videoSources, error) {
	sources := &videoSources{}
	for i, msg := range messages {
		if err := sources.collect(msg); err != nil {
			return nil, fmt.Errorf("openai/responses: message %d: %w", i, err)
		}
	}
	return sources, nil
}

func (m *Model) checkClientVideo(ctx context.Context) error {
	if modelrequest.ToolsDisabled(ctx) {
		return errors.New("openai/responses: client video requested while tools are disabled")
	}
	r := reflect.ValueOf(m.videoReader)
	if !r.IsValid() || (r.Kind() == reflect.Pointer && r.IsNil()) {
		return errors.New("openai/responses: client video requires WithClientVideoRead with a non-nil reader")
	}
	if m.store {
		return errors.New("openai/responses: client video requires store=false for inline history replay")
	}
	return nil
}

func (m *Model) planVideo(ctx context.Context, plan *toolPlan, sources *videoSources) error {
	plan.videos = sources
	switch sources.execution {
	case "":
		return nil
	case executionClient:
		if err := m.checkClientVideo(ctx); err != nil {
			return err
		}
	case executionServer:
		if modelrequest.ToolsDisabled(ctx) {
			return errors.New("openai/responses: server video requested while tools are disabled")
		}
		for _, p := range plan.params {
			if p.OfToolSearch == nil || p.OfToolSearch.Execution == responses.ToolSearchToolExecutionClient {
				return errors.New("openai/responses: server video cannot be combined with tools requiring a client handoff")
			}
		}
	}
	plan.params = append(plan.params, param.Override[responses.ToolUnionParam](map[string]string{
		"type": VideoReadToolName, "execution": sources.execution,
	}))
	return nil
}

// In a mixed round, client actions are completed before ordinary functions.
// Restore the model's call order for video replay without changing session
// events or reordering unrelated batches.
func (t *callTracker) orderedVideoResults(batch []model.Message) []model.Message {
	if len(batch) < 2 {
		return batch
	}
	for _, msg := range batch {
		call := t.actions[msg.ToolID]
		if (call != nil && call.kind != outputTypeToolSearchCall) ||
			slices.ContainsFunc(msg.ContentParts, isVideoPart) {
			ordered := slices.Clone(batch)
			slices.SortStableFunc(ordered, func(a, b model.Message) int {
				return t.resultOrder(a.ToolID) - t.resultOrder(b.ToolID)
			})
			return ordered
		}
	}
	return batch
}

func (t *callTracker) resultOrder(id string) int {
	if a := t.actions[id]; a != nil {
		return a.order
	}
	return t.called[id]
}

func isVideoPart(p model.ContentPart) bool { return p.Type == model.ContentTypeVideo }

// splitToolVideos works on the request copy only. function_call_output
// cannot contain a video reference. Preserve the ordinary result and queue
// only explicit video parts for a separate media message after the batch.
func (s *videoSources) splitToolVideos(msg model.Message, attachments *model.Message) (model.Message, error) {
	if !slices.ContainsFunc(msg.ContentParts, isVideoPart) {
		return msg, nil
	}
	parts := make([]model.ContentPart, 0, len(msg.ContentParts))
	var ids []string
	for _, part := range msg.ContentParts {
		if part.Type != model.ContentTypeVideo {
			parts = append(parts, part)
			continue
		}
		fresh, err := s.add(part, model.RoleTool)
		if err != nil {
			return msg, err
		}
		ids = append(ids, part.Video.AssetID)
		if fresh {
			attachments.ContentParts = append(attachments.ContentParts, part)
		}
	}
	msg.ContentParts = parts
	if msg.Content == "" && len(parts) == 0 {
		// A video-only tool still needs an identifiable function output.
		b, _ := json.Marshal(map[string][]string{"video_ids": ids})
		msg.Content = string(b)
	}
	return msg, nil
}

func (m *Model) toolInputs(batch []model.Message, index int, calls *callTracker) (responses.ResponseInputParam, error) {
	var items responses.ResponseInputParam
	attachments := model.Message{Role: model.RoleUser}
	for i, msg := range calls.orderedVideoResults(batch) {
		if msg.ProviderData != nil {
			native, err := m.convertProviderDataMessage(msg, index+i, calls)
			if err != nil {
				return nil, err
			}
			items = append(items, native...)
			continue
		}
		callID := msg.ToolID
		if strings.TrimSpace(callID) == "" {
			return nil, fmt.Errorf("openai/responses: tool result at message %d has an empty call_id", index+i)
		}
		if _, ok := calls.called[callID]; !ok {
			return nil, fmt.Errorf("openai/responses: tool result %q has no preceding function call", callID)
		}
		if _, ok := calls.completed[callID]; ok {
			return nil, fmt.Errorf("openai/responses: duplicate tool result for call_id %q", callID)
		}
		msg, err := calls.sources.splitToolVideos(msg, &attachments)
		if err != nil {
			return nil, fmt.Errorf("openai/responses: tool result %q: %w", callID, err)
		}
		output, err := convertToolOutput(msg)
		if err != nil {
			return nil, fmt.Errorf("openai/responses: tool result %q: %w", callID, err)
		}
		items = append(items, responses.ResponseInputItemUnionParam{
			OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
				CallID: openai.String(callID), Output: output,
			},
		})
		calls.completed[callID] = struct{}{}
	}
	if len(attachments.ContentParts) == 0 {
		return items, nil
	}
	if len(calls.completed) != len(calls.called) {
		return nil, errors.New("openai/responses: incomplete function results before tool video attachments")
	}
	if err := calls.checkActionResults(true); err != nil {
		return nil, fmt.Errorf("openai/responses: %w", err)
	}
	item, _, err := messageInputItem(attachments)
	if err != nil {
		return nil, err
	}
	return append(items, item), nil
}
