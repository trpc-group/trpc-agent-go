//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package externalization provides a session.Service wrapper that stores
// supported inline content payloads in artifact storage before session
// persistence and hydrates them on reads.
package externalization

import (
	"trpc.group/trpc-go/trpc-agent-go/artifact"
	internal "trpc.group/trpc-go/trpc-agent-go/internal/session/externalization"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

var (
	// ErrArtifactServiceNil indicates content externalization needed an artifact
	// service but none was configured.
	ErrArtifactServiceNil = internal.ErrArtifactServiceNil
	// ErrInvalidArtifactRef indicates an internal content reference cannot be
	// resolved into a pinned artifact name and version.
	ErrInvalidArtifactRef = internal.ErrInvalidArtifactRef
)

// Config controls session content externalization.
type Config struct {
	// Enabled stores inline images, audio, video and files as artifacts and
	// restores them when reading session history. It defaults to false.
	Enabled bool
}

// Wrap wraps a session service with content externalization and hydration.
//
// When cfg.Enabled is false, Wrap returns inner unchanged. When enabled,
// AppendEvent saves inline content as artifacts and stores references in
// session events. Read APIs restore the content in runtime messages.
// All readers of sessions with video references must support video hydration.
func Wrap(
	inner session.Service,
	artifactService artifact.Service,
	cfg Config,
) session.Service {
	return internal.Wrap(
		inner,
		artifactService,
		internal.Config{Enabled: cfg.Enabled},
	)
}
