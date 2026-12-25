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
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	acpsdk "github.com/coder/acp-go-sdk"
)

const (
	authRequiredErrorCode = -32000
	authSingleflightKey   = "authenticate"
)

var (
	errNoAdvertisedAuthMethods = errors.New("acpagent: authentication required without supported methods")
	errAuthMethodRequired      = errors.New("acpagent: authentication method ID is required")
	errAuthMethodNotFound      = errors.New("acpagent: authentication method is not advertised")
	errTerminalAuthHandler     = errors.New("acpagent: terminal authentication handler is required")
	errSessionAuthOperation    = errors.New("acpagent: unsupported session authentication operation")
)

type sessionAcquisitionOperation string

const (
	sessionAcquisitionNew    sessionAcquisitionOperation = "session/new"
	sessionAcquisitionLoad   sessionAcquisitionOperation = "session/load"
	sessionAcquisitionResume sessionAcquisitionOperation = "session/resume"
)

type sessionRPCError struct {
	Operation sessionAcquisitionOperation
	Err       error
}

func (e *sessionRPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("acpagent: %s RPC: %v", e.Operation, e.Err)
}

func (e *sessionRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (m *connectionManager) withSessionAuthentication(
	ctx context.Context,
	process *processConnection,
	operation sessionAcquisitionOperation,
	run func(context.Context) error,
) error {
	if !operation.valid() {
		return errSessionAuthOperation
	}
	if process == nil {
		return errProcessDone
	}
	if run == nil {
		return errors.New("acpagent: session acquisition operation is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	err := run(ctx)
	if err == nil {
		return nil
	}
	required, ok := authenticationRequiredError(
		string(operation),
		process.agentDescriptor.authMethods,
		err,
	)
	if !ok {
		return err
	}
	debugContext(
		ctx,
		"acpagent: authentication required",
		append(
			append(
				processLogFields(process),
				"operation", string(operation),
				"method_count", len(required.Methods),
			),
			authMethodLogFields(required.Methods)...,
		)...,
	)
	if len(required.Methods) == 0 {
		warnContext(
			ctx,
			"acpagent: authentication required without advertised methods",
			append(processLogFields(process), "operation", string(operation))...,
		)
		return errors.Join(required, errNoAdvertisedAuthMethods)
	}
	if m.authSelector == nil {
		warnContext(
			ctx,
			"acpagent: authentication required without a selector",
			append(processLogFields(process), "operation", string(operation))...,
		)
		return required
	}
	challenge := AuthChallenge{
		Methods: cloneAuthMethods(required.Methods),
	}
	if err := m.authenticateWithMeta(ctx, process, string(operation), challenge); err != nil {
		return err
	}

	debugContext(
		ctx,
		"acpagent: retrying operation after authentication",
		append(processLogFields(process), "operation", string(operation))...,
	)
	if err := run(ctx); err != nil {
		if retryRequired, ok := authenticationRequiredError(
			string(operation),
			process.agentDescriptor.authMethods,
			err,
		); ok {
			warnContext(
				ctx,
				"acpagent: operation still requires authentication after retry",
				append(processLogFields(process), "operation", string(operation), "error", err)...,
			)
			return retryRequired
		}
		return err
	}
	return nil
}

func (m *connectionManager) authenticate(
	ctx context.Context,
	process *processConnection,
	challenge AuthChallenge,
) error {
	return m.authenticateWithMeta(ctx, process, "", challenge)
}

func (m *connectionManager) authenticateWithMeta(
	ctx context.Context,
	process *processConnection,
	operation string,
	challenge AuthChallenge,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	result := process.authGroup.DoChan(authSingleflightKey, func() (any, error) {
		// Keep the shared flight independent of a waiter's cancellation while
		// retaining the shared acquisition deadline.
		authCtx, cancel := mergeContexts(context.WithoutCancel(ctx), process.ctx)
		defer cancel()
		if deadline, ok := ctx.Deadline(); ok {
			deadlineCtx, cancelDeadline := context.WithDeadline(authCtx, deadline)
			defer cancelDeadline()
			authCtx = deadlineCtx
		}
		stopInterrupt := m.interruptStalledOperation(authCtx, process)
		defer stopInterrupt()
		return nil, m.performAgentAuthenticationWithMeta(authCtx, process, operation, challenge)
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-result:
		return result.Err
	}
}

func (m *connectionManager) performAgentAuthentication(
	ctx context.Context,
	process *processConnection,
	challenge AuthChallenge,
) error {
	return m.performAgentAuthenticationWithMeta(ctx, process, "", challenge)
}

func (m *connectionManager) performAgentAuthenticationWithMeta(
	ctx context.Context,
	process *processConnection,
	operation string,
	challenge AuthChallenge,
) error {
	advertisedMethods := cloneAuthMethods(challenge.Methods)
	selection, err := m.authSelector.SelectAuthMethod(ctx, AuthChallenge{
		Methods: cloneAuthMethods(advertisedMethods),
	})
	if err != nil {
		err = fmt.Errorf("acpagent: select authentication method: %w", err)
		errorContext(
			ctx,
			"acpagent: select authentication method failed",
			append(processLogFields(process), "operation", operation, "error", err)...,
		)
		return err
	}
	if selection.MethodID == "" {
		warnContext(
			ctx,
			"acpagent: authentication selector returned an empty method id",
			append(processLogFields(process), "operation", operation)...,
		)
		return errAuthMethodRequired
	}
	method, ok := findAuthMethod(advertisedMethods, selection.MethodID)
	if !ok {
		err = fmt.Errorf("%w: %q", errAuthMethodNotFound, selection.MethodID)
		warnContext(
			ctx,
			"acpagent: selected authentication method was not advertised",
			append(
				processLogFields(process),
				"operation", operation,
				"method_id", selection.MethodID,
				"error", err,
			)...,
		)
		return err
	}
	infoContext(
		ctx,
		"acpagent: selected authentication method",
		append(
			processLogFields(process),
			"operation", operation,
			"method_id", method.ID,
			"method_type", method.Type,
		)...,
	)
	switch method.Type {
	case AuthMethodTypeAgent:
		call := metaCallForProcess()
		providerMeta, err := m.providerMeta(
			ctx,
			call,
			MetaOperationAuthenticate,
			MetaTargetRequest,
		)
		if err != nil {
			return err
		}
		response, err := process.connection.Authenticate(ctx, acpsdk.AuthenticateRequest{
			MethodId: acpsdk.AuthMethodId(selection.MethodID),
			Meta:     mergeMeta(providerMeta, selection.Meta),
		})
		if err != nil {
			err = fmt.Errorf("acpagent: authenticate: %w", err)
			fields := append(
				processLogFields(process),
				"operation", operation,
				"method_id", method.ID,
			)
			fields = append(fields, rpcErrorCodeLogFields(err)...)
			errorContext(
				ctx,
				"acpagent: agent authentication request failed",
				fields...,
			)
			return err
		}
		m.observerMeta(
			ctx,
			call,
			MetaOperationAuthenticate,
			MetaSourceResponse,
			response.Meta,
		)
		infoContext(
			ctx,
			"acpagent: agent authentication completed",
			append(
				processLogFields(process),
				"operation", operation,
				"method_id", method.ID,
			)...,
		)
		return nil
	case AuthMethodTypeTerminal:
		if m.terminalAuthHandler == nil {
			return errTerminalAuthHandler
		}
		terminalEnv, err := terminalAuthEnv(method.Env)
		if err != nil {
			return err
		}
		envOverrides := append(
			append([]string(nil), m.config.Env...),
			terminalEnv...,
		)
		request := TerminalAuthRequest{
			Method:  method,
			Command: m.config.Command,
			Args: append(
				append([]string(nil), m.config.Args...),
				method.Args...,
			),
			Env:     mergeEnvironment(os.Environ(), envOverrides),
			WorkDir: m.config.WorkDirPrefix,
			Meta:    mergeMeta(method.Meta, selection.Meta),
		}
		if err := m.terminalAuthHandler.RunTerminalAuth(ctx, request); err != nil {
			return fmt.Errorf("acpagent: terminal authentication: %w", err)
		}
		infoContext(
			ctx,
			"acpagent: terminal authentication completed",
			append(
				processLogFields(process),
				"operation", operation,
				"method_id", method.ID,
			)...,
		)
		return nil
	default:
		err := fmt.Errorf("acpagent: unsupported authentication method type %q", method.Type)
		warnContext(
			ctx,
			"acpagent: unsupported authentication method type",
			append(
				processLogFields(process),
				"operation", operation,
				"method_id", method.ID,
				"method_type", method.Type,
				"error", err,
			)...,
		)
		return err
	}
}

func authenticationRequiredError(
	operation string,
	rawMethods []acpsdk.AuthMethod,
	err error,
) (*AuthRequiredError, bool) {
	var rpcErr *sessionRPCError
	if !errors.As(err, &rpcErr) ||
		rpcErr == nil ||
		string(rpcErr.Operation) != operation {
		return nil, false
	}
	var requestErr *acpsdk.RequestError
	if !errors.As(rpcErr, &requestErr) || requestErr.Code != authRequiredErrorCode {
		return nil, false
	}
	return &AuthRequiredError{
		Operation: operation,
		Methods:   advertisedAuthMethods(rawMethods),
		Data:      requestErr.Data,
		Err:       err,
	}, true
}

func advertisedAuthMethods(rawMethods []acpsdk.AuthMethod) []AuthMethod {
	methods := make([]AuthMethod, 0, len(rawMethods))
	for _, raw := range rawMethods {
		switch {
		case raw.Agent != nil:
			methods = append(methods, AuthMethod{
				ID:          string(raw.Agent.Id),
				Name:        raw.Agent.Name,
				Description: stringValue(raw.Agent.Description),
				Type:        AuthMethodTypeAgent,
				Meta:        cloneMeta(raw.Agent.Meta),
			})
		case raw.Terminal != nil:
			methods = append(methods, AuthMethod{
				ID:          string(raw.Terminal.Id),
				Name:        raw.Terminal.Name,
				Description: stringValue(raw.Terminal.Description),
				Type:        AuthMethodTypeTerminal,
				Meta:        cloneMeta(raw.Terminal.Meta),
				Args:        append([]string(nil), raw.Terminal.Args...),
				Env:         cloneMeta(raw.Terminal.Env),
			})
		}
	}
	return methods
}

func cloneAuthMethods(methods []AuthMethod) []AuthMethod {
	cloned := make([]AuthMethod, len(methods))
	for i, method := range methods {
		cloned[i] = method
		cloned[i].Args = append([]string(nil), method.Args...)
		cloned[i].Env = cloneMeta(method.Env)
		cloned[i].Meta = cloneMeta(method.Meta)
	}
	return cloned
}

func terminalAuthEnv(env map[string]any) ([]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == "" ||
			strings.ContainsRune(key, '=') ||
			strings.ContainsRune(key, '\x00') {
			return nil, fmt.Errorf("acpagent: invalid terminal authentication env key %q", key)
		}
		value, ok := env[key].(string)
		if !ok {
			return nil, fmt.Errorf(
				"acpagent: terminal authentication env %q must be a string",
				key,
			)
		}
		if strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("acpagent: terminal authentication env %q contains a NUL byte", key)
		}
		entries = append(entries, key+"="+value)
	}
	return entries, nil
}

func findAuthMethod(methods []AuthMethod, id string) (AuthMethod, bool) {
	for _, method := range methods {
		if method.ID == id {
			return method, true
		}
	}
	return AuthMethod{}, false
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (o sessionAcquisitionOperation) valid() bool {
	switch o {
	case sessionAcquisitionNew, sessionAcquisitionLoad, sessionAcquisitionResume:
		return true
	default:
		return false
	}
}
