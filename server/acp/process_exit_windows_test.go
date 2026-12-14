//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

//go:build windows

package acp

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func processExitCheckSupported() bool {
	return false
}

func processHasExited(*os.Process) bool {
	return false
}

func TestProcessExitCheckUnsupported(t *testing.T) {
	require.False(t, processExitCheckSupported())
}
