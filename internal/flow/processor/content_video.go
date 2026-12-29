//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/internal/videoref"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

type videoSources map[session.VideoReference]bool

func (s videoSources) add(msg model.Message) {
	videoref.Visit(msg, func(id session.VideoReference) { s[id] = true })
}

// Keep explicit user attachments in place. A tool can return a summarized
// asset after a read that still needs its earlier reference. The Responses
// adapter keeps the ID on the tool result and emits the reference only once.
func (s videoSources) prefix(refs []session.VideoReference, messages []model.Message) []model.Message {
	if len(refs) == 0 {
		return nil
	}
	userAttachments := make(videoSources)
	for _, msg := range messages {
		if msg.Role == model.RoleUser {
			userAttachments.add(msg)
		}
	}
	msg := model.Message{Role: model.RoleUser}
	for _, id := range refs {
		if s[id] || userAttachments[id] {
			continue
		}
		part := videoref.Part(id)
		if err := responseshistory.ValidateVideoReference(part.Video); err != nil {
			continue
		}
		s[id] = true
		msg.ContentParts = append(msg.ContentParts, part)
	}
	if len(msg.ContentParts) == 0 {
		return nil
	}
	return []model.Message{msg}
}

// Replay is decided after filtering, compaction and windowing. A new Runner
// user turn supersedes older reads, independently of the Done flag used to
// schedule the reader. Leave current calls and explicit Resume to validation.
func (h projectedHistory) withVideoHistory(
	req *model.Request, refs []session.VideoReference, superseded map[string]bool,
) projectedHistory {
	if len(refs) == 0 && len(superseded) == 0 {
		return h
	}
	sources := make(videoSources)
	if req != nil {
		for _, msg := range req.Messages {
			sources.add(msg)
		}
	}
	h.videoPrefix = sources.prefix(refs, h.messages)
	if len(superseded) == 0 || len(h.items) != len(h.messages) {
		return h
	}

	pairs := make(videoCalls)
	records := make(map[int]videoRecord)
	for i, msg := range h.messages {
		sources.add(msg)
		evt := &h.items[i].EffectiveEvent
		if !superseded[evt.ID] {
			continue
		}
		record := responseshistory.InspectVideo(msg.ProviderData)
		if record == nil {
			continue
		}
		actions := make(map[videoAction]*videoReplay)
		record.Visit(func(item responseshistory.Item) {
			key := videoKey(item)
			actions[key] = pairs.track(key, evt, msg.ProviderData.Model, item, sources)
		})
		records[i] = videoRecord{record, actions}
	}
	return h.filterVideoHistory(records)
}

// A result may belong to an earlier invocation with the same call ID.
type videoAction struct {
	execution, callType, callID string
}

func videoKey(item responseshistory.Item) videoAction {
	return videoAction{item.Execution, strings.TrimSuffix(item.Type, "_output"), item.CallID}
}

type videoCallKey struct {
	videoAction
	producer, source string
}

type videoReplay struct {
	referenced, complete bool
}

type videoCalls map[videoCallKey]*videoReplay
type videoRecord struct {
	native  *responseshistory.VideoRecord
	actions map[videoAction]*videoReplay
}

func (calls videoCalls) track(
	action videoAction, evt *event.Event, producer string,
	item responseshistory.Item, sources videoSources,
) *videoReplay {
	key := videoCallKey{videoAction: action, producer: producer}
	if item.IsVideoCall() {
		pair := &videoReplay{
			referenced: sources[session.VideoReference{AssetID: item.VideoID, FileID: item.FileID}],
			// The adapter handles missing media on hosted reads.
			complete: item.Execution == "server",
		}
		// Legacy unmarked results bind to the nearest preceding matching
		// call. New client results also have the precise response identity.
		calls[key] = pair
		key.source = ProviderActionSource(evt)
		calls[key] = pair
		return pair
	}
	if item.Execution == "client" {
		key.source, _, _ = event.GetExtension[string](evt, providerActionSourceExtension)
	}
	if pair := calls[key]; pair != nil {
		pair.complete = true
		return pair
	}
	// The window can start at an output whose call was trimmed.
	return &videoReplay{}
}

func (r videoRecord) filter() *model.ProviderData {
	return r.native.Filter(func(item responseshistory.Item) bool {
		pair := r.actions[videoKey(item)]
		return pair.referenced && pair.complete
	})
}

func (h projectedHistory) filterVideoHistory(records map[int]videoRecord) projectedHistory {
	if len(records) == 0 {
		return h
	}
	next := 0
	for i, msg := range h.messages {
		if r, ok := records[i]; ok {
			data := r.filter()
			if data == nil {
				continue
			}
			msg.ProviderData = data
			h.items[i].Message.ProviderData = data
		}
		h.messages[next] = msg
		h.items[next] = h.items[i]
		next++
	}
	h.messages = h.messages[:next]
	h.items = h.items[:next]
	return h
}
