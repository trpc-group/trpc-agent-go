//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

type processConfig struct {
	// Name is the agent name reported to the framework and used for state namespacing.
	Name string
	// Description is the optional agent description reported to the framework.
	Description string
	// Command is the executable used to start the ACP agent.
	Command string
	// Args are passed to Command without shell expansion.
	Args []string
	// Env contains additional process environment entries in KEY=VALUE form.
	Env []string
	// WorkDirPrefix is the absolute parent of Scope workspace directories.
	// The shared ACP process starts here; Sessions use a generated child
	// directory for their (AppName, UserID) Scope.
	WorkDirPrefix string
	// InitializeTimeout bounds process initialization.
	InitializeTimeout time.Duration
}

func (c processConfig) validate() error {
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("acpagent: name is required")
	}
	if strings.TrimSpace(c.Command) == "" {
		return errors.New("acpagent: command is required")
	}
	if strings.ContainsRune(c.Command, '\x00') {
		return errors.New("acpagent: command contains a NUL byte")
	}
	for i, arg := range c.Args {
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("acpagent: arg %d contains a NUL byte", i)
		}
	}
	if c.WorkDirPrefix == "" {
		return errors.New("acpagent: work directory prefix is required")
	}
	if strings.ContainsRune(c.WorkDirPrefix, '\x00') {
		return errors.New("acpagent: work directory prefix contains a NUL byte")
	}
	if !filepath.IsAbs(c.WorkDirPrefix) {
		return fmt.Errorf("acpagent: work directory prefix must be absolute: %q", c.WorkDirPrefix)
	}
	if c.InitializeTimeout <= 0 {
		return errors.New("acpagent: initialize timeout must be positive")
	}
	for i, entry := range c.Env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			return fmt.Errorf("acpagent: env entry %d must use KEY=VALUE", i)
		}
		if key == "" {
			return fmt.Errorf("acpagent: env entry %d has an empty key", i)
		}
		if strings.ContainsRune(key, '\x00') || strings.ContainsRune(entry[len(key)+1:], '\x00') {
			return fmt.Errorf("acpagent: env entry %d contains a NUL byte", i)
		}
	}
	return nil
}

func (c processConfig) clone() processConfig {
	c.Args = append([]string(nil), c.Args...)
	c.Env = append([]string(nil), c.Env...)
	return c
}
