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

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// Model establishes bidirectional real-time audio/video sessions.
type Model interface {
	// Connect opens a stateful bidirectional real-time session with the provider.
	// Returning nil error implies handshake and initial session setup succeeded.
	Connect(ctx context.Context, cfg *SessionConfig) (Session, error)
	// Info returns basic provider/model metadata.
	Info() model.Info
	// Capabilities returns the declared real-time feature matrix of this model.
	Capabilities() Capabilities
}

// Session represents one active full-duplex connection to a real-time model.
// Implementations must be safe for concurrent Send, UpdateSession, Recv, and Close calls.
type Session interface {
	// Send transmits one real-time input payload to the model.
	Send(ctx context.Context, in Input) error
	// Recv blocks until the next event arrives, ctx is canceled, or the session closes.
	// Returning io.EOF or ErrSessionClosed indicates clean termination.
	Recv(ctx context.Context) (*Event, error)
	// UpdateSession mutates supported live session parameters in place.
	UpdateSession(ctx context.Context, patch SessionPatch) error
	// Close terminates the session and releases all goroutines and network resources.
	// Close must be idempotent.
	Close() error
}

// WebRTCNegotiator is an optional capability implemented by live models that
// support backend-brokered WebRTC ephemeral credentials and SDP exchange.
type WebRTCNegotiator interface {
	// CreateClientSecret mints a short-lived client credential without exposing long-lived API keys.
	CreateClientSecret(ctx context.Context, cfg *SessionConfig) (*ClientSecret, error)
	// NegotiateSDP exchanges a client WebRTC SDP offer for the provider's SDP answer.
	NegotiateSDP(ctx context.Context, req *SDPRequest) (*SDPResponse, error)
}

// DelegationTarget abstracts a backend agent runner invoked asynchronously by
// LiveRunner in dual-layer Voice Concierge / client delegation mode.
//
// Keeping this small consumer-oriented interface in package live avoids an
// import cycle between package live and package runner.
type DelegationTarget interface {
	// RunDelegated starts an asynchronous backend run and streams standard framework events.
	RunDelegated(
		ctx context.Context,
		userID string,
		sessionID string,
		requestID string,
		agentName string,
		message model.Message,
	) (<-chan *event.Event, error)
	// SteerDelegated enqueues a mid-run steering message for an active delegated request.
	SteerDelegated(requestID string, message model.Message) error
	// CancelDelegated cancels an active delegated request by request ID.
	CancelDelegated(requestID string) bool
}
