//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package realtime

import (
	"context"
	"net/http"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

const (
	defaultPathPrefix      = "/v1/realtime"
	defaultMaxMessageBytes = 16 * 1024 * 1024
	defaultDialTimeout     = 30 * time.Second
	defaultWriteTimeout    = 15 * time.Second
)

// AuthFunc authenticates an incoming HTTP/WebSocket request and returns the
// caller's userID. Returning a non-nil error rejects the request with HTTP 401.
type AuthFunc func(r *http.Request) (userID string, err error)

// ProxyTargetFunc resolves the upstream WebSocket URL and headers for a Proxy
// Mode request while keeping provider credentials strictly server-side.
type ProxyTargetFunc func(ctx context.Context, r *http.Request) (wsURL string, headers http.Header, err error)

// SessionConfigBuilder customizes the live.RunConfig for each Bridge Mode WebSocket session.
type SessionConfigBuilder func(r *http.Request, userID, sessionID string) live.RunConfig

// Option configures a realtime Server.
type Option func(*options)

type options struct {
	liveRunner      runner.LiveRunner
	negotiator      live.WebRTCNegotiator
	proxyTarget     ProxyTargetFunc
	authFunc        AuthFunc
	originPatterns  []string
	pathPrefix      string
	maxMessageBytes int64
	defaultRunCfg   live.RunConfig
	configBuilder   SessionConfigBuilder
	dialTimeout     time.Duration
	writeTimeout    time.Duration
	httpClient      *http.Client
}

// WithLiveRunner enables Bridge Mode backed by the given runner.LiveRunner.
func WithLiveRunner(r runner.LiveRunner) Option {
	return func(o *options) {
		o.liveRunner = r
	}
}

// WithWebRTCNegotiator enables the /client_secrets and /sdp WebRTC control-plane endpoints.
func WithWebRTCNegotiator(n live.WebRTCNegotiator) Option {
	return func(o *options) {
		o.negotiator = n
	}
}

// WithProxyTarget enables WebSocket Proxy Mode when no LiveRunner is configured
// (or on a dedicated proxy server instance).
func WithProxyTarget(fn ProxyTargetFunc) Option {
	return func(o *options) {
		o.proxyTarget = fn
	}
}

// WithAuthFunc installs request authentication for WebSocket and control-plane endpoints.
func WithAuthFunc(fn AuthFunc) Option {
	return func(o *options) {
		o.authFunc = fn
	}
}

// WithOriginPatterns restricts browser WebSocket Origin headers to matching patterns
// (for example, "https://app.example.com" or "*.example.com"). Requests without an
// Origin header (such as server-to-server Go clients) remain accepted by default.
func WithOriginPatterns(patterns ...string) Option {
	return func(o *options) {
		o.originPatterns = append([]string(nil), patterns...)
	}
}

// WithPathPrefix sets the base HTTP route prefix (default "/v1/realtime").
func WithPathPrefix(prefix string) Option {
	return func(o *options) {
		prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
		if prefix == "" {
			prefix = defaultPathPrefix
		}
		if !strings.HasPrefix(prefix, "/") {
			prefix = "/" + prefix
		}
		o.pathPrefix = prefix
	}
}

// WithMaxMessageBytes sets the maximum allowed WebSocket message size in bytes (default 16 MiB).
func WithMaxMessageBytes(limit int64) Option {
	return func(o *options) {
		if limit > 0 {
			o.maxMessageBytes = limit
		}
	}
}

// WithDefaultRunConfig sets the base live.RunConfig used by Bridge Mode sessions.
func WithDefaultRunConfig(cfg live.RunConfig) Option {
	return func(o *options) {
		o.defaultRunCfg = cfg
	}
}

// WithSessionConfigBuilder installs a per-connection live.RunConfig builder for Bridge Mode.
func WithSessionConfigBuilder(fn SessionConfigBuilder) Option {
	return func(o *options) {
		o.configBuilder = fn
	}
}

// WithDialTimeout sets the upstream dial timeout for Proxy Mode (default 30s).
func WithDialTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.dialTimeout = d
		}
	}
}

// WithWriteTimeout sets the per-frame WebSocket write deadline (default 15s).
func WithWriteTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.writeTimeout = d
		}
	}
}

// WithUpstreamHTTPClient sets the HTTP client used by Proxy Mode when dialing upstream WebSockets.
func WithUpstreamHTTPClient(c *http.Client) Option {
	return func(o *options) {
		o.httpClient = c
	}
}
