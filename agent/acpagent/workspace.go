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
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// SessionWorkspace identifies the authorized project data used by an ACP Session.
// Multiple Sessions may share a workspace and execute concurrently.
// Its zero value is invalid as a resolver result.
type SessionWorkspace struct {
	// ID is the stable identity of the project data, independent of the process
	// or a temporary runtime instance. The default resolver uses Scope identity;
	// a custom resolver can use a data version to detect replacement at the
	// same path. Changing ID rejects an existing binding.
	ID string
	// WorkDir is the absolute directory visible to the ACP Server. It is
	// cleaned before use and persisted together with ID. A change to either
	// field rejects reuse or restoration of an existing binding.
	WorkDir string
}

func (a *ACPAgent) resolveSessionWorkspace(
	ctx context.Context,
	key session.Key,
) (SessionWorkspace, error) {
	if err := ctx.Err(); err != nil {
		return SessionWorkspace{}, err
	}
	var workspace SessionWorkspace
	var err error
	if a.sessionWorkDirResolver == nil {
		workspace, err = a.defaultSessionWorkspace(ctx, key)
	} else {
		workspace, err = a.sessionWorkDirResolver(ctx, key)
	}
	if err != nil {
		return SessionWorkspace{}, fmt.Errorf("acpagent: resolve session workspace: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return SessionWorkspace{}, err
	}
	if strings.TrimSpace(workspace.ID) == "" || strings.ContainsRune(workspace.ID, '\x00') {
		return SessionWorkspace{}, errors.New("acpagent: workspace id must be nonempty and contain no nul")
	}
	if !filepath.IsAbs(workspace.WorkDir) || strings.ContainsRune(workspace.WorkDir, '\x00') {
		return SessionWorkspace{}, errors.New("acpagent: workspace working directory must be absolute and contain no nul")
	}
	workspace.WorkDir = filepath.Clean(workspace.WorkDir)
	return workspace, nil
}

func (a *ACPAgent) defaultSessionWorkspace(
	ctx context.Context,
	key session.Key,
) (SessionWorkspace, error) {
	if err := key.CheckUserKey(); err != nil {
		return SessionWorkspace{}, fmt.Errorf("invalid workspace scope: %w", err)
	}
	prefix := a.config.WorkDirPrefix
	if !filepath.IsAbs(prefix) {
		return SessionWorkspace{}, errors.New("work directory prefix must be absolute")
	}
	if err := os.MkdirAll(prefix, 0o700); err != nil {
		return SessionWorkspace{}, fmt.Errorf("create workspace prefix: %w", err)
	}
	prefix, err := filepath.EvalSymlinks(prefix)
	if err != nil {
		return SessionWorkspace{}, fmt.Errorf("resolve workspace prefix: %w", err)
	}
	// Length framing keeps arbitrary identity strings unambiguous. Hashing
	// prevents identity data or path separators from becoming directory names.
	scope := fmt.Sprintf("%d:%s%d:%s", len(key.AppName), key.AppName, len(key.UserID), key.UserID)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(scope)))
	workDir := filepath.Join(prefix, id)
	if err := os.Mkdir(workDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return SessionWorkspace{}, fmt.Errorf("create scope workspace: %w", err)
	}
	info, err := os.Lstat(workDir)
	if err != nil {
		return SessionWorkspace{}, fmt.Errorf("inspect scope workspace: %w", err)
	}
	if !info.IsDir() {
		return SessionWorkspace{}, errors.New("scope workspace must be a directory, not a symbolic link or file")
	}
	if err := ctx.Err(); err != nil {
		return SessionWorkspace{}, err
	}
	return SessionWorkspace{ID: id, WorkDir: workDir}, nil
}

// validateRecoveryWorkspace prevents the default resolver from recreating an
// empty project directory for an existing binding. Custom resolvers own data
// availability and recovery checks for their workspaces.
func (a *ACPAgent) validateRecoveryWorkspace(target *session.Session) error {
	if a.sessionWorkDirResolver != nil {
		return nil
	}
	workDir, _ := target.GetState(newACPSessionStateKeys(a.config.Name).workspaceWorkDir)
	if len(workDir) == 0 {
		return nil
	}
	info, err := os.Lstat(string(workDir))
	if err != nil {
		return fmt.Errorf("acpagent: restore workspace directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("acpagent: existing workspace must be a directory, not a symbolic link or file")
	}
	return nil
}

func (a *ACPAgent) validateSessionWorkspace(
	target *session.Session,
	binding *acpSession,
	workspace SessionWorkspace,
) error {
	if binding != nil && binding.workspace != workspace {
		return errors.New("acpagent: session workspace conflicts with local binding")
	}
	keys := newACPSessionStateKeys(a.config.Name)
	id, _ := target.GetState(keys.sessionID)
	workspaceID, _ := target.GetState(keys.workspaceID)
	workDir, _ := target.GetState(keys.workspaceWorkDir)
	if len(id) == 0 && len(workspaceID) == 0 && len(workDir) == 0 {
		return nil
	}
	if len(workspaceID) == 0 || len(workDir) == 0 {
		return errors.New("acpagent: persisted session binding has no workspace metadata")
	}
	if string(workspaceID) != workspace.ID || string(workDir) != workspace.WorkDir {
		return errors.New("acpagent: session workspace conflicts with persisted binding")
	}
	return nil
}

func (a *ACPAgent) validatePromptWorkspace(
	ctx context.Context,
	invocation *agent.Invocation,
	binding *acpSession,
) error {
	if err := a.validateRecoveryWorkspace(invocation.Session); err != nil {
		return err
	}
	workspace, err := a.resolveSessionWorkspace(ctx, binding.key)
	if err != nil {
		return err
	}
	return a.validateSessionWorkspace(invocation.Session, binding, workspace)
}
