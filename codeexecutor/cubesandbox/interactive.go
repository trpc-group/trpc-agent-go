//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package cubesandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	csdk "github.com/tencentcloud/CubeSandbox/sdk/go"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
)

const (
	defaultInteractiveMaxLines = 20_000
	defaultInteractiveMaxBytes = 4 * 1024 * 1024 // 4 MiB output cap
	defaultPtyRows             = 24
	defaultPtyCols             = 80
	defaultPtyControlTimeout   = 10 * time.Second
)

// Compile-time checks for interactive session interfaces.
var (
	_ codeexecutor.ProgramSession        = (*ptySession)(nil)
	_ codeexecutor.ProgramStateProvider  = (*ptySession)(nil)
	_ codeexecutor.ProgramResultProvider = (*ptySession)(nil)
)

// StartProgram launches an interactive PTY session inside the sandbox
// workspace using CubeSandbox's native Pty API.
func (r *workspaceRuntime) StartProgram(
	ctx context.Context,
	ws codeexecutor.Workspace,
	spec codeexecutor.InteractiveProgramSpec,
) (codeexecutor.ProgramSession, error) {
	if spec.Cmd == "" {
		return nil, errors.New("cubesandbox: command is empty")
	}
	if strings.ContainsRune(spec.Cmd, 0) {
		return nil, errors.New("cubesandbox: command must not contain NUL")
	}
	for _, arg := range spec.Args {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("cubesandbox: program arguments must not contain NUL")
		}
	}

	sbx, files, err := r.sandboxAndFiles()
	if err != nil {
		return nil, err
	}

	cwd, err := resolveWorkspaceDir(ws.Path, spec.Cwd)
	if err != nil {
		return nil, err
	}

	baseEnv, runDir, outDir := buildWorkspaceEnv(ws.Path)
	cmdLine, err := buildProgramCommandLine(runDir, outDir, cwd, baseEnv, spec.RunProgramSpec, "", false)
	if err != nil {
		return nil, err
	}

	// Write the launch command to a script file so interactive bash Readline
	// cannot mangle TABs or control characters in command arguments.
	if err := ensureParentDir(ctx, files, runDir, nil); err != nil {
		return nil, err
	}
	launchScriptPath := path.Join(runDir, ".pty_launch.sh")
	launchScript := fmt.Sprintf("#!/bin/sh\nrm -f -- %s\n%s\n", shellQuote(launchScriptPath), cmdLine)
	if err := files.Write(ctx, launchScriptPath, []byte(launchScript)); err != nil {
		return nil, fmt.Errorf("cubesandbox: write pty launch script: %w", err)
	}

	ptyOpts := csdk.PtyCreateOptions{
		User:    r.ce.user,
		Cwd:     ws.Path,
		Timeout: spec.Timeout,
	}
	if !spec.CleanEnv {
		ptyOpts.Envs = make(map[string]string, len(baseEnv)+len(spec.Env))
		for k, v := range baseEnv {
			ptyOpts.Envs[k] = v
		}
		for k, v := range spec.Env {
			ptyOpts.Envs[k] = v
		}
	}

	handle, err := sbx.Pty().Create(ctx, csdk.PtySize{
		Rows: defaultPtyRows,
		Cols: defaultPtyCols,
	}, ptyOpts)
	if err != nil {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = files.Remove(rmCtx, launchScriptPath)
		rmCancel()
		return nil, err
	}

	initialInput := "exec /bin/sh " + shellQuote(launchScriptPath) + "\n"
	if spec.Stdin != "" {
		initialInput += spec.Stdin
	}
	if err := handle.SendStdin(ctx, []byte(initialInput)); err != nil {
		killCtx, killCancel := context.WithTimeout(context.Background(), defaultPtyControlTimeout)
		_, _ = handle.Kill(killCtx)
		killCancel()
		_ = handle.Disconnect()
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = files.Remove(rmCtx, launchScriptPath)
		rmCancel()
		return nil, err
	}

	sess := newPtySession(uuid.NewString(), handle, defaultInteractiveMaxLines, defaultInteractiveMaxBytes)
	sess.startReader()
	return sess, nil
}

type ptySession struct {
	id     string
	handle *csdk.PtyHandle
	doneCh chan struct{}

	mu            sync.Mutex
	started       time.Time
	finished      time.Time
	processExited bool
	exitCode      int
	timedOut      bool
	waitErr       error
	duration      time.Duration
	lineBase      int
	lines         []string
	lineBytes     int
	partial       string
	pollCursor    int
	maxLines      int
	maxBytes      int
	output        strings.Builder
	truncated     bool
}

func newPtySession(id string, handle *csdk.PtyHandle, maxLines, maxBytes int) *ptySession {
	return &ptySession{
		id:       id,
		handle:   handle,
		doneCh:   make(chan struct{}),
		started:  time.Now(),
		maxLines: maxLines,
		maxBytes: maxBytes,
	}
}

func (s *ptySession) startReader() {
	go func() {
		defer close(s.doneCh)
		code, err := s.handle.Wait(func(chunk []byte) {
			s.appendOutput(string(chunk))
		})
		actualCode, exited := s.handle.ExitCode()
		s.mu.Lock()
		s.processExited = exited
		if exited {
			s.exitCode = actualCode
		} else if err != nil {
			s.exitCode = -1
		} else {
			s.exitCode = code
		}
		s.waitErr = err
		if err != nil {
			msg := strings.ToLower(err.Error())
			if errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timeout") || strings.Contains(msg, "idle") {
				s.timedOut = true
			}
		}
		s.finished = time.Now()
		s.duration = s.finished.Sub(s.started)
		s.mu.Unlock()
	}()
}

func (s *ptySession) appendOutput(chunk string) {
	if chunk == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.maxBytes > 0 {
		remaining := s.maxBytes - s.output.Len()
		if remaining <= 0 {
			s.truncated = true
		} else if len(chunk) > remaining {
			s.output.WriteString(chunk[:remaining])
			s.truncated = true
		} else {
			s.output.WriteString(chunk)
		}
	} else {
		s.output.WriteString(chunk)
	}

	text := s.partial + chunk
	parts := strings.Split(text, "\n")
	s.partial = parts[len(parts)-1]
	if s.maxBytes > 0 && len(s.partial) > s.maxBytes {
		s.partial = s.partial[len(s.partial)-s.maxBytes:]
		s.truncated = true
	}
	if len(parts) > 1 {
		for _, line := range parts[:len(parts)-1] {
			if s.maxBytes > 0 && len(line) > s.maxBytes {
				line = line[:s.maxBytes]
				s.truncated = true
			}
			s.lines = append(s.lines, line)
			s.lineBytes += len(line)
		}
		if s.maxLines > 0 && len(s.lines) > s.maxLines {
			drop := len(s.lines) - s.maxLines
			for _, dropped := range s.lines[:drop] {
				s.lineBytes -= len(dropped)
			}
			s.lines = append([]string(nil), s.lines[drop:]...)
			s.lineBase += drop
		}
		for s.maxBytes > 0 && s.lineBytes > s.maxBytes && len(s.lines) > 1 {
			s.lineBytes -= len(s.lines[0])
			s.lines = s.lines[1:]
			s.lineBase++
			s.truncated = true
		}
	}
}

func (s *ptySession) ID() string { return s.id }

func (s *ptySession) Poll(limit *int) codeexecutor.ProgramPoll {
	s.mu.Lock()
	defer s.mu.Unlock()

	start := s.pollCursor
	if start < s.lineBase {
		start = s.lineBase
		s.pollCursor = start
	}
	end := s.lineBase + len(s.lines)
	if limit != nil && *limit > 0 {
		if want := start + *limit; want < end {
			end = want
		}
	}

	from := start - s.lineBase
	to := end - s.lineBase
	out := strings.Join(s.lines[from:to], "\n")
	if end == s.lineBase+len(s.lines) && s.partial != "" {
		if out != "" {
			out += "\n"
		}
		out += s.partial
	}
	s.pollCursor = end

	res := codeexecutor.ProgramPoll{
		Output:     out,
		Offset:     start,
		NextOffset: end,
	}
	if s.finished.IsZero() {
		res.Status = codeexecutor.ProgramStatusRunning
		return res
	}
	res.Status = codeexecutor.ProgramStatusExited
	code := s.exitCode
	res.ExitCode = &code
	return res
}

func (s *ptySession) Log(offset *int, limit *int) codeexecutor.ProgramLog {
	s.mu.Lock()
	defer s.mu.Unlock()

	start := s.lineBase
	end := s.lineBase + len(s.lines)
	if offset != nil {
		start = *offset
	}
	if start < s.lineBase {
		start = s.lineBase
	}
	if start > end {
		start = end
	}
	if limit != nil && *limit > 0 {
		if want := start + *limit; want < end {
			end = want
		}
	}

	from := start - s.lineBase
	to := end - s.lineBase
	out := strings.Join(s.lines[from:to], "\n")
	if end == s.lineBase+len(s.lines) && s.partial != "" {
		if out != "" {
			out += "\n"
		}
		out += s.partial
	}
	return codeexecutor.ProgramLog{
		Output:     out,
		Offset:     start,
		NextOffset: end,
	}
}

func (s *ptySession) Write(data string, newline bool) error {
	if newline {
		data += "\n"
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultPtyControlTimeout)
	defer cancel()
	return s.handle.SendStdin(ctx, []byte(data))
}

func (s *ptySession) Kill(grace time.Duration) error {
	timeout := defaultPtyControlTimeout
	if grace > timeout {
		timeout = grace
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err := s.handle.Kill(ctx)
	return err
}

func (s *ptySession) Close() error {
	s.mu.Lock()
	exited := s.processExited
	s.mu.Unlock()

	var killErr error
	if !exited {
		killErr = s.Kill(defaultPtyControlTimeout)
	}
	discErr := s.handle.Disconnect()
	<-s.doneCh
	return errors.Join(killErr, discErr)
}

func (s *ptySession) State() codeexecutor.ProgramState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished.IsZero() {
		return codeexecutor.ProgramState{Status: codeexecutor.ProgramStatusRunning}
	}
	code := s.exitCode
	return codeexecutor.ProgramState{
		Status:   codeexecutor.ProgramStatusExited,
		ExitCode: &code,
	}
}

func (s *ptySession) RunResult() codeexecutor.RunResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	dur := s.duration
	if s.finished.IsZero() {
		dur = time.Since(s.started)
	}
	return codeexecutor.RunResult{
		Stdout:   s.output.String(),
		ExitCode: s.exitCode,
		Duration: dur,
		TimedOut: s.timedOut,
	}
}
