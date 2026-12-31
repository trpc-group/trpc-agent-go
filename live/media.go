//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package live

import (
	"math"
	"strings"
	"sync"
	"time"
)

const (
	defaultVideoMaxFPS = 1.0
	pcm16BytesPerUnit  = 2
)

// AudioDuration calculates the playback duration of raw PCM16 audio bytes.
// For non-PCM16 or invalid formats it returns 0.
func AudioDuration(byteLen int, format AudioFormat) time.Duration {
	if byteLen <= 0 || format.Codec != AudioCodecPCM16 {
		return 0
	}
	if format.SampleRate <= 0 || format.Channels <= 0 {
		return 0
	}
	bytesPerSec := int64(format.SampleRate) * int64(format.Channels) * pcm16BytesPerUnit
	if bytesPerSec <= 0 {
		return 0
	}
	nanos := (int64(byteLen) * int64(time.Second)) / bytesPerSec
	return time.Duration(nanos)
}

// FrameFilter inspects, transforms (e.g., redaction/privacy masking), or drops
// an outgoing video frame. Returning keep=false drops the frame silently.
type FrameFilter func(frame VideoFrame) (transformed VideoFrame, keep bool)

// FrameSampler rate-limits outgoing video frames and applies drop-oldest
// backpressure so video never stalls real-time audio.
type FrameSampler struct {
	minInterval time.Duration
	filter      FrameFilter
	now         func() time.Time

	mu       sync.Mutex
	lastSent time.Time
	hasSent  bool
	pending  *VideoFrame
	dropped  uint64
}

// NewFrameSampler creates a FrameSampler capped at maxFPS (defaults to 1.0 FPS when <= 0).
func NewFrameSampler(maxFPS float64, filter FrameFilter) *FrameSampler {
	if maxFPS <= 0 {
		maxFPS = defaultVideoMaxFPS
	}
	interval := time.Duration(float64(time.Second) / maxFPS)
	return &FrameSampler{
		minInterval: interval,
		filter:      filter,
		now:         time.Now,
	}
}

// Accept filters and rate-limits a frame for immediate forwarding.
// Returns (frame, true) when the frame should be transmitted now, or (_, false) when dropped/throttled.
func (s *FrameSampler) Accept(frame VideoFrame) (VideoFrame, bool) {
	if s == nil || len(frame.Data) == 0 {
		return VideoFrame{}, false
	}
	if s.filter != nil {
		var keep bool
		frame, keep = s.filter(frame)
		if !keep || len(frame.Data) == 0 {
			return VideoFrame{}, false
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.hasSent && now.Sub(s.lastSent) < s.minInterval {
		s.dropped++
		return VideoFrame{}, false
	}
	s.lastSent = now
	s.hasSent = true
	return frame, true
}

// EnqueueLatest stores the most recent frame in a 1-slot drop-oldest buffer for asynchronous senders.
func (s *FrameSampler) EnqueueLatest(frame VideoFrame) bool {
	if s == nil || len(frame.Data) == 0 {
		return false
	}
	if s.filter != nil {
		var keep bool
		frame, keep = s.filter(frame)
		if !keep || len(frame.Data) == 0 {
			return false
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending != nil {
		s.dropped++
	}
	cp := frame
	s.pending = &cp
	return true
}

// TakeReady returns the buffered latest frame if the rate-limit interval has elapsed.
func (s *FrameSampler) TakeReady() (VideoFrame, bool) {
	if s == nil {
		return VideoFrame{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending == nil {
		return VideoFrame{}, false
	}
	now := s.now()
	if s.hasSent && now.Sub(s.lastSent) < s.minInterval {
		return VideoFrame{}, false
	}
	frame := *s.pending
	s.pending = nil
	s.lastSent = now
	s.hasSent = true
	return frame, true
}

// DroppedCount returns the number of frames dropped due to rate limiting or overwrite.
func (s *FrameSampler) DroppedCount() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// TranscriptBuffer accumulates incremental or full-replacement transcript deltas
// safely across turns and supports playback-offset truncation on barge-in.
type TranscriptBuffer struct {
	mu      sync.Mutex
	entries map[string]string
	order   []string
}

// NewTranscriptBuffer returns an empty TranscriptBuffer.
func NewTranscriptBuffer() *TranscriptBuffer {
	return &TranscriptBuffer{
		entries: make(map[string]string),
	}
}

// Apply updates the transcript text for delta.ItemID (or a default bucket when empty).
// When delta.Replace is true (e.g., hy-realtime user ASR deltas), the bucket is replaced;
// otherwise delta.Text is appended.
func (b *TranscriptBuffer) Apply(delta TranscriptDelta) string {
	if b == nil {
		return delta.Text
	}
	key := delta.ItemID
	if key == "" {
		key = string(delta.Role)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if _, exists := b.entries[key]; !exists {
		b.order = append(b.order, key)
	}
	if delta.Replace {
		b.entries[key] = delta.Text
	} else {
		b.entries[key] += delta.Text
	}
	return b.entries[key]
}

// Flush removes and returns the accumulated text for itemID (or the concatenated
// text across all entries if itemID is empty).
func (b *TranscriptBuffer) Flush(itemID string) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if itemID != "" {
		text := b.entries[itemID]
		delete(b.entries, itemID)
		b.removeKeyLocked(itemID)
		return text
	}
	if len(b.order) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, k := range b.order {
		sb.WriteString(b.entries[k])
	}
	b.entries = make(map[string]string)
	b.order = nil
	return sb.String()
}

func (b *TranscriptBuffer) removeKeyLocked(key string) {
	for i, k := range b.order {
		if k == key {
			b.order = append(b.order[:i], b.order[i+1:]...)
			return
		}
	}
}

// TruncateByPlaybackRatio trims assistant transcript text proportionally to
// playedDuration / emittedDuration on UTF-8 rune boundaries.
// Used on barge-in for providers without native server-side truncate so persisted
// history stays faithful to what the caller actually heard.
func TruncateByPlaybackRatio(text string, emittedDuration, playedDuration time.Duration) string {
	if text == "" || playedDuration <= 0 {
		if emittedDuration > 0 && playedDuration <= 0 {
			return ""
		}
		return text
	}
	if emittedDuration <= 0 || playedDuration >= emittedDuration {
		return text
	}
	ratio := float64(playedDuration) / float64(emittedDuration)
	runes := []rune(text)
	keep := int(math.Round(float64(len(runes)) * ratio))
	if keep <= 0 {
		return ""
	}
	if keep >= len(runes) {
		return text
	}
	return string(runes[:keep])
}
