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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestAudioDuration(t *testing.T) {
	// 16 kHz * 1 ch * 2 bytes = 32,000 bytes/sec => 640 bytes = 20ms.
	assert.Equal(t, 20*time.Millisecond, AudioDuration(640, PCM16kMono))
	// 24 kHz * 1 ch * 2 bytes = 48,000 bytes/sec => 4800 bytes = 100ms.
	assert.Equal(t, 100*time.Millisecond, AudioDuration(4800, PCM24kMono))
	// Non-PCM or zero/invalid formats return 0.
	assert.Equal(t, time.Duration(0), AudioDuration(640, AudioFormat{Codec: AudioCodecOpus, SampleRate: 48000, Channels: 1}))
	assert.Equal(t, time.Duration(0), AudioDuration(0, PCM16kMono))
	assert.Equal(t, time.Duration(0), AudioDuration(640, AudioFormat{Codec: AudioCodecPCM16, SampleRate: 0, Channels: 1}))
}

func TestFrameSampler_RateLimitAndDropOldest(t *testing.T) {
	now := time.Unix(1000, 0)
	sampler := NewFrameSampler(1.0, nil)
	sampler.now = func() time.Time { return now }

	f1 := VideoFrame{Data: []byte("f1"), MIMEType: "image/jpeg"}
	f2 := VideoFrame{Data: []byte("f2"), MIMEType: "image/jpeg"}
	f3 := VideoFrame{Data: []byte("f3"), MIMEType: "image/jpeg"}

	got, ok := sampler.Accept(f1)
	require.True(t, ok)
	assert.Equal(t, []byte("f1"), got.Data)

	// Within 1 second window -> dropped.
	now = now.Add(400 * time.Millisecond)
	_, ok = sampler.Accept(f2)
	assert.False(t, ok)
	assert.Equal(t, uint64(1), sampler.DroppedCount())

	// After 1 second -> accepted.
	now = now.Add(700 * time.Millisecond)
	got, ok = sampler.Accept(f3)
	require.True(t, ok)
	assert.Equal(t, []byte("f3"), got.Data)

	// EnqueueLatest overwrites older buffered frame (drop-oldest).
	require.True(t, sampler.EnqueueLatest(f1))
	require.True(t, sampler.EnqueueLatest(f2))
	assert.Equal(t, uint64(2), sampler.DroppedCount())

	_, ok = sampler.TakeReady()
	assert.False(t, ok)

	now = now.Add(time.Second)
	got, ok = sampler.TakeReady()
	require.True(t, ok)
	assert.Equal(t, []byte("f2"), got.Data)
}

func TestFrameSampler_FilterRedactsOrDrops(t *testing.T) {
	sampler := NewFrameSampler(10.0, func(f VideoFrame) (VideoFrame, bool) {
		if string(f.Data) == "secret" {
			return VideoFrame{}, false
		}
		f.Data = append([]byte("masked:"), f.Data...)
		return f, true
	})

	_, ok := sampler.Accept(VideoFrame{Data: []byte("secret"), MIMEType: "image/jpeg"})
	assert.False(t, ok)

	got, ok := sampler.Accept(VideoFrame{Data: []byte("frame"), MIMEType: "image/jpeg"})
	require.True(t, ok)
	assert.Equal(t, "masked:frame", string(got.Data))
}

func TestTranscriptBuffer_DeltaAndReplace(t *testing.T) {
	buf := NewTranscriptBuffer()

	// Incremental deltas (OpenAI / Gemini / hy-realtime assistant).
	assert.Equal(t, "Hello", buf.Apply(TranscriptDelta{ItemID: "a1", Role: model.RoleAssistant, Text: "Hello"}))
	assert.Equal(t, "Hello world", buf.Apply(TranscriptDelta{ItemID: "a1", Role: model.RoleAssistant, Text: " world"}))
	assert.Equal(t, "Hello world", buf.Flush("a1"))
	assert.Equal(t, "", buf.Flush("a1"))

	// Full replacement deltas (hy-realtime user ASR).
	assert.Equal(t, "你好", buf.Apply(TranscriptDelta{ItemID: "u1", Role: model.RoleUser, Text: "你好", Replace: true}))
	assert.Equal(t, "你好世界", buf.Apply(TranscriptDelta{ItemID: "u1", Role: model.RoleUser, Text: "你好世界", Replace: true}))
	assert.Equal(t, "你好世界", buf.Flush("u1"))
}

func TestTruncateByPlaybackRatio(t *testing.T) {
	assert.Equal(t, "你好世界", TruncateByPlaybackRatio("你好世界", 4*time.Second, 4*time.Second))
	assert.Equal(t, "你好", TruncateByPlaybackRatio("你好世界", 4*time.Second, 2*time.Second))
	assert.Equal(t, "", TruncateByPlaybackRatio("你好世界", 4*time.Second, 0))
	assert.Equal(t, "你好世界", TruncateByPlaybackRatio("你好世界", 0, 0))
}

func TestUsage_NormalizeAndAddWithoutDoubleCountingSpeculative(t *testing.T) {
	u1 := &Usage{
		InputTextTokens:         2528,
		InputAudioTokens:        72,
		OutputTextTokens:        173,
		OutputAudioTokens:       1286,
		CachedInputTextTokens:   2368,
		ManagedWebSearchCalls:   2,
		ManagedWebSearchQueries: 2,
		Speculative: &Usage{
			InputTextTokens:       1264,
			InputAudioTokens:      22,
			OutputTextTokens:      67,
			OutputAudioTokens:     435,
			CachedInputTextTokens: 1216,
		},
	}
	u1.Normalize()
	assert.Equal(t, 2600, u1.TotalInputTokens)
	assert.Equal(t, 1459, u1.TotalOutputTokens)
	assert.Equal(t, 4059, u1.TotalTokens)
	assert.Equal(t, 1788, u1.Speculative.TotalTokens)

	total := &Usage{}
	total.Add(u1)
	total.Add(&Usage{InputTextTokens: 100, OutputTextTokens: 50, TotalInputTokens: 100, TotalOutputTokens: 50, TotalTokens: 150})
	assert.Equal(t, 4209, total.TotalTokens)
	require.NotNil(t, total.Speculative)
	assert.Equal(t, 1788, total.Speculative.TotalTokens)
}

func TestInputHasPayloadAndDefaults(t *testing.T) {
	assert.False(t, Input{}.HasPayload())
	assert.True(t, Input{CommitTurn: true}.HasPayload())
	assert.True(t, Input{Audio: &AudioFrame{Data: []byte{1, 2}}}.HasPayload())

	assert.True(t, RunConfig{}.ShouldPersistTranscripts())
	f := false
	assert.False(t, RunConfig{PersistTranscripts: &f}.ShouldPersistTranscripts())
	assert.True(t, AudioFormat{}.IsZero())
	assert.False(t, PCM16kMono.IsZero())
}
