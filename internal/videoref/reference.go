//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package videoref identifies the lightweight video sources that can be
// carried through history projection, compaction and summarization.
package videoref

import (
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// Source matches a stored reference to a particular request projection.
// The event ID exists only for this comparison and is never persisted.
type Source struct {
	EventID   string
	Reference session.VideoReference
}

// Visit reports only structured sources. Text and native calls or results
// cannot introduce a video. Only users can attach provider-hosted files.
func Visit(msg model.Message, visit func(session.VideoReference)) {
	if msg.ProviderData != nil || (msg.Role != model.RoleUser && msg.Role != model.RoleTool) {
		return
	}
	for _, part := range msg.ContentParts {
		if part.Type != model.ContentTypeVideo {
			continue
		}
		v := part.Video
		if responseshistory.ValidateVideoReference(v) == nil && (msg.Role == model.RoleUser || v.AssetID != "") {
			visit(session.VideoReference{AssetID: v.AssetID, FileID: v.FileID})
		}
	}
}

// Part reconstructs only the selector, independent of the original attachment.
func Part(id session.VideoReference) model.ContentPart {
	return model.ContentPart{
		Type:  model.ContentTypeVideo,
		Video: &model.Video{AssetID: id.AssetID, FileID: id.FileID},
	}
}
