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
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
)

// This example binds one ID to a trusted, operator-selected MP4. Never use
// a model-provided ID as a path, URL or command. A production implementation
// can use an authenticated media service with its own decoder and limits.
const clipID = "clip"

type localClip struct {
	path  string
	meta  video.Metadata
	times []time.Duration
}

func openClip(ctx context.Context, path string) (*localClip, error) {
	if err := checkLocalFile(path, 64<<20); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// Index presentation timestamps once so every returned image has its
	// actual source time, including when the requested FPS differs.
	raw, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-f", "mov",
		"-read_intervals", "%+30", "-show_entries", "stream=index,codec_type,width,height,avg_frame_rate:format=duration:frame=stream_index,best_effort_timestamp_time",
		"-of", "json", "-i", path).Output()
	if err != nil {
		return nil, fmt.Errorf("probe local MP4 with ffprobe: %w", err)
	}
	return parseProbe(path, raw)
}

func parseProbe(path string, raw []byte) (*localClip, error) {
	var info struct {
		Format  struct{ Duration string }
		Streams []struct {
			Index, Width, Height int
			Type                 string `json:"codec_type"`
			Rate                 string `json:"avg_frame_rate"`
		}
		Frames []struct {
			Index int    `json:"stream_index"`
			At    string `json:"best_effort_timestamp_time"`
		}
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	duration, err := time.ParseDuration(info.Format.Duration + "s")
	if err != nil || duration <= 0 || duration > 30*time.Second {
		return nil, errors.New("use an MP4 up to 30 seconds")
	}
	c := &localClip{path: path, meta: video.Metadata{Duration: duration}}
	index := -1
	for _, s := range info.Streams {
		switch s.Type {
		case "audio":
			c.meta.HasAudio = true
		case "video":
			if index != -1 {
				continue
			}
			var n, d int
			if _, err := fmt.Sscanf(s.Rate, "%d/%d", &n, &d); err != nil || n <= 0 || d <= 0 || !supportedSize(s.Width, s.Height) {
				return nil, errors.New("use a video up to 1920x1080 with a known frame rate")
			}
			index = s.Index
			c.meta.Width, c.meta.Height, c.meta.SourceFPS = s.Width, s.Height, float64(n)/float64(d)
		}
	}
	for _, f := range info.Frames {
		if f.Index != index {
			continue
		}
		at, err := time.ParseDuration(f.At + "s")
		if err != nil || at < 0 || (len(c.times) > 0 && at <= c.times[len(c.times)-1]) {
			return nil, errors.New("expected increasing video timestamps")
		}
		c.times = append(c.times, at)
	}
	if len(c.times) == 0 {
		return nil, errors.New("missing video frames")
	}
	return c, nil
}

func supportedSize(w, h int) bool {
	return w > 0 && h > 0 && w <= 1920 && h <= 1920 && w*h <= 1920*1080
}

func (c *localClip) Metadata(ctx context.Context, id string) (video.Metadata, error) {
	if id != clipID {
		return video.Metadata{}, errors.New("unknown asset")
	}
	return c.meta, ctx.Err()
}

func (c *localClip) Read(ctx context.Context, id string, req video.ReadRequest) (video.Segment, error) {
	meta, err := c.Metadata(ctx, id)
	if err != nil {
		return video.Segment{}, err
	}
	req.End = min(req.End, meta.Duration)
	if req.Start >= req.End {
		return video.Segment{Diagnostic: "Request an interval within the clip."}, nil
	}
	dir, err := os.MkdirTemp("", "responses-media-*")
	if err != nil {
		return video.Segment{}, err
	}
	defer os.RemoveAll(dir)
	args := []string{"-nostdin", "-v", "error", "-protocol_whitelist", "file", "-f", "mov", "-noautorotate", "-i", c.path}
	var seg video.Segment
	if req.Frames != nil {
		filter, frames, err := c.selectFrames(req)
		if err != nil {
			return video.Segment{Diagnostic: err.Error()}, nil
		}
		seg.Frames = frames
		args = append(args, "-map", "0:v:0", "-vf", filter, "-fps_mode", "passthrough", "-frames:v", strconv.Itoa(len(frames)),
			"-q:v", "2", filepath.Join(dir, "frame-%03d.jpg"))
	}
	withAudio := req.Audio && meta.HasAudio
	if withAudio {
		if req.End-req.Start < 12500*time.Microsecond {
			return video.Segment{Diagnostic: "Request at least 12.5 ms of audio."}, nil
		}
		args = append(args, "-map", "0:a:0", "-ss", seconds(req.Start), "-t", seconds(req.End-req.Start),
			"-ar", "24000", "-ac", "1", "-bitexact", "-c:a", "pcm_s16le", filepath.Join(dir, "audio.wav"))
	} else if req.Frames == nil {
		return video.Segment{Diagnostic: "The clip is silent."}, nil
	}
	if err := exec.CommandContext(ctx, "ffmpeg", args...).Run(); err != nil {
		return video.Segment{}, fmt.Errorf("decode local MP4 with ffmpeg: %w", err)
	}
	for i := range seg.Frames {
		data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("frame-%03d.jpg", i+1)))
		if err != nil {
			return video.Segment{}, err
		}
		seg.Frames[i].Data = data
	}
	if withAudio {
		data, err := os.ReadFile(filepath.Join(dir, "audio.wav"))
		if err != nil {
			return video.Segment{}, err
		}
		if len(data) < 44+600 {
			return video.Segment{Diagnostic: "No usable audio in this interval."}, nil
		}
		seg.Audio = &video.AudioClip{Start: req.Start, MIME: "audio/wav", Data: data}
	}
	return seg, nil
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 9, 64) }

// Select the first source frame at or after each requested sample time.
// Use numeric decoder arguments exclusively, with limits for this demo.
func (c *localClip) selectFrames(req video.ReadRequest) (string, []video.Frame, error) {
	opts := req.Frames
	if math.Ceil((req.End-req.Start).Seconds()*opts.FPS) > 32 {
		return "", nil, errors.New("request a shorter interval or lower FPS, up to 32 frames per read")
	}
	var frames []video.Frame
	var indices []string
	for i, at := range c.times {
		if at >= req.End {
			break
		}
		target := math.Round(float64(len(frames)) * float64(time.Second) / opts.FPS)
		if float64(at-req.Start) < target {
			continue
		}
		indices = append(indices, fmt.Sprintf(`eq(n\,%d)`, i))
		frames = append(frames, video.Frame{At: at, MIME: "image/jpeg"})
	}
	if len(frames) == 0 {
		return "", nil, errors.New("no frames in this interval")
	}
	filter := "select=" + strings.Join(indices, "+")
	if crop := opts.Crop; crop != nil {
		if !crop.In(image.Rect(0, 0, c.meta.Width, c.meta.Height)) {
			return "", nil, errors.New("crop exceeds the source frame")
		}
		filter += fmt.Sprintf(",crop=%d:%d:%d:%d:exact=1", crop.Dx(), crop.Dy(), crop.Min.X, crop.Min.Y)
	}
	if size := opts.Size; size != nil {
		if !supportedSize(size.X, size.Y) {
			return "", nil, errors.New("request a smaller output size")
		}
		filter += fmt.Sprintf(",scale=%d:%d", size.X, size.Y)
	}
	return filter, frames, nil
}
