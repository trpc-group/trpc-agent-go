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
	"errors"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Sentinel errors defining stable caller-visible failure conditions.
var (
	// ErrUnsupported indicates the provider or session does not support a requested feature.
	ErrUnsupported = errors.New("live: unsupported operation")
	// ErrSessionClosed indicates the live session has already been closed.
	ErrSessionClosed = errors.New("live: session closed")
	// ErrSessionNotConfigured indicates media was sent before session setup completed.
	ErrSessionNotConfigured = errors.New("live: session not configured")
	// ErrVADModeLocked indicates VAD mode cannot change after audio streaming starts.
	ErrVADModeLocked = errors.New("live: vad mode locked after audio upload")
	// ErrInvalidAudioFormat indicates the audio format is not accepted by the provider.
	ErrInvalidAudioFormat = errors.New("live: invalid audio format")
	// ErrNilModel indicates no live.Model was supplied to start a live session.
	ErrNilModel = errors.New("live: model is nil")
	// ErrEmptyInput indicates an Input value had no active payload field.
	ErrEmptyInput = errors.New("live: input has no payload")
)

// AudioCodec identifies the wire encoding of audio frames.
type AudioCodec string

// Supported audio codec identifiers.
const (
	AudioCodecPCM16 AudioCodec = "pcm16"
	AudioCodecOpus  AudioCodec = "opus"
	AudioCodecPCMU  AudioCodec = "pcmu"
	AudioCodecPCMA  AudioCodec = "pcma"
)

// AudioFormat describes the encoding parameters of an audio stream.
type AudioFormat struct {
	Codec      AudioCodec `json:"codec"`
	SampleRate int        `json:"sample_rate"`
	Channels   int        `json:"channels"`
}

// Common audio format presets used across real-time model providers.
var (
	// PCM16kMono is 16 kHz, 16-bit little-endian mono PCM (Gemini, Hunyuan, Qwen input).
	PCM16kMono = AudioFormat{Codec: AudioCodecPCM16, SampleRate: 16000, Channels: 1}
	// PCM24kMono is 24 kHz, 16-bit little-endian mono PCM (OpenAI input/output, Gemini/Hunyuan/Qwen output).
	PCM24kMono = AudioFormat{Codec: AudioCodecPCM16, SampleRate: 24000, Channels: 1}
)

// IsZero reports whether the audio format is unset.
func (f AudioFormat) IsZero() bool {
	return f.Codec == "" && f.SampleRate == 0 && f.Channels == 0
}

// AudioFrame represents one chunk of continuous real-time audio.
type AudioFrame struct {
	Data      []byte      `json:"data"`
	Format    AudioFormat `json:"format"`
	Timestamp time.Time   `json:"timestamp,omitempty"`
}

// VideoFrame represents one encoded image frame from a camera or screen stream.
type VideoFrame struct {
	Data      []byte    `json:"data"`
	MIMEType  string    `json:"mime_type"`
	Width     int       `json:"width,omitempty"`
	Height    int       `json:"height,omitempty"`
	Timestamp time.Time `json:"timestamp,omitempty"`
}

// VideoInputMode describes how a real-time model accepts visual input.
type VideoInputMode string

// Supported video input modes.
const (
	VideoInputNone             VideoInputMode = "none"
	VideoInputDiscreteImage    VideoInputMode = "discrete_image"
	VideoInputContinuousFrames VideoInputMode = "continuous_frames"
	VideoInputWebRTCTrack      VideoInputMode = "webrtc_track"
)

// Modality identifies an output modality for a live session.
type Modality string

// Supported live session output modalities.
const (
	ModalityAudio Modality = "audio"
	ModalityText  Modality = "text"
)

// VADMode identifies the voice activity detection strategy.
type VADMode string

// Supported VAD modes across providers.
const (
	VADModeServer       VADMode = "server_vad"
	VADModeServerDuplex VADMode = "server_duplex_vad"
	VADModeSemantic     VADMode = "semantic_vad"
	VADModeNone         VADMode = "none"
)

// VADConfig configures turn detection and barge-in behavior.
type VADConfig struct {
	Mode              VADMode `json:"mode,omitempty"`
	Threshold         float64 `json:"threshold,omitempty"`
	PrefixPaddingMs   int     `json:"prefix_padding_ms,omitempty"`
	SilenceDurationMs int     `json:"silence_duration_ms,omitempty"`
}

// Capabilities declares the provider-supported features of a live.Model.
type Capabilities struct {
	InputAudioFormats        []AudioFormat  `json:"input_audio_formats,omitempty"`
	OutputAudioFormats       []AudioFormat  `json:"output_audio_formats,omitempty"`
	VideoInputMode           VideoInputMode `json:"video_input_mode,omitempty"`
	FullDuplex               bool           `json:"full_duplex,omitempty"`
	SupportsTruncate         bool           `json:"supports_truncate,omitempty"`
	SupportsDelegation       bool           `json:"supports_delegation,omitempty"`
	SupportsResumption       bool           `json:"supports_resumption,omitempty"`
	SupportsTools            bool           `json:"supports_tools,omitempty"`
	SupportsManagedWebSearch bool           `json:"supports_managed_web_search,omitempty"`
	SupportsWebRTC           bool           `json:"supports_webrtc,omitempty"`
}

// DelegationMode identifies how a live front-end delegates heavy work to a backend.
type DelegationMode string

// Supported delegation modes.
const (
	DelegationModeNone      DelegationMode = ""
	DelegationModeClient    DelegationMode = "client"
	DelegationModeResponses DelegationMode = "responses"
)

// DelegationConfig configures dual-layer delegation (e.g., OpenAI GPT-Live or Voice Concierge).
type DelegationConfig struct {
	Mode DelegationMode `json:"mode,omitempty"`
	// BackendModel specifies the model name for provider-managed responses delegation.
	BackendModel string `json:"backend_model,omitempty"`
	// BackendInstructions specifies system instructions for provider-managed delegation.
	BackendInstructions string `json:"backend_instructions,omitempty"`
	// Target is a local backend runner/agent invoked asynchronously in client delegation
	// or tool-emulated Voice Concierge mode.
	Target DelegationTarget `json:"-"`
	// TargetAgentName optionally selects a named agent on Target.
	TargetAgentName string `json:"target_agent_name,omitempty"`
	// ProgressInterval throttles intermediate progress updates injected into the live voice layer.
	ProgressInterval time.Duration `json:"progress_interval,omitempty"`
}

// GreetingConfig configures an initial assistant greeting spoken immediately on session start.
type GreetingConfig struct {
	Enable  bool   `json:"enable,omitempty"`
	Content string `json:"content,omitempty"`
}

// SessionConfig configures a real-time model connection.
type SessionConfig struct {
	Model                   string            `json:"model,omitempty"`
	Instructions            string            `json:"instructions,omitempty"`
	Modalities              []Modality        `json:"modalities,omitempty"`
	InputAudio              AudioFormat       `json:"input_audio,omitempty"`
	OutputAudio             AudioFormat       `json:"output_audio,omitempty"`
	Voice                   string            `json:"voice,omitempty"`
	VAD                     *VADConfig        `json:"vad,omitempty"`
	EnableInputTranscript   *bool             `json:"enable_input_transcript,omitempty"`
	EnableOutputTranscript  *bool             `json:"enable_output_transcript,omitempty"`
	Tools                   []tool.Tool       `json:"-"`
	ToolChoice              string            `json:"tool_choice,omitempty"`
	EnableManagedWebSearch  bool              `json:"enable_managed_web_search,omitempty"`
	Greeting                *GreetingConfig   `json:"greeting,omitempty"`
	History                 []model.Message   `json:"history,omitempty"`
	Delegation              *DelegationConfig `json:"delegation,omitempty"`
	ResumptionHandle        string            `json:"resumption_handle,omitempty"`
	EnableContextCompaction *bool             `json:"enable_context_compaction,omitempty"`
	ThinkingLevel           string            `json:"thinking_level,omitempty"`
	SessionID               string            `json:"session_id,omitempty"`
	UserID                  string            `json:"user_id,omitempty"`
	Headers                 map[string]string `json:"-"`
	Extra                   map[string]any    `json:"extra,omitempty"`
}

// SessionPatch selectively updates mutable fields of an active live session.
type SessionPatch struct {
	Instructions *string     `json:"instructions,omitempty"`
	Modalities   []Modality  `json:"modalities,omitempty"`
	Voice        *string     `json:"voice,omitempty"`
	Tools        []tool.Tool `json:"-"`
	ToolsSet     bool        `json:"-"`
	ToolChoice   *string     `json:"tool_choice,omitempty"`
	Extra        map[string]any
}

// ReconnectPolicy controls automatic reconnection on GoAway or transient transport drops.
type ReconnectPolicy struct {
	Enabled      bool
	MaxAttempts  int
	InitialDelay time.Duration
	MaxDelay     time.Duration
}

// RunConfig configures LiveRunner.RunLive execution.
type RunConfig struct {
	// Model overrides the runner's default live.Model when non-nil.
	Model Model
	// Session holds the underlying real-time model session configuration.
	Session SessionConfig
	// VideoMaxFPS limits outgoing video frames per second (default: 1.0 when <= 0).
	VideoMaxFPS float64
	// VideoFilter optionally inspects, redacts, or drops outgoing video frames.
	VideoFilter FrameFilter
	// MaxHistoryMessages limits how many historical session messages are replayed on connect (default: 20, <0 disables).
	MaxHistoryMessages int
	// EventBufferSize configures the returned event channel buffer (default: 256).
	EventBufferSize int
	// IdleTimeout closes the session when no user or model activity occurs for this duration (0 disables).
	IdleTimeout time.Duration
	// MaxSessionDuration enforces a hard upper bound on session lifetime (0 disables).
	MaxSessionDuration time.Duration
	// Reconnect configures hot reconnection on GoAway or transient disconnects.
	Reconnect ReconnectPolicy
	// PersistTranscripts controls whether finalized transcripts and tool turns are written to session.Service.
	// Defaults to true when nil.
	PersistTranscripts *bool
}

// ShouldPersistTranscripts returns the effective transcript persistence setting (default true).
func (c RunConfig) ShouldPersistTranscripts() bool {
	if c.PersistTranscripts == nil {
		return true
	}
	return *c.PersistTranscripts
}

// ToolResultInput returns the result of a tool call back to the live model.
type ToolResultInput struct {
	CallID string `json:"call_id"`
	Name   string `json:"name,omitempty"`
	Output string `json:"output"`
	IsErr  bool   `json:"is_error,omitempty"`
}

// DelegationUpdate feeds asynchronous backend progress or completion back to the live front-end.
type DelegationUpdate struct {
	CallID       string `json:"call_id,omitempty"`
	Instructions string `json:"instructions"`
	Final        bool   `json:"final,omitempty"`
}

// InterruptSignal notifies the model that the user interrupted output playback.
type InterruptSignal struct {
	ItemID         string        `json:"item_id,omitempty"`
	ContentIndex   int           `json:"content_index,omitempty"`
	PlaybackOffset time.Duration `json:"playback_offset,omitempty"`
}

// Input carries one client-to-model real-time action. Exactly one field should be populated per Send call.
type Input struct {
	Audio            *AudioFrame       `json:"audio,omitempty"`
	Video            *VideoFrame       `json:"video,omitempty"`
	Message          *model.Message    `json:"message,omitempty"`
	HistoryBatch     []model.Message   `json:"history_batch,omitempty"`
	ToolResult       *ToolResultInput  `json:"tool_result,omitempty"`
	DelegationUpdate *DelegationUpdate `json:"delegation_update,omitempty"`
	Interrupt        *InterruptSignal  `json:"interrupt,omitempty"`
	DeleteItemID     string            `json:"delete_item_id,omitempty"`
	CommitTurn       bool              `json:"commit_turn,omitempty"`
	AudioStreamEnd   bool              `json:"audio_stream_end,omitempty"`
}

// HasPayload reports whether Input carries at least one actionable field.
func (in Input) HasPayload() bool {
	return in.Audio != nil ||
		in.Video != nil ||
		in.Message != nil ||
		len(in.HistoryBatch) > 0 ||
		in.ToolResult != nil ||
		in.DelegationUpdate != nil ||
		in.Interrupt != nil ||
		in.DeleteItemID != "" ||
		in.CommitTurn ||
		in.AudioStreamEnd
}

// EventType enumerates standardized real-time session event categories.
type EventType string

// Standardized EventType constants.
const (
	EventSessionReady        EventType = "session.ready"
	EventSessionUpdated      EventType = "session.updated"
	EventAudioDelta          EventType = "audio.delta"
	EventTextDelta           EventType = "text.delta"
	EventTranscriptDelta     EventType = "transcript.delta"
	EventVADSpeechStarted    EventType = "vad.speech_started"
	EventVADSpeechStopped    EventType = "vad.speech_stopped"
	EventVADSpeechPaused     EventType = "vad.speech_paused"
	EventToolCall            EventType = "tool.call"
	EventToolCallCancelled   EventType = "tool.call_cancelled"
	EventToolResult          EventType = "tool.result"
	EventDelegationRequested EventType = "delegation.requested"
	EventWebSearchProgress   EventType = "web_search.progress"
	EventTurnComplete        EventType = "turn.complete"
	EventInterrupted         EventType = "interrupted"
	EventGoAway              EventType = "go_away"
	EventResumptionUpdate    EventType = "resumption.update"
	EventUsage               EventType = "usage"
	EventError               EventType = "error"
	EventClosed              EventType = "closed"
)

// TranscriptDelta carries incremental or replacement transcription text.
type TranscriptDelta struct {
	ItemID  string     `json:"item_id,omitempty"`
	Role    model.Role `json:"role"`
	Text    string     `json:"text"`
	Replace bool       `json:"replace,omitempty"`
	Final   bool       `json:"final,omitempty"`
}

// ToolCall represents a real-time function execution requested by the model.
type ToolCall struct {
	CallID    string `json:"call_id"`
	ItemID    string `json:"item_id,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCallCancellation notifies that previously emitted tool calls were revoked by the model.
type ToolCallCancellation struct {
	CallIDs []string `json:"call_ids"`
}

// DelegationRequest notifies that a decoupled front-end model (e.g., GPT-Live)
// requested asynchronous backend processing.
type DelegationRequest struct {
	CallID    string `json:"call_id"`
	SessionID string `json:"session_id,omitempty"`
	Status    string `json:"status,omitempty"`
	Intent    string `json:"intent,omitempty"`
}

// WebSearchProgress reports provider-managed web search progress (e.g., hy-realtime).
type WebSearchProgress struct {
	CallID    string   `json:"call_id,omitempty"`
	Status    string   `json:"status"`
	Queries   []string `json:"queries,omitempty"`
	Output    string   `json:"output,omitempty"`
	LatencyMs int64    `json:"latency_ms,omitempty"`
	ErrorCode string   `json:"error_code,omitempty"`
}

// GoAway warns that the server will soon close the underlying connection.
type GoAway struct {
	TimeLeft time.Duration `json:"time_left,omitempty"`
	Reason   string        `json:"reason,omitempty"`
}

// ResumptionUpdate carries an opaque handle for resuming the session across reconnects.
type ResumptionUpdate struct {
	Handle    string `json:"handle"`
	Resumable bool   `json:"resumable"`
}

// ErrorDetail describes a protocol- or provider-level error event.
type ErrorDetail struct {
	Type    string `json:"type,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	Param   string `json:"param,omitempty"`
	Fatal   bool   `json:"fatal,omitempty"`
}

// Usage captures multi-modal token accounting and optional speculative breakdown.
//
// Invariant: when Speculative is non-nil (e.g., hy-realtime pause speculation),
// its counters are already included in the parent Usage totals for billing and
// must NOT be added again or subtracted for billable accounting.
type Usage struct {
	InputTextTokens         int    `json:"input_text_tokens,omitempty"`
	InputAudioTokens        int    `json:"input_audio_tokens,omitempty"`
	InputVideoTokens        int    `json:"input_video_tokens,omitempty"`
	OutputTextTokens        int    `json:"output_text_tokens,omitempty"`
	OutputAudioTokens       int    `json:"output_audio_tokens,omitempty"`
	CachedInputTextTokens   int    `json:"cached_input_text_tokens,omitempty"`
	CachedInputAudioTokens  int    `json:"cached_input_audio_tokens,omitempty"`
	TotalInputTokens        int    `json:"total_input_tokens,omitempty"`
	TotalOutputTokens       int    `json:"total_output_tokens,omitempty"`
	TotalTokens             int    `json:"total_tokens,omitempty"`
	Speculative             *Usage `json:"speculative,omitempty"`
	ManagedWebSearchCalls   int    `json:"managed_web_search_calls,omitempty"`
	ManagedWebSearchQueries int    `json:"managed_web_search_queries,omitempty"`
}

// Normalize derives missing summary totals from modality breakdowns without double-counting Speculative.
func (u *Usage) Normalize() {
	if u == nil {
		return
	}
	if u.TotalInputTokens == 0 {
		u.TotalInputTokens = u.InputTextTokens + u.InputAudioTokens + u.InputVideoTokens
	}
	if u.TotalOutputTokens == 0 {
		u.TotalOutputTokens = u.OutputTextTokens + u.OutputAudioTokens
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.TotalInputTokens + u.TotalOutputTokens
	}
	if u.Speculative != nil {
		u.Speculative.Normalize()
	}
}

// Add accumulates other into u. Speculative breakdowns are accumulated separately
// without modifying the parent totals (preserving the non-double-counting invariant).
func (u *Usage) Add(other *Usage) {
	if u == nil || other == nil {
		return
	}
	u.InputTextTokens += other.InputTextTokens
	u.InputAudioTokens += other.InputAudioTokens
	u.InputVideoTokens += other.InputVideoTokens
	u.OutputTextTokens += other.OutputTextTokens
	u.OutputAudioTokens += other.OutputAudioTokens
	u.CachedInputTextTokens += other.CachedInputTextTokens
	u.CachedInputAudioTokens += other.CachedInputAudioTokens
	u.TotalInputTokens += other.TotalInputTokens
	u.TotalOutputTokens += other.TotalOutputTokens
	u.TotalTokens += other.TotalTokens
	u.ManagedWebSearchCalls += other.ManagedWebSearchCalls
	u.ManagedWebSearchQueries += other.ManagedWebSearchQueries
	if other.Speculative != nil {
		if u.Speculative == nil {
			u.Speculative = &Usage{}
		}
		u.Speculative.Add(other.Speculative)
	}
}

// Event represents a single real-time event emitted by a live.Session or runner.LiveRunner.
type Event struct {
	Type                 EventType             `json:"type"`
	SessionID            string                `json:"session_id,omitempty"`
	ResponseID           string                `json:"response_id,omitempty"`
	ItemID               string                `json:"item_id,omitempty"`
	TurnID               string                `json:"turn_id,omitempty"`
	Status               string                `json:"status,omitempty"`
	StatusDetail         string                `json:"status_detail,omitempty"`
	Backchannel          bool                  `json:"backchannel,omitempty"`
	Timestamp            time.Time             `json:"timestamp"`
	Audio                *AudioFrame           `json:"audio,omitempty"`
	Text                 string                `json:"text,omitempty"`
	Transcript           *TranscriptDelta      `json:"transcript,omitempty"`
	ToolCall             *ToolCall             `json:"tool_call,omitempty"`
	ToolCallCancellation *ToolCallCancellation `json:"tool_call_cancellation,omitempty"`
	ToolResult           *ToolResultInput      `json:"tool_result,omitempty"`
	Delegation           *DelegationRequest    `json:"delegation,omitempty"`
	WebSearch            *WebSearchProgress    `json:"web_search,omitempty"`
	GoAway               *GoAway               `json:"go_away,omitempty"`
	Resumption           *ResumptionUpdate     `json:"resumption,omitempty"`
	Usage                *Usage                `json:"usage,omitempty"`
	Error                *ErrorDetail          `json:"error,omitempty"`
	Metadata             map[string]any        `json:"metadata,omitempty"`
}

// ClientSecret represents a short-lived credential minted for direct WebRTC or client WS connections.
type ClientSecret struct {
	Value         string    `json:"value"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
	InteractionID string    `json:"interaction_id,omitempty"`
	Endpoint      string    `json:"endpoint,omitempty"`
}

// SDPRequest carries a client WebRTC SDP offer for backend-brokered negotiation.
type SDPRequest struct {
	OfferSDP      string         `json:"offer_sdp"`
	Session       *SessionConfig `json:"session,omitempty"`
	InteractionID string         `json:"interaction_id,omitempty"`
}

// SDPResponse carries the provider's WebRTC SDP answer and associated call/session identifiers.
type SDPResponse struct {
	AnswerSDP     string `json:"answer_sdp"`
	CallID        string `json:"call_id,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	InteractionID string `json:"interaction_id,omitempty"`
}
