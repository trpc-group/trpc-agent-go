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
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// IsVideoCall reports whether the item requests metadata or an interval.
func (item Item) IsVideoCall() bool {
	return item.Type == VideoMetadataCall || item.Type == VideoReadCall
}

// IsVideoOutput reports whether the item answers a native video call.
func (item Item) IsVideoOutput() bool {
	return item.Type == VideoMetadataOutput || item.Type == VideoReadOutput
}

// WithoutUnansweredVideoCalls projects an already validated, superseded
// assistant record for replay. A nil result means no items remain. Keep the
// original JSON of every other item, including unknown provider extensions.
func WithoutUnansweredVideoCalls(data *model.ProviderData, answered func(string) bool) *model.ProviderData {
	var items []json.RawMessage
	if data == nil || data.Protocol != Protocol || json.Unmarshal(data.Payload, &items) != nil {
		return data
	}
	kept := items[:0]
	for _, raw := range items {
		item, err := ReadCompletedActionItem(raw)
		if err == nil && item.IsVideoCall() && item.Execution == "client" && !answered(item.CallID) {
			continue
		}
		kept = append(kept, raw)
	}
	if len(kept) == len(items) {
		return data
	}
	if len(kept) == 0 {
		return nil
	}
	payload, err := json.Marshal(kept)
	if err != nil {
		return data
	}
	projected := *data
	projected.Payload = payload
	return &projected
}

func (item *Item) validateVideo() error {
	if strings.TrimSpace(item.CallID) == "" {
		return fmt.Errorf("%s has an empty call_id", item.Type)
	}
	if item.Status != "completed" && (item.Type == VideoReadCall || item.Type == VideoReadOutput || item.Status != "") {
		return fmt.Errorf("%s item %q has status %q, want completed", item.Type, item.ID, item.Status)
	}
	if item.IsVideoOutput() {
		return item.validateVideoOutput()
	}
	return item.validateVideoCall()
}

func (item *Item) validateVideoCall() error {
	if strings.TrimSpace(item.ID) == "" {
		return fmt.Errorf("%s has an empty id", item.Type)
	}
	// Decode the reference only for video calls. A field with the same
	// name on an unrelated native item remains opaque.
	var ref struct {
		VideoID string `json:"video_id"`
		FileID  string `json:"file_id"`
	}
	if err := json.Unmarshal(item.Raw, &ref); err != nil {
		return err
	}
	item.VideoID, item.FileID = ref.VideoID, ref.FileID
	// VideoReadCall may omit execution in a response. Its input counterpart
	// requires it. Infer it only from a single unambiguous reference.
	hasVideo, hasFile := item.VideoID != "", item.FileID != ""
	if item.Type == VideoReadCall && item.Execution == "" && hasVideo != hasFile {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item.Raw, &fields); err != nil {
			return err
		}
		if _, explicit := fields["execution"]; !explicit {
			item.Execution = "client"
			if hasFile {
				item.Execution = "server"
			}
			fields["execution"] = json.RawMessage(`"` + item.Execution + `"`)
			raw, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			item.Raw = raw
		}
	}
	switch item.Execution {
	case "client":
		if strings.TrimSpace(item.VideoID) == "" || item.FileID != "" {
			return fmt.Errorf("client %s requires only video_id", item.Type)
		}
	case "server":
		if strings.TrimSpace(item.FileID) == "" || item.VideoID != "" {
			return fmt.Errorf("server %s requires only file_id", item.Type)
		}
	default:
		return fmt.Errorf("%s has unsupported execution %q", item.Type, item.Execution)
	}
	return nil
}

func (item *Item) validateVideoOutput() error {
	if item.Execution != "client" && item.Execution != "server" {
		return fmt.Errorf("%s has unsupported execution %q", item.Type, item.Execution)
	}
	var result struct {
		Output videoOutput `json:"output"`
	}
	result.Output.hostedRead = item.Type == VideoReadOutput && item.Execution == "server"
	if err := json.Unmarshal(item.Raw, &result); err != nil {
		return err
	}
	if result.Output.hostedRead {
		item.MissingVideoMedia = result.Output.kind == 0
		return nil
	}
	if result.Output.kind == 0 {
		return fmt.Errorf("%s %q requires an output object or diagnostic", item.Type, item.CallID)
	}
	if item.Type == VideoMetadataOutput && item.Execution == "client" && result.Output.kind != '{' {
		return fmt.Errorf("client %s requires a metadata object", item.Type)
	}
	return nil
}

type videoOutput struct {
	hostedRead bool
	kind       byte
}

func (out *videoOutput) UnmarshalJSON(data []byte) error {
	switch data[0] {
	case '{':
		if out.hostedRead {
			available, err := hasHostedMedia(data)
			if available {
				out.kind = '{'
			}
			return err
		}
		if len(bytes.TrimSpace(data[1:len(data)-1])) == 0 {
			return fmt.Errorf("empty video output object")
		}
	case '"':
		var d string
		if err := json.Unmarshal(data, &d); err != nil {
			return err
		}
		if strings.TrimSpace(d) == "" || utf8.RuneCountInString(d) > 2000 {
			return fmt.Errorf("invalid video diagnostic")
		}
	default:
		return fmt.Errorf("expected video output object or diagnostic")
	}
	out.kind = data[0]
	return nil
}

// Hosted responses can include timestamps without the media URLs required
// on input. Never synthesize a result or replay only part of a read.
func hasHostedMedia(data []byte) (bool, error) {
	var media struct {
		Frames []struct {
			ImageURL mediaURLPresent `json:"image_url"`
		} `json:"frames"`
		Audio *struct {
			AudioURL mediaURLPresent `json:"audio_url"`
		} `json:"audio"`
	}
	if err := json.Unmarshal(data, &media); err != nil {
		return false, err
	}
	for _, frame := range media.Frames {
		if !frame.ImageURL {
			return false, nil
		}
	}
	if media.Audio != nil {
		return bool(media.Audio.AudioURL), nil
	}
	return len(media.Frames) > 0, nil
}

// Check presence without copying potentially large base64 strings.
type mediaURLPresent bool

func (present *mediaURLPresent) UnmarshalJSON(data []byte) error {
	*present = len(data) > 2 && data[0] == '"'
	return nil
}
