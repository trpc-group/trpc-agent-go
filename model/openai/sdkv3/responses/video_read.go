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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
)

type frameParams struct {
	FPS  float64 `json:"fps"`
	Size *struct {
		Width  uint32 `json:"width"`
		Height uint32 `json:"height"`
	} `json:"size"`
	Crop *struct {
		X      *uint32 `json:"x"`
		Y      *uint32 `json:"y"`
		Width  uint32  `json:"width"`
		Height uint32  `json:"height"`
	} `json:"crop"`
}

var errMissingReadParams = errors.New("missing video read parameters")

func (p *frameParams) options() (*video.FrameOptions, error) {
	if p == nil {
		return nil, errMissingReadParams
	}
	if p.FPS <= 0 {
		return nil, errors.New("frames require a positive fps")
	}
	opts := &video.FrameOptions{FPS: p.FPS}
	if c := p.Crop; c != nil {
		if c.X == nil || c.Y == nil || c.Width == 0 || c.Height == 0 ||
			uint64(*c.X)+uint64(c.Width) > math.MaxInt || uint64(*c.Y)+uint64(c.Height) > math.MaxInt {
			return nil, errors.New("invalid video frame crop")
		}
		x, y := int(*c.X), int(*c.Y)
		r := image.Rect(x, y, x+int(c.Width), y+int(c.Height))
		opts.Crop = &r
	}
	if s := p.Size; s != nil {
		if s.Width == 0 || s.Height == 0 || uint64(s.Width) > math.MaxInt || uint64(s.Height) > math.MaxInt {
			return nil, errors.New("invalid video frame size")
		}
		size := image.Pt(int(s.Width), int(s.Height))
		opts.Size = &size
	}
	return opts, nil
}

func parseVideoRead(call nativeItem) (video.ReadRequest, error) {
	var raw struct {
		Start       *float64     `json:"start_seconds"`
		End         *float64     `json:"end_seconds"`
		Modalities  []string     `json:"modalities"`
		Frames      *frameParams `json:"frames"`
		Compression *float64     `json:"compression"`
	}
	var req video.ReadRequest
	if err := json.Unmarshal(call.Raw, &raw); err != nil {
		return req, fmt.Errorf("decode video read: %w", err)
	}
	if raw.Start == nil || raw.End == nil || len(raw.Modalities) == 0 {
		return req, errMissingReadParams
	}
	if *raw.Start < 0 || *raw.End <= *raw.Start ||
		*raw.End >= float64(math.MaxInt64)/float64(time.Second) {
		return req, errors.New("invalid video read interval")
	}
	req.Start = time.Duration(math.Round(*raw.Start * float64(time.Second)))
	req.End = time.Duration(math.Round(*raw.End * float64(time.Second)))
	if req.Start >= req.End {
		return req, errors.New("empty video read interval")
	}
	if c := raw.Compression; c != nil && (*c < 0 || *c > 1) {
		return req, errors.New("invalid video compression")
	}
	var frames bool
	for _, modality := range raw.Modalities {
		switch {
		case modality == "frames" && !frames:
			frames = true
		case modality == "audio" && !req.Audio:
			req.Audio = true
		default:
			return req, errors.New("invalid or duplicate video read modality")
		}
	}
	if frames {
		var err error
		req.Frames, err = raw.Frames.options()
		if err != nil {
			return req, err
		}
	}
	return req, nil
}

type videoMetadata struct {
	Duration  float64 `json:"duration_seconds"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	SourceFPS float64 `json:"source_fps"`
	HasAudio  bool    `json:"has_audio"`
}

const maxInlineMediaBytes = 512 << 20

type videoFrame struct {
	Timestamp float64 `json:"timestamp_seconds"`
	ImageURL  string  `json:"image_url"`
}

type videoAudio struct {
	Start    float64 `json:"start_seconds"`
	AudioURL string  `json:"audio_url"`
}

type videoMedia struct {
	Frames []videoFrame `json:"frames,omitempty"`
	Audio  *videoAudio  `json:"audio,omitempty"`
}

type videoResult struct {
	Type      string `json:"type"`
	Execution string `json:"execution"`
	CallID    string `json:"call_id"`
	Status    string `json:"status,omitempty"`
	Output    any    `json:"output"`
}

func (m *Model) completeVideo(ctx context.Context, call nativeItem, req video.ReadRequest) (model.Message, error) {
	result := videoResult{Type: actionOutputType(call.Type), Execution: executionClient, CallID: call.CallID}
	summary := "Video metadata returned"
	if call.Type == responseshistory.VideoMetadataCall {
		meta, err := m.videoReader.Metadata(ctx, call.VideoID)
		if err != nil {
			return model.Message{}, err
		}
		if meta.Duration <= 0 || meta.Width <= 0 || meta.Height <= 0 ||
			uint64(meta.Width) > math.MaxUint32 || uint64(meta.Height) > math.MaxUint32 ||
			meta.SourceFPS <= 0 || math.IsInf(meta.SourceFPS, 0) || math.IsNaN(meta.SourceFPS) {
			return model.Message{}, errors.New("invalid video metadata from reader")
		}
		result.Output = videoMetadata{
			Duration: meta.Duration.Seconds(), Width: meta.Width, Height: meta.Height,
			SourceFPS: meta.SourceFPS, HasAudio: meta.HasAudio,
		}
	} else {
		segment, err := m.videoReader.Read(ctx, call.VideoID, req)
		if err != nil {
			return model.Message{}, err
		}
		if err := ctx.Err(); err != nil {
			return model.Message{}, err
		}
		result.Output, err = encodeVideoSegment(req, segment)
		if err != nil {
			return model.Message{}, err
		}
		result.Status = "completed"
		summary = fmt.Sprintf("Video read returned %d frames, audio=%t", len(segment.Frames), segment.Audio != nil)
		if segment.Diagnostic != "" {
			summary = segment.Diagnostic
		}
	}
	if err := ctx.Err(); err != nil {
		return model.Message{}, err
	}
	payload, err := json.Marshal([]videoResult{result})
	if err != nil {
		return model.Message{}, err
	}
	msg := model.NewToolMessage(call.CallID, VideoReadToolName, summary)
	msg.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: m.name, Payload: payload}
	return msg, nil
}

func encodeVideoSegment(req video.ReadRequest, segment video.Segment) (any, error) {
	if d := segment.Diagnostic; d != "" {
		if len(segment.Frames) != 0 || segment.Audio != nil || strings.TrimSpace(d) == "" ||
			!utf8.ValidString(d) || utf8.RuneCountInString(d) > 2000 {
			return nil, errors.New("expected only a short video diagnostic")
		}
		return d, nil
	}
	if (req.Frames != nil) != (len(segment.Frames) > 0) || len(segment.Frames) > 16384 {
		return nil, errors.New("wrong number of video frames for requested modalities")
	}
	if !req.Audio && segment.Audio != nil || (req.Frames == nil && segment.Audio == nil) {
		return nil, errors.New("video audio does not match requested modalities")
	}
	var media videoMedia
	inlineBytes, err := validateFrames(req, segment.Frames)
	if err != nil {
		return nil, err
	}
	if segment.Audio != nil {
		media.Audio, err = encodeVideoAudio(req.Start, segment.Audio, inlineBytes)
		if err != nil {
			return nil, err
		}
	}
	// Validate timestamps and the encoded size before allocating frame URLs.
	for _, f := range segment.Frames {
		media.Frames = append(media.Frames, videoFrame{
			Timestamp: f.At.Seconds(), ImageURL: "data:" + f.MIME + ";base64," + base64.StdEncoding.EncodeToString(f.Data),
		})
	}
	return media, nil
}

func encodeVideoAudio(start time.Duration, clip *video.AudioClip, inlineBytes int) (*videoAudio, error) {
	if clip.Start != start || len(clip.Data) == 0 {
		return nil, errors.New("video audio must start at the requested time and contain data")
	}
	switch clip.MIME {
	case "audio/wav", "audio/wave", "audio/x-wav", "audio/mp4", "audio/m4a", "audio/x-m4a":
	default:
		return nil, errors.New("video audio requires WAV or M4A data")
	}
	url, err := audioDataURL(clip.MIME, clip.Data)
	if err != nil {
		return nil, err
	}
	if inlineBytes+len(url) >= maxInlineMediaBytes {
		return nil, errors.New("video segment exceeds the inline media limit")
	}
	return &videoAudio{Start: start.Seconds(), AudioURL: url}, nil
}

func validateFrames(req video.ReadRequest, frames []video.Frame) (int, error) {
	var inlineBytes int
	for i, f := range frames {
		if f.At < req.Start || f.At >= req.End || i > 0 && f.At <= frames[i-1].At {
			return 0, fmt.Errorf("video frame %d is out of range or out of order", i)
		}
		if (f.MIME != "image/jpeg" && f.MIME != "image/png") || len(f.Data) == 0 || len(f.Data) > 50<<20 {
			return 0, fmt.Errorf("video frame %d requires JPEG or PNG data up to 50 MiB", i)
		}
		inlineBytes += len("data:;base64,") + len(f.MIME) + base64.StdEncoding.EncodedLen(len(f.Data))
		if inlineBytes >= maxInlineMediaBytes {
			return 0, errors.New("video frames exceed the inline media limit")
		}
	}
	return inlineBytes, nil
}
