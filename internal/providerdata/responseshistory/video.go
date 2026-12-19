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
)

// IsVideoCall reports whether the item requests metadata or an interval.
func (item Item) IsVideoCall() bool {
	return item.Type == VideoMetadataCall || item.Type == VideoReadCall
}

// IsVideoOutput reports whether the item answers a native video call.
func (item Item) IsVideoOutput() bool {
	return item.Type == VideoMetadataOutput || item.Type == VideoReadOutput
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
	// requires it. Infer it only for an unambiguous local reference.
	if item.Type == VideoReadCall && item.Execution == "" && item.VideoID != "" && item.FileID == "" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item.Raw, &fields); err != nil {
			return err
		}
		if _, explicit := fields["execution"]; !explicit {
			fields["execution"] = json.RawMessage(`"client"`)
			raw, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			item.Raw = raw
			item.Execution = "client"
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
		Output videoOutputKind `json:"output"`
	}
	if err := json.Unmarshal(item.Raw, &result); err != nil {
		return err
	}
	if result.Output == 0 {
		return fmt.Errorf("%s %q requires an output object or diagnostic", item.Type, item.CallID)
	}
	if item.Type == VideoMetadataOutput && item.Execution == "client" && result.Output != '{' {
		return fmt.Errorf("client %s requires a metadata object", item.Type)
	}
	return nil
}

// Avoid copying large encoded images just to check the output envelope.
type videoOutputKind byte

func (kind *videoOutputKind) UnmarshalJSON(data []byte) error {
	switch data[0] {
	case '{':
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
	*kind = videoOutputKind(data[0])
	return nil
}
