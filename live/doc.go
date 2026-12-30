//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package live defines provider-agnostic contracts and media utilities for
// full-duplex bidirectional audio and video streaming sessions.
//
// Package live stays strictly in the root module with zero third-party
// transport dependencies so that runner, model adapters, and servers can share
// one stable contract while keeping WebSocket and vendor SDK dependencies in
// independent submodules.
package live
