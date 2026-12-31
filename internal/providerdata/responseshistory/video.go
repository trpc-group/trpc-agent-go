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
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

var hostedFileID = regexp.MustCompile(`^file[a-zA-Z0-9_-]*$`)

// ValidateVideoReference validates a Responses video reference without retaining media.
func ValidateVideoReference(v *model.Video) error {
	if v == nil {
		return errors.New("video content part is empty")
	}
	if v.URL != "" || len(v.Data) != 0 || (v.AssetID == "") == (v.FileID == "") {
		return errors.New("video requires exactly one of AssetID or FileID, without URL or Data")
	}
	if v.FileID != "" {
		if len(v.FileID) > 64 || !hostedFileID.MatchString(v.FileID) {
			return errors.New("invalid video FileID, expected a Files API ID up to 64 bytes")
		}
	} else {
		if strings.TrimSpace(v.AssetID) == "" || len(v.AssetID) > 64 || !utf8.ValidString(v.AssetID) {
			return errors.New("invalid video AssetID, expected 1 to 64 UTF-8 bytes")
		}
	}
	return nil
}

// IsVideoCall reports whether the item requests metadata or an interval.
func (item Item) IsVideoCall() bool {
	return item.Type == VideoMetadataCall || item.Type == VideoReadCall
}

// IsVideoOutput reports whether the item answers a native video call.
func (item Item) IsVideoOutput() bool {
	return item.Type == VideoMetadataOutput || item.Type == VideoReadOutput
}

// VideoRecord indexes the calls and results of a native history record
// without copying its media. Keep the original data immutable during replay.
type VideoRecord struct {
	data    *model.ProviderData
	headers []videoHeader
}

type videoHeader struct{ item Item }

// InspectVideo returns nil for records without video dependencies. The
// adapter still validates the final request. A literal video type always
// contains "video_". Escaped JSON strings go through the normal decoder.
func InspectVideo(data *model.ProviderData) *VideoRecord {
	if data == nil || data.Protocol != Protocol ||
		(!bytes.Contains(data.Payload, []byte("video_")) && !bytes.Contains(data.Payload, []byte(`\u`))) {
		return nil
	}
	var headers []videoHeader
	if json.Unmarshal(data.Payload, &headers) != nil {
		return nil
	}
	for i := range headers {
		if headers[i].item.Type != "" {
			return &VideoRecord{data: data, headers: headers}
		}
	}
	return nil
}

// Visit visits only recognized video items, in replay order.
func (r *VideoRecord) Visit(visit func(Item)) {
	for i := range r.headers {
		if item := &r.headers[i].item; item.Type != "" {
			visit(*item)
		}
	}
}

func (v *videoHeader) UnmarshalJSON(raw []byte) error {
	var h struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Execution string `json:"execution"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return nil
	}
	item := Item{Type: h.Type, CallID: h.CallID, Execution: h.Execution}
	switch {
	case item.IsVideoCall():
		// Includes implicit execution on read calls.
		if call, err := ReadCompletedActionItem(raw); err == nil {
			call.Raw = nil
			v.item = call
		}
	case item.IsVideoOutput() && h.CallID != "" && (h.Execution == "client" || h.Execution == "server"):
		v.item = item
	}
	return nil
}

// Filter keeps opaque items intact. Only a partially retained record needs
// to be split. In particular, dropping a standalone client result must not
// allocate a second copy of its frames or audio.
func (r *VideoRecord) Filter(keep func(Item) bool) *model.ProviderData {
	var drop []int
	for i := range r.headers {
		if item := &r.headers[i].item; item.Type != "" && !keep(*item) {
			drop = append(drop, i)
		}
	}
	if len(drop) == 0 {
		return r.data
	}
	if len(drop) == len(r.headers) {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(r.data.Payload, &items) != nil || len(items) != len(r.headers) {
		return r.data
	}
	kept := items[:0]
	for i, raw := range items {
		if len(drop) > 0 && i == drop[0] {
			drop = drop[1:]
			continue
		}
		kept = append(kept, raw)
	}
	payload, err := json.Marshal(kept)
	if err != nil {
		return r.data
	}
	projected := *r.data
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
	result.Output.read = item.Type == VideoReadOutput
	result.Output.hosted = item.Execution == "server"
	if err := json.Unmarshal(item.Raw, &result); err != nil {
		return err
	}
	item.InlineMediaBytes = result.Output.inlineBytes
	if result.Output.read && result.Output.hosted {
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
	hosted      bool
	read        bool
	inlineBytes int64
	kind        byte
}

func (out *videoOutput) UnmarshalJSON(data []byte) error {
	switch data[0] {
	case '{':
		if out.read {
			available, size, err := readMedia(data)
			out.inlineBytes = size
			// A hosted response may intentionally omit media on replay.
			// Keep the existing client output validation independent of
			// inspecting the optional media fields for byte accounting.
			if out.hosted && !available {
				return err
			}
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
func readMedia(data []byte) (bool, int64, error) {
	var media struct {
		Frames []struct {
			ImageURL mediaURL `json:"image_url"`
		} `json:"frames"`
		Audio *struct {
			AudioURL mediaURL `json:"audio_url"`
		} `json:"audio"`
	}
	if err := json.Unmarshal(data, &media); err != nil {
		return false, 0, err
	}
	var size int64
	available := len(media.Frames) > 0 || media.Audio != nil
	for _, frame := range media.Frames {
		available = available && frame.ImageURL.present
		size += frame.ImageURL.inlineBytes
	}
	if media.Audio != nil {
		available = available && media.Audio.AudioURL.present
		size += media.Audio.AudioURL.inlineBytes
	}
	return available, size, nil
}

// Inspect native URLs in place. Only escaped JSON strings need decoding.
type mediaURL struct {
	present     bool
	inlineBytes int64
}

func (u *mediaURL) UnmarshalJSON(data []byte) error {
	*u = mediaURL{present: len(data) > 2 && data[0] == '"'}
	if !u.present {
		return nil
	}
	raw := data[1 : len(data)-1]
	if bytes.IndexByte(raw, '\\') >= 0 {
		var url string
		if err := json.Unmarshal(data, &url); err != nil {
			return err
		}
		if len(url) >= 5 && strings.EqualFold(url[:5], "data:") {
			u.inlineBytes = int64(len(url))
		}
	} else if len(raw) >= 5 && bytes.EqualFold(raw[:5], []byte("data:")) {
		u.inlineBytes = int64(len(raw))
	}
	return nil
}
