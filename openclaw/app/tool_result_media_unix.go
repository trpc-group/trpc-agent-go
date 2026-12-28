//go:build linux || darwin

//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package app

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const sandboxMediaOpenFlags = os.O_RDONLY | unix.O_NONBLOCK

// Go 1.24 lacks Root.Readlink. Resolve only the parent through the pinned
// workspace, then read the final link without following it.
func sandboxMediaLink(root *os.Root, name string) string {
	dir, err := root.OpenFile(filepath.Dir(name), os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return ""
	}
	defer dir.Close()
	var buf [unix.PathMax]byte
	n, err := unix.Readlinkat(int(dir.Fd()), filepath.Base(name), buf[:])
	if err != nil || n == len(buf) {
		return ""
	}
	return string(buf[:n])
}
