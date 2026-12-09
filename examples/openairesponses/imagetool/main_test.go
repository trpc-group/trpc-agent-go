//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestRecentImageView(t *testing.T) {
	old := model.NewToolMessage("old", readImageName, "description")
	old.AddImageURL("https://example.com/a.png", "auto")
	caption := "caption between images"
	old.ContentParts = append(old.ContentParts, model.ContentPart{Type: model.ContentTypeText, Text: &caption})
	old.AddImageURL("https://example.com/b.png", "auto")
	other := model.NewToolMessage("other", "diagram", "")
	other.AddImageURL("https://example.com/diagram.png", "auto")
	user := model.NewUserMessage("What changed?")
	user.AddImageURL("https://example.com/user.png", "auto")
	native := model.NewToolMessage("native", readImageName, "")
	native.ProviderData = &model.ProviderData{Protocol: "openai.responses", Model: "demo", Payload: json.RawMessage("[]")}
	native.AddImageURL("https://example.com/projection.png", "auto")
	last := model.NewToolMessage("last", readImageName, "")
	last.AddImageData([]byte("latest"), "auto", "png")
	history := []model.Message{old, other, user, native, last}
	original, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		keep int
		want []bool
	}{
		{-1, []bool{true, true, true}},
		{0, []bool{false, false, false}},
		{1, []bool{false, false, true}},
		{2, []bool{false, true, true}},
		{5, []bool{true, true, true}},
	} {
		got := recentImageView(history, tc.keep)
		if got[0].ToolID != "old" || got[0].Content != "description" || got[4].ToolID != "last" ||
			!reflect.DeepEqual(got[0].ContentParts[1], old.ContentParts[1]) ||
			!reflect.DeepEqual(got[1:4], history[1:4]) {
			t.Fatalf("keep=%d: changed the tool pairing, caption, or an unrelated message", tc.keep)
		}
		before := []model.ContentPart{old.ContentParts[0], old.ContentParts[2], last.ContentParts[0]}
		after := []model.ContentPart{got[0].ContentParts[0], got[0].ContentParts[2], got[4].ContentParts[0]}
		for i, p := range after {
			if tc.want[i] {
				if !reflect.DeepEqual(p, before[i]) {
					t.Fatalf("keep=%d: modified retained image %d", tc.keep, i)
				}
			} else if p.Type != model.ContentTypeText || p.Text == nil || *p.Text == "" || p.Image != nil {
				t.Fatalf("keep=%d: expected a text placeholder for image %d", tc.keep, i)
			}
		}
		if again := recentImageView(got, tc.keep); !reflect.DeepEqual(again, got) {
			t.Fatalf("keep=%d: applying the same policy twice changed the request", tc.keep)
		}
	}
	current, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != string(original) {
		t.Fatal("the request view changed the original tool history")
	}
}
