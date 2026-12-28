//go:build !linux && !darwin

//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package app

import "os"

const sandboxMediaOpenFlags = os.O_RDONLY

// Leave absolute links disabled on platforms without a sandbox backend.
func sandboxMediaLink(*os.Root, string) string {
	return ""
}
