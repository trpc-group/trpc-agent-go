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
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
)

func TestSelectSourceFrames(t *testing.T) {
	c := localClip{meta: video.Metadata{Width: 160, Height: 120}}
	for i := 0; i < 50; i++ {
		c.times = append(c.times, time.Duration(i)*40*time.Millisecond)
	}
	req := video.ReadRequest{End: 2 * time.Second, Frames: &video.FrameOptions{FPS: 2}}
	_, frames, err := c.selectFrames(req)
	if err != nil || len(frames) != 4 || frames[1].At != 520*time.Millisecond || frames[3].At != 1520*time.Millisecond {
		t.Fatalf("unexpected sample times: %v %v", frames, err)
	}
	req.Frames.FPS = 25
	if _, _, err := c.selectFrames(req); err == nil {
		t.Fatal("expected the example's read limit")
	}
	req.Frames.FPS = 2
	crop := image.Rect(0, 0, 320, 240)
	req.Frames.Crop = &crop
	if _, _, err := c.selectFrames(req); err == nil {
		t.Fatal("expected an invalid crop error")
	}
	if _, err := c.Metadata(t.Context(), "/tmp/untrusted"); err == nil {
		t.Fatal("accepted an unknown ID")
	}
}

func TestLocalMP4Read(t *testing.T) {
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip("local MP4 test requires FFmpeg and ffprobe")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "source.mp4")
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=yellow:s=160x120:r=25:d=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:v", "mpeg4", "-c:a", "aac", path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create sample: %v %s", err, output)
	}
	clip, err := openClip(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := clip.Metadata(ctx, clipID)
	if err != nil || !meta.HasAudio || meta.SourceFPS != 25 || meta.Width != 160 || meta.Height != 120 {
		t.Fatalf("metadata: %+v %v", meta, err)
	}
	crop, size := image.Rect(10, 10, 90, 70), image.Pt(40, 30)
	req := video.ReadRequest{Start: 500 * time.Millisecond, End: time.Second, Frames: &video.FrameOptions{FPS: 4, Crop: &crop, Size: &size}, Audio: true}
	seg, err := clip.Read(ctx, clipID, req)
	if err != nil || seg.Diagnostic != "" || len(seg.Frames) != 2 || seg.Frames[0].At != 520*time.Millisecond || seg.Frames[1].At != 760*time.Millisecond {
		t.Fatalf("read: frames=%d diagnostic=%q err=%v", len(seg.Frames), seg.Diagnostic, err)
	}
	frame, err := jpeg.Decode(bytes.NewReader(seg.Frames[0].Data))
	if err != nil || frame.Bounds().Size() != size {
		t.Fatalf("expected a 40x30 JPEG: %v", err)
	}
	if seg.Audio == nil || seg.Audio.Start != req.Start || !bytes.HasPrefix(seg.Audio.Data, []byte("RIFF")) {
		t.Fatal("missing or misaligned WAV")
	}
	req.Frames = nil
	seg, err = clip.Read(ctx, clipID, req)
	if err != nil || seg.Audio == nil || len(seg.Frames) != 0 {
		t.Fatalf("audio only: %v", err)
	}
}
