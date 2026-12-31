//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package live provides Google Gemini bidirectional audio/video live streaming
// adapters implementing trpc-agent-go/live.Model and live.WebRTCNegotiator.
//
// It supports both:
//   - BidiGenerateContent WebSocket (AI Studio and Vertex AI, e.g., gemini-4-live, gemini-live-1)
//   - Live Interactions API (/v1beta/interactions + ephemeral auth_tokens + WS / WebRTC,
//     e.g., gemini-live-1 and full-duplex gemini-live-duplex-1).
package live
