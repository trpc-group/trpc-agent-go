//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package realtime exposes HTTP/WebSocket endpoints and a WebRTC control plane
// for bidirectional audio/video agent sessions powered by trpc-agent-go.
//
// Three operating modes are supported on one lightweight server with zero media
// forwarding dependencies:
//   - Bridge Mode: accepts OpenAI-Realtime-compatible WebSocket clients
//     (including 1 FPS video frames) and drives runner.LiveRunner with full
//     tool execution, dual-layer delegation, barge-in truncation, and session
//     transcript persistence.
//   - Proxy Mode: securely relays WebSocket frames between clients and an
//     upstream real-time provider while keeping provider credentials on the server.
//   - WebRTC Control Plane: mints ephemeral client secrets and negotiates SDP
//     offers/answers via live.WebRTCNegotiator so browsers can connect directly
//     to provider WebRTC media edges without ever exposing API keys.
package realtime
