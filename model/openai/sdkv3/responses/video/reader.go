//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package video defines the application side of client-executed Responses
// video reads. It does not open paths, fetch URLs or choose a decoder.
package video

import (
	"context"
	"image"
	"time"
)

// Reader resolves an opaque, versioned asset ID in the caller's authorization
// context. Check access on every call and limit the work and bytes per read.
// Reads may precede metadata queries. Implementations must honor cancellation
// and allow concurrent calls from separate runs. Returning an error stops the
// round without sending the error text to the model. Treat the request as
// read-only. The reader must not modify the returned frames or byte slices
// after returning, since the adapter encodes them after the call.
type Reader interface {
	Metadata(ctx context.Context, assetID string) (Metadata, error)
	Read(ctx context.Context, assetID string, req ReadRequest) (Segment, error)
}

// Metadata describes the original video, before any crop or resize.
type Metadata struct {
	Duration  time.Duration
	Width     int
	Height    int
	SourceFPS float64
	HasAudio  bool
}

// ReadRequest selects the half-open interval [Start, End) on the source
// timeline. A nil Frames requests audio only. Cap End at the source duration.
type ReadRequest struct {
	Start, End time.Duration
	Frames     *FrameOptions
	Audio      bool
}

// FrameOptions specifies sampling in frames per second. Crop uses source
// pixels from the top left. Apply it before resizing to Size. Either geometry
// may be nil to leave that operation out.
type FrameOptions struct {
	FPS  float64
	Crop *image.Rectangle
	Size *image.Point
}

// Segment contains the requested modalities. Omit audio for silent video.
// To report an unavailable interval, return only a short, model-safe
// Diagnostic. Use an error for authorization and infrastructure failures.
type Segment struct {
	Frames     []Frame
	Audio      *AudioClip
	Diagnostic string
}

// Frame holds a JPEG or PNG with its presentation time on the original
// timeline. Return frames in strictly increasing order.
type Frame struct {
	At   time.Duration
	MIME string
	Data []byte
}

// AudioClip contains encoded WAV or M4A (audio/mp4) data for the requested
// interval. The clip must be at least 12.5 ms long. Start is the requested
// start on the original timeline.
type AudioClip struct {
	Start time.Duration
	MIME  string
	Data  []byte
}
