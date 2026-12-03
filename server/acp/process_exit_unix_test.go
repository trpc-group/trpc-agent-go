//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

//go:build !windows

package acp

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const processExitHelperEnv = "ACP_TEST_PROCESS_EXIT_HELPER"

func processExitCheckSupported() bool {
	return true
}

func processHasExited(process *os.Process) bool {
	return process.Signal(syscall.Signal(0)) != nil
}

func TestProcessHasExited(t *testing.T) {
	command := exec.Command(os.Args[0], "-test.run=^TestProcessExitHelper$")
	command.Env = append(os.Environ(), processExitHelperEnv+"=1")
	require.NoError(t, command.Start())
	process := command.Process
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})

	require.False(t, processHasExited(process))
	require.NoError(t, process.Kill())
	require.Error(t, command.Wait())
	exitedProcess, err := os.FindProcess(process.Pid)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return processHasExited(exitedProcess)
	}, time.Second, 10*time.Millisecond)
}

func TestProcessExitHelper(t *testing.T) {
	if os.Getenv(processExitHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	time.Sleep(30 * time.Second)
}
