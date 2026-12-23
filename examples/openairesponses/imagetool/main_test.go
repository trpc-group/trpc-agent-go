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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func TestRunSlidesImageWindow(t *testing.T) {
	const gif = "R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="
	data, err := base64.StdEncoding.DecodeString(gif)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "sample.gif")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, keep := range []int{-1, 0, 1} {
		t.Run(fmt.Sprintf("keep=%d", keep), func(t *testing.T) {
			checkWireWindow(t, path, "data:image/gif;base64,"+gif, keep)
		})
	}
}

func checkWireWindow(t *testing.T, path, imageURL string, keep int) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step := int(requests.Add(1))
		if step > 3 {
			http.Error(w, "unexpected additional model request", http.StatusBadRequest)
			return
		}
		var body struct {
			Input []struct {
				Type   string
				CallID string `json:"call_id"`
				Output json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		outputs := make(map[string]json.RawMessage)
		for _, item := range body.Input {
			if item.Type == "function_call_output" {
				if _, exists := outputs[item.CallID]; exists {
					t.Errorf("request %d: duplicate result for %s", step, item.CallID)
				}
				outputs[item.CallID] = item.Output
			}
		}
		if len(outputs) != step-1 {
			t.Errorf("request %d: got %d tool results, want %d", step, len(outputs), step-1)
		}
		for i := 1; i < step; i++ {
			id := fmt.Sprintf("call_%d", i)
			if keep < 0 || step-i <= keep {
				var parts []struct {
					Type, Text string
					ImageURL   string `json:"image_url"`
				}
				if err := json.Unmarshal(outputs[id], &parts); err != nil || len(parts) != 2 ||
					parts[0].Type != "input_text" || parts[0].Text != "Image sample." ||
					parts[1].Type != "input_image" || parts[1].ImageURL != imageURL {
					t.Errorf("request %d: %s lost its caption or image: %s", step, id, outputs[id])
				}
			} else {
				var text string
				if err := json.Unmarshal(outputs[id], &text); err != nil ||
					!strings.Contains(text, "Image sample.") || !strings.Contains(text, "omitted") {
					t.Errorf("request %d: %s should retain its caption and placeholder: %s", step, id, outputs[id])
				}
			}
		}

		// Two reads in separate steps expose when the first image leaves the window.
		w.Header().Set("Content-Type", "application/json")
		if step <= 2 {
			fmt.Fprintf(w, `{"id":"resp_%[1]d","status":"completed","output":[{
				"type":"function_call","id":"fc_%[1]d","status":"completed","call_id":"call_%[1]d",
				"name":"read_image","arguments":"{\"image_id\":\"sample\"}"}]}`, step)
		} else {
			io.WriteString(w, `{"id":"resp_done","status":"completed","output":[{
				"type":"message","role":"assistant","id":"msg_done","status":"completed",
				"content":[{"type":"output_text","text":"done"}]}]}`)
		}
	}))
	defer server.Close()
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "test")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := run(ctx, "example-model", path, "Read the image twice.", keep); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("got %d model requests, want 3", got)
	}
}
