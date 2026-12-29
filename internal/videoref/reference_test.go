//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package videoref

import (
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestVisitVideoSources(t *testing.T) {
	user := model.NewUserMessage("v0")
	user.AddVideoAssetID("v1")
	user.AddVideoFileID("file-1")
	for _, v := range []*model.Video{nil, {URL: "a"}, {AssetID: "v2", Data: []byte("raw")}, {FileID: "file-2", AssetID: "v3"},
		{AssetID: " "}, {FileID: "invalid"}} {
		user.ContentParts = append(user.ContentParts, model.ContentPart{Type: model.ContentTypeVideo, Video: v})
	}
	user.ContentParts = append(user.ContentParts, model.ContentPart{Type: model.ContentTypeAudio, Video: &model.Video{AssetID: "other"}})
	sources := func(msg model.Message) []session.VideoReference {
		var ids []session.VideoReference
		Visit(msg, func(id session.VideoReference) { ids = append(ids, id) })
		return ids
	}
	asset := session.VideoReference{AssetID: "v1"}
	require.Equal(t, []session.VideoReference{asset, {FileID: "file-1"}}, sources(user))
	require.Equal(t, model.ContentPart{Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "v1"}}, Part(asset))
	user.Role = model.RoleAssistant
	require.Empty(t, sources(user))
	user.Role = model.RoleTool
	require.Equal(t, []session.VideoReference{asset}, sources(user))
	user.ProviderData = &model.ProviderData{}
	require.Empty(t, sources(user))
}
