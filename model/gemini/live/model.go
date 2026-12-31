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
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/genai"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	defaultGeminiHost       = "generativelanguage.googleapis.com"
	defaultGeminiAPIVersion = "v1beta"
	defaultVertexAPIVersion = "v1beta1"

	defaultPingInterval  = 20 * time.Second
	defaultReadLimit     = 16 * 1024 * 1024
	defaultSendQueueSize = 128
	defaultRecvQueueSize = 256
	defaultWriteTimeout  = 15 * time.Second
)

// TransportMode selects which Gemini Live wire protocol to use.
type TransportMode string

// Supported Gemini Live transport modes.
const (
	// TransportAuto routes gemini-live-duplex-* to Live Interactions API and other
	// models (such as gemini-4-live and gemini-live-1) to BidiGenerateContent.
	TransportAuto TransportMode = "auto"
	// TransportBidi forces the BidiGenerateContent WebSocket protocol.
	TransportBidi TransportMode = "bidi"
	// TransportInteractions forces the Live Interactions API (/v1beta/interactions/live).
	TransportInteractions TransportMode = "interactions"
)

// TokenProvider supplies an OAuth2 Bearer token for Vertex AI WebSocket connections.
type TokenProvider func(ctx context.Context) (string, error)

type options struct {
	apiKey          string
	backend         genai.Backend
	project         string
	location        string
	baseURL         string
	apiVersion      string
	transport       TransportMode
	httpClient      *http.Client
	headers         http.Header
	tokenProvider   TokenProvider
	pingInterval    time.Duration
	readLimit       int64
	sendQueueSize   int
	recvQueueSize   int
	writeTimeout    time.Duration
	enableAffective bool
	enableProactive bool
}

// Option configures a Gemini live.Model.
type Option func(*options)

// WithAPIKey sets the Gemini Developer API key.
func WithAPIKey(key string) Option {
	return func(o *options) { o.apiKey = key }
}

// WithBackend selects genai.BackendGeminiAPI (default) or genai.BackendVertexAI.
func WithBackend(backend genai.Backend) Option {
	return func(o *options) { o.backend = backend }
}

// WithProject sets the GCP project ID for Vertex AI backend.
func WithProject(project string) Option {
	return func(o *options) { o.project = project }
}

// WithLocation sets the GCP region (e.g., "us-central1") for Vertex AI backend.
func WithLocation(loc string) Option {
	return func(o *options) { o.location = loc }
}

// WithBaseURL overrides the API host/base URL (useful for gateways and tests).
func WithBaseURL(u string) Option {
	return func(o *options) { o.baseURL = u }
}

// WithAPIVersion overrides the Gemini API version (defaults to v1beta for AI Studio, v1beta1 for Vertex AI).
func WithAPIVersion(ver string) Option {
	return func(o *options) { o.apiVersion = ver }
}

// WithTransport explicitly selects TransportAuto, TransportBidi, or TransportInteractions.
func WithTransport(mode TransportMode) Option {
	return func(o *options) { o.transport = mode }
}

// WithHTTPClient sets the HTTP client used for REST Interactions calls.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) { o.httpClient = c }
}

// WithHeaders adds extra headers to WebSocket and REST requests.
func WithHeaders(h http.Header) Option {
	return func(o *options) {
		if o.headers == nil {
			o.headers = make(http.Header)
		}
		for k, vals := range h {
			for _, v := range vals {
				o.headers.Add(k, v)
			}
		}
	}
}

// WithTokenProvider supplies a bearer token generator for Vertex AI connections.
func WithTokenProvider(fn TokenProvider) Option {
	return func(o *options) { o.tokenProvider = fn }
}

// WithPingInterval sets the WebSocket ping keepalive interval (0 disables pings).
func WithPingInterval(d time.Duration) Option {
	return func(o *options) { o.pingInterval = d }
}

// WithAffectiveDialog enables emotion-aware affective responses on supported models.
func WithAffectiveDialog(enabled bool) Option {
	return func(o *options) { o.enableAffective = enabled }
}

// WithProactiveAudio enables proactive model audio interjections on supported models.
func WithProactiveAudio(enabled bool) Option {
	return func(o *options) { o.enableProactive = enabled }
}

// Model implements trpc-agent-go/live.Model and live.WebRTCNegotiator for Gemini Live.
type Model struct {
	name string
	opts options
}

// New creates a Gemini Live Model for the given model name (e.g., "gemini-4-live",
// "gemini-live-1", or "gemini-live-duplex-1").
func New(modelName string, opts ...Option) (*Model, error) {
	if strings.TrimSpace(modelName) == "" {
		return nil, errors.New("gemini live: model name is required")
	}
	o := options{
		backend:       genai.BackendGeminiAPI,
		transport:     TransportAuto,
		pingInterval:  defaultPingInterval,
		readLimit:     defaultReadLimit,
		sendQueueSize: defaultSendQueueSize,
		recvQueueSize: defaultRecvQueueSize,
		writeTimeout:  defaultWriteTimeout,
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	if o.apiKey == "" && o.backend != genai.BackendVertexAI {
		if k := os.Getenv("GEMINI_API_KEY"); k != "" {
			o.apiKey = k
		} else {
			o.apiKey = os.Getenv("GOOGLE_API_KEY")
		}
	}
	if o.apiVersion == "" {
		if o.backend == genai.BackendVertexAI {
			o.apiVersion = defaultVertexAPIVersion
		} else {
			o.apiVersion = defaultGeminiAPIVersion
		}
	}
	return &Model{name: modelName, opts: o}, nil
}

// Info implements live.Model.
func (m *Model) Info() model.Info {
	return model.Info{Name: m.name}
}

// Capabilities implements live.Model.
func (m *Model) Capabilities() live.Capabilities {
	isDuplex := strings.Contains(strings.ToLower(m.name), "duplex")
	return live.Capabilities{
		InputAudioFormats:  []live.AudioFormat{live.PCM16kMono},
		OutputAudioFormats: []live.AudioFormat{live.PCM24kMono},
		VideoInputMode:     live.VideoInputContinuousFrames,
		FullDuplex:         isDuplex,
		SupportsTruncate:   false,
		SupportsDelegation: false,
		SupportsResumption: true,
		SupportsTools:      true,
		SupportsWebRTC:     true,
	}
}

// Connect implements live.Model.
func (m *Model) Connect(ctx context.Context, cfg *live.SessionConfig) (live.Session, error) {
	if cfg == nil {
		cfg = &live.SessionConfig{}
	}
	modelName := cfg.Model
	if modelName == "" {
		modelName = m.name
	}
	if m.effectiveTransport(modelName) == TransportInteractions {
		return m.connectInteractions(ctx, modelName, cfg)
	}
	return m.connectBidi(ctx, modelName, cfg)
}

func (m *Model) effectiveTransport(modelName string) TransportMode {
	if m.opts.transport == TransportBidi || m.opts.transport == TransportInteractions {
		return m.opts.transport
	}
	if strings.Contains(strings.ToLower(modelName), "duplex") {
		return TransportInteractions
	}
	return TransportBidi
}

func (m *Model) httpClient() *http.Client {
	if m.opts.httpClient != nil {
		return m.opts.httpClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}
