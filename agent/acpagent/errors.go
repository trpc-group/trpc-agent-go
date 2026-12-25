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
)

// Session error codes are exposed through ErrorCode() string on returned errors
// and ResponseError.Code on ACP terminal events. Use errors.As to inspect the
// returned error's code. They classify failures without triggering retries or
// replacing the original Session.
const (
	// ErrorCodeSessionUnknown indicates that resume or load rejected the original
	// ACP Session ID as unknown. The binding is retained without a replacement.
	ErrorCodeSessionUnknown = "acp_session_unknown"
	// ErrorCodeSessionRecoveryUnsupported indicates that neither resume nor load
	// is advertised for restoring an existing ACP Session.
	ErrorCodeSessionRecoveryUnsupported = "acp_session_recovery_unsupported"
	// ErrorCodeSessionRecoveryFailed indicates another resume or load failure,
	// including authentication and metadata errors. It does not imply retryability.
	ErrorCodeSessionRecoveryFailed = "acp_session_recovery_failed"
	// ErrorCodeSessionLaunchMismatch indicates that an existing binding's launch
	// fingerprint is missing or differs from the configured process.
	ErrorCodeSessionLaunchMismatch = "acp_session_launch_mismatch"
)

// sessionError preserves the cause for errors.Is/As and supplies the ACP
// classification for returned errors and ACP terminal events.
type sessionError struct {
	code string
	err  error
}

func (e *sessionError) Error() string { return e.err.Error() }

func (e *sessionError) Unwrap() error { return e.err }

func (e *sessionError) ErrorCode() string { return e.code }

func sessionRecoveryFailure(err error) error {
	code := ErrorCodeSessionRecoveryFailed
	var rpcErr *sessionRPCError
	switch {
	case errors.Is(err, ErrSessionRecoveryUnsupported):
		code = ErrorCodeSessionRecoveryUnsupported
	case errors.As(err, &rpcErr) &&
		(rpcErr.Operation == sessionAcquisitionResume || rpcErr.Operation == sessionAcquisitionLoad) &&
		isUnknownSessionError(rpcErr.Err):
		code = ErrorCodeSessionUnknown
	}
	return &sessionError{
		code: code,
		err:  fmt.Errorf("acpagent: restore session: %w", err),
	}
}
