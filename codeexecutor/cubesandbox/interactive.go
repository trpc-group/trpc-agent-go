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
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	csdk "github.com/tencentcloud/CubeSandbox/sdk/go"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
)

const (
	defaultInteractiveMaxLines = 20_000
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

	sbx, _, err := r.sandboxAndFiles()
	if err != nil {
		return nil, err
	}

	cwd := ws.Path
	if strings.TrimSpace(spec.Cwd) != "" {
		cwd, err = resolveWorkspacePath(ws.Path, spec.Cwd)
		if err != nil {
			return nil, err
		}
	}

	baseEnv, runDir, outDir := buildWorkspaceEnv(ws.Path)
	cmdLine, err := buildProgramCommandLine(runDir, outDir, cwd, baseEnv, spec.RunProgramSpec, false)
	if err != nil {
		return nil, err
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
		return nil, err
	}

	initialInput := cmdLine + "\n"
	if spec.Stdin != "" {
		initialInput += spec.Stdin
	}
	if err := handle.SendStdin(ctx, []byte(initialInput)); err != nil {
		_ = handle.Disconnect()
		return nil, err
	}

	sess := newPtySession(uuid.NewString(), handle, defaultInteractiveMaxLines)
	sess.startReader()
	return sess, nil
}

type ptySession struct {
	id     string
	handle *csdk.PtyHandle
	doneCh chan struct{}

	mu         sync.Mutex
	started    time.Time
	finished   time.Time
	exitCode   int
	duration   time.Duration
	lineBase   int
	lines      []string
	partial    string
	pollCursor int
	maxLines   int
	output     strings.Builder
	closeOnce  sync.Once
}

func newPtySession(id string, handle *csdk.PtyHandle, maxLines int) *ptySession {
	return &ptySession{
		id:       id,
		handle:   handle,
		doneCh:   make(chan struct{}),
		started:  time.Now(),
		maxLines: maxLines,
	}
}

func (s *ptySession) startReader() {
	go func() {
		defer close(s.doneCh)
		code, _ := s.handle.Wait(func(chunk []byte) {
			s.appendOutput(string(chunk))
		})
		s.mu.Lock()
		s.exitCode = code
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

	s.output.WriteString(chunk)
	text := s.partial + chunk
	parts := strings.Split(text, "\n")
	s.partial = parts[len(parts)-1]
	if len(parts) > 1 {
		s.lines = append(s.lines, parts[:len(parts)-1]...)
		if s.maxLines > 0 && len(s.lines) > s.maxLines {
			drop := len(s.lines) - s.maxLines
			s.lines = append([]string(nil), s.lines[drop:]...)
			s.lineBase += drop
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
	var closeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		running := s.finished.IsZero()
		s.mu.Unlock()

		if running {
			_ = s.Kill(defaultPtyControlTimeout)
		}
		closeErr = s.handle.Disconnect()
		<-s.doneCh
	})
	return closeErr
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
	}
}
