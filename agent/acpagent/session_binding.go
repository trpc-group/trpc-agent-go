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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"golang.org/x/sync/singleflight"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const (
	defaultSessionCloseTimeout         = 5 * time.Second
	defaultSessionStateRollbackTimeout = 5 * time.Second
	maxPendingSessionConfigs           = 64
)

var (
	errSessionCloseUnsupported = errors.New("acpagent: session close capability is not advertised")
	errSessionServiceRequired  = errors.New("acpagent: session service is required")
	errSessionRetired          = errors.New("acpagent: session binding is retired")
	// ErrSessionRecoveryUnsupported indicates that an existing ACP Session cannot
	// be restored because the agent advertises neither resume nor load. The
	// persisted identity and workspace are retained; no replacement is created.
	ErrSessionRecoveryUnsupported = errors.New("acpagent: session recovery is not supported")
	// ErrSessionLaunchMismatch indicates that an existing ACP Session's launch
	// fingerprint is missing or differs from the configured process. The call
	// fails without discarding the identity or creating a replacement Session.
	ErrSessionLaunchMismatch = errors.New("acpagent: session launch fingerprint does not match")
	// ErrSessionInstanceChanged indicates that acquisition or prompt dispatch no
	// longer matches the stored framework Session instance or ACP identity, or
	// joined a concurrent acquisition for a different instance with the same key.
	// Reload the Session before retrying.
	// Instance comparisons truncate CreatedAt to milliseconds; instances created
	// within the same millisecond cannot be distinguished by their timestamps.
	ErrSessionInstanceChanged = errors.New("acpagent: session instance changed during acquisition")
)

type acpSession struct {
	key        session.Key
	id         acpsdk.SessionId
	generation uint64
	process    *processConnection
	promptGate chan struct{}
	createdAt  time.Time
	boundState session.StateMap
	workspace  SessionWorkspace
	configMu   sync.RWMutex
	config     sessionConfiguration
	retired    atomic.Bool
}

type acpSessionStore struct {
	mu                       sync.RWMutex
	byKey                    map[session.Key]*acpSession
	byID                     map[acpsdk.SessionId]*acpSession
	acquire                  singleflight.Group
	stateLocksMu             sync.Mutex
	stateLocks               map[session.Key]*sessionStateLock
	activeConfigAcquisitions map[*processConnection]int
	pendingConfigs           map[pendingSessionConfigKey]pendingSessionConfig
}

type pendingSessionConfigKey struct {
	process   *processConnection
	sessionID acpsdk.SessionId
}

type pendingSessionConfig struct {
	config   sessionConfiguration
	stagedAt time.Time
}

type sessionStateLock struct {
	mu   sync.Mutex
	refs int
}

type acpSessionStateKeys struct {
	sessionID         string
	launchFingerprint string
	agentVersion      string
	workspaceID       string
	workspaceWorkDir  string
}

func newACPSessionStore() *acpSessionStore {
	return &acpSessionStore{
		byKey:                    make(map[session.Key]*acpSession),
		byID:                     make(map[acpsdk.SessionId]*acpSession),
		stateLocks:               make(map[session.Key]*sessionStateLock),
		activeConfigAcquisitions: make(map[*processConnection]int),
		pendingConfigs:           make(map[pendingSessionConfigKey]pendingSessionConfig),
	}
}

func newACPSessionStateKeys(agentName string) acpSessionStateKeys {
	prefix := "agent.acp." + agentName + "."
	return acpSessionStateKeys{
		sessionID:         prefix + "session_id",
		launchFingerprint: prefix + "launch_fingerprint",
		agentVersion:      prefix + "agent_version",
		workspaceID:       prefix + "workspace_id",
		workspaceWorkDir:  prefix + "workspace_work_dir",
	}
}

func (a *ACPAgent) acquireSession(
	ctx context.Context,
	invocation *agent.Invocation,
) (*acpSession, error) {
	if invocation == nil {
		return nil, errors.New("acpagent: invocation is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if invocation.Session == nil {
		err := errors.New("acpagent: invocation session is nil")
		warnContext(ctx, "acpagent: invalid invocation session", "error", err)
		return nil, err
	}
	if invocation.SessionService == nil {
		warnContext(
			ctx,
			"acpagent: session service is required",
			append(invocationLogFields(invocation), "error", errSessionServiceRequired)...,
		)
		return nil, errSessionServiceRequired
	}
	key := session.Key{
		AppName:   invocation.Session.AppName,
		UserID:    invocation.Session.UserID,
		SessionID: invocation.Session.ID,
	}
	if err := key.CheckSessionKey(); err != nil {
		err = fmt.Errorf("acpagent: invalid session key: %w", err)
		warnContext(ctx, "acpagent: invalid session key", append(sessionLogFields(key), "error", err)...)
		return nil, err
	}
	if err := a.validateRecoveryWorkspace(invocation.Session); err != nil {
		return nil, err
	}
	workspace, err := a.resolveSessionWorkspace(ctx, key)
	if err != nil {
		return nil, err
	}
	if err := a.validateSessionWorkspace(invocation.Session, a.sessions.lookup(key), workspace); err != nil {
		return nil, err
	}
	if _, err := a.persistedSessionID(invocation.Session); err != nil {
		return nil, err
	}
	process, err := a.connections.connect(ctx)
	if err != nil {
		return nil, err
	}
	fields := append(sessionLogFields(key), processLogFields(process)...)
	fields = append(fields, "agent", a.config.Name)
	acquireTimeout := a.sessionAcquireTimeout
	if acquireTimeout <= 0 {
		acquireTimeout = defaultSessionAcquireTimeout
	}
	fields = append(fields, "session_acquire_timeout", acquireTimeout)
	debugContext(ctx, "acpagent: acquiring ACP session", fields...)
	flightKey := sessionFlightKey(key, process.generation)
	result := a.sessions.acquire.DoChan(flightKey, func() (any, error) {
		sharedCtx, cancelShared := mergeContextsWithTimeout(
			context.WithoutCancel(ctx),
			process.ctx,
			acquireTimeout,
		)
		defer cancelShared()
		binding, err := a.acquireSessionOnce(sharedCtx, invocation, process, key, workspace)
		if ctxErr := sharedCtx.Err(); ctxErr != nil {
			// A successful persistence and publication remains usable even if
			// the acquisition deadline elapsed while storage was completing.
			return nil, errors.Join(
				fmt.Errorf("acpagent: shared session acquisition: %w", ctxErr),
				err,
			)
		}
		return binding, err
	})
	select {
	case <-ctx.Done():
		debugContext(ctx, "acpagent: session acquisition canceled", append(fields, "error", ctx.Err())...)
		return nil, ctx.Err()
	case result := <-result:
		if result.Err != nil {
			logFields := append(fields, rpcErrorCodeLogFields(result.Err)...)
			errorContext(ctx, "acpagent: session acquisition failed", logFields...)
			return nil, result.Err
		}
		binding, err := acquiredSessionFromResult(result.Val, invocation.Session)
		if err != nil {
			errorContext(ctx, "acpagent: session acquisition result rejected", append(fields, "error", err)...)
			return nil, err
		}
		if err := a.validateSessionWorkspace(invocation.Session, binding, workspace); err != nil {
			return nil, err
		}
		sessionID, err := a.persistedSessionID(invocation.Session)
		if err != nil {
			return nil, err
		}
		// Each waiter must validate its own snapshot before adopting a shared
		// acquisition result. Only an unbound snapshot may adopt a new identity.
		if sessionID != "" && sessionID != binding.id {
			return nil, ErrSessionInstanceChanged
		}
		binding.applySessionState(invocation.Session)
		return binding, nil
	}
}

func acquiredSessionFromResult(
	result any,
	target *session.Session,
) (*acpSession, error) {
	binding, ok := result.(*acpSession)
	if !ok {
		return nil, errors.New("acpagent: invalid session acquisition result")
	}
	if !sameACPSession(binding, target) {
		return nil, ErrSessionInstanceChanged
	}
	return binding, nil
}

func sessionFlightKey(key session.Key, generation uint64) string {
	return fmt.Sprintf(
		"%d:%d:%s%d:%s%d:%s",
		generation,
		len(key.AppName), key.AppName,
		len(key.UserID), key.UserID,
		len(key.SessionID), key.SessionID,
	)
}

// CloseSession closes the ACP session mapped to key.
//
// CloseSession is idempotent: closing an unmapped session returns nil. Persisted
// ACP session state is retained; a later acquire must restore that identity.
// Recovery errors, including Unknown Session, never create a replacement. Any
// error after attempting the remote close retires the local binding because its
// outcome is uncertain. An unsupported close capability or a request metadata
// failure before sending keeps the binding.
// If the SDK call remains blocked 100 milliseconds after context cancellation,
// the shared process is retired, affecting all sessions using that process.
func (a *ACPAgent) CloseSession(ctx context.Context, key session.Key) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := key.CheckSessionKey(); err != nil {
		err = fmt.Errorf("acpagent: invalid session key: %w", err)
		warnContext(ctx, "acpagent: invalid session key", append(sessionLogFields(key), "error", err)...)
		return err
	}
	debugContext(ctx, "acpagent: closing ACP session", sessionLogFields(key)...)

	binding := a.sessions.lookup(key)
	if binding == nil {
		debugContext(ctx, "acpagent: no ACP session binding to close", sessionLogFields(key)...)
		return nil
	}
	if err := binding.acquirePrompt(ctx); err != nil {
		if errors.Is(err, errSessionRetired) && a.sessions.lookup(key) == nil {
			return nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			debugContext(ctx, "acpagent: close ACP session canceled while waiting for prompt", acpSessionLogFields(binding)...)
		} else {
			warnContext(ctx, "acpagent: close ACP session failed to acquire prompt gate", append(acpSessionLogFields(binding), "error", err)...)
		}
		return err
	}
	defer binding.releasePrompt()
	call := metaCallForKey(key)
	err := closeACPSession(
		ctx,
		a.connections,
		binding.process,
		binding.id,
		call,
	)
	if err != nil {
		if errors.Is(err, errSessionCloseUnsupported) {
			debugContext(ctx, "acpagent: session close is not supported", acpSessionLogFields(binding)...)
		} else {
			warnContext(ctx, "acpagent: close ACP session failed", append(acpSessionLogFields(binding), "error", err)...)
		}
		if sessionCloseOutcomeUncertain(err) {
			binding.retire()
			a.sessions.remove(key, binding)
			warnContext(
				ctx,
				"acpagent: retired ACP session binding after unconfirmed close",
				append(acpSessionLogFields(binding), "error", err)...,
			)
		}
		return err
	}
	binding.retire()
	a.sessions.remove(key, binding)
	infoContext(ctx, "acpagent: closed ACP session", acpSessionLogFields(binding)...)
	return nil
}

func (a *ACPAgent) acquireSessionOnce(
	ctx context.Context,
	invocation *agent.Invocation,
	process *processConnection,
	key session.Key,
	workspace SessionWorkspace,
) (*acpSession, error) {
	call := metaCallFromInvocation(invocation)
	createdAt := invocation.Session.CreatedAt
	existing := a.sessions.lookup(key)
	// Validate before retiring bindings or mutating persisted identity.
	if err := a.validateSessionWorkspace(invocation.Session, existing, workspace); err != nil {
		return nil, err
	}
	// Consult storage even when the snapshot or local binding already has an
	// identity. A deleted or recreated Session must not reuse an old binding.
	sessionID, err := a.refreshPersistedSessionID(ctx, invocation, key, workspace)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if sameACPSession(existing, invocation.Session) {
			if sessionID != existing.id {
				return nil, fmt.Errorf("acpagent: persisted session identity conflicts with local binding: %w", ErrSessionInstanceChanged)
			}
			sessionID = existing.id
		}
		switch {
		case bindingCreatedAfterSession(existing, invocation.Session):
			warnContext(
				ctx,
				"acpagent: refusing to replace a newer ACP session binding",
				append(acpSessionLogFields(existing), "agent", a.config.Name)...,
			)
			return nil, ErrSessionInstanceChanged
		case existing.retired.Load():
			if err := a.retireReplacedSession(ctx, process, existing, call); err != nil {
				return nil, err
			}
		case !sameACPSession(existing, invocation.Session):
			infoContext(
				ctx,
				"acpagent: replacing ACP session binding",
				append(acpSessionLogFields(existing), "agent", a.config.Name)...,
			)
			if err := a.retireReplacedSession(ctx, process, existing, call); err != nil {
				return nil, err
			}
		case existing.generation == process.generation &&
			existing.process == process:
			existing.applySessionState(invocation.Session)
			debugContext(
				ctx,
				"acpagent: reusing ACP session binding",
				append(acpSessionLogFields(existing), "agent", a.config.Name)...,
			)
			return existing, nil
		default:
			if err := a.retireReplacedSession(ctx, process, existing, call); err != nil {
				return nil, err
			}
			debugContext(
				ctx,
				"acpagent: rebinding ACP session to a new process",
				append(
					acpSessionLogFields(existing),
					"agent", a.config.Name,
					"new_generation", process.generation,
				)...,
			)
		}
	}

	if existing != nil {
		// Retiring a binding can wait for an active prompt or remote close.
		// Revalidate after that wait before restoring or creating a Session.
		sessionID, err = a.refreshPersistedSessionID(ctx, invocation, key, workspace)
		if err != nil {
			return nil, err
		}
	}

	a.sessions.beginSessionConfigAcquisition(process)
	stagedSessionIDs := make(map[acpsdk.SessionId]struct{}, 2)
	defer func() {
		a.sessions.endSessionConfigAcquisition(process, stagedSessionIDs)
	}()

	if sessionID != "" {
		stagedSessionIDs[sessionID] = struct{}{}
		debugContext(
			ctx,
			"acpagent: restoring ACP session",
			append(
				sessionLogFields(key),
				"agent", a.config.Name,
				"acp_session_id", string(sessionID),
			)...,
		)
		config, err := a.restoreACPSession(ctx, process, sessionID, call, workspace.WorkDir)
		if err != nil {
			return nil, sessionRecoveryFailure(err)
		}
		binding := a.newSessionBinding(
			key,
			sessionID,
			process,
			createdAt,
			nil,
			config,
			workspace,
		)
		state := a.sessionState(sessionID, process, workspace)
		if err := a.persistAndPublishSessionBinding(
			ctx,
			invocation,
			binding,
			state,
		); err != nil {
			return nil, err
		}
		return binding, nil
	}

	var response acpsdk.NewSessionResponse
	debugContext(
		ctx,
		"acpagent: creating ACP session",
		append(
			sessionLogFields(key),
			processLogFields(process)...,
		)...,
	)
	err = a.connections.withSessionAuthentication(
		ctx,
		process,
		sessionAcquisitionNew,
		func(callCtx context.Context) error {
			meta, metaErr := a.connections.providerMeta(
				callCtx,
				call,
				MetaOperationSessionNew,
				MetaTargetRequest,
			)
			if metaErr != nil {
				return metaErr
			}
			var callErr error
			stopInterrupt := a.connections.interruptStalledOperation(callCtx, process)
			response, callErr = process.connection.NewSession(callCtx, acpsdk.NewSessionRequest{
				Cwd:        workspace.WorkDir,
				McpServers: []acpsdk.McpServer{},
				Meta:       meta,
			})
			stopInterrupt()
			if callErr == nil {
				return nil
			}
			return &sessionRPCError{
				Operation: sessionAcquisitionNew,
				Err:       callErr,
			}
		},
	)
	if err != nil {
		return nil, err
	}
	responseCall := call
	responseCall.acpSessionID = string(response.SessionId)
	a.connections.observerMeta(
		ctx,
		responseCall,
		MetaOperationSessionNew,
		MetaSourceResponse,
		response.Meta,
	)
	stagedSessionIDs[response.SessionId] = struct{}{}

	state := a.sessionState(response.SessionId, process, workspace)
	binding := a.newSessionBinding(
		key,
		response.SessionId,
		process,
		createdAt,
		cloneSessionState(state),
		newSessionConfiguration(response.ConfigOptions),
		workspace,
	)
	if err := a.persistAndPublishSessionBinding(
		ctx,
		invocation,
		binding,
		state,
	); err != nil {
		persistErr := fmt.Errorf("acpagent: persist and publish ACP session state: %w", err)
		closeErr := a.closeACPSessionWithTimeout(
			ctx,
			responseCall,
			process,
			response.SessionId,
		)
		errorContext(
			ctx,
			"acpagent: persist ACP session state failed",
			append(
				sessionLogFields(key),
				"agent", a.config.Name,
				"acp_session_id", string(response.SessionId),
				"error", errors.Join(persistErr, closeErr),
			)...,
		)
		return nil, errors.Join(persistErr, closeErr)
	}
	infoContext(
		ctx,
		"acpagent: created ACP session",
		append(acpSessionLogFields(binding), "agent", a.config.Name)...,
	)
	return binding, nil
}

func (a *ACPAgent) refreshPersistedSessionID(
	ctx context.Context,
	invocation *agent.Invocation,
	key session.Key,
	workspace SessionWorkspace,
) (acpsdk.SessionId, error) {
	current, sessionID, err := a.readPersistedSession(ctx, invocation, key, workspace)
	if err != nil || sessionID == "" {
		return sessionID, err
	}
	keys := newACPSessionStateKeys(a.config.Name)
	// Keep rollback state consistent with the identity being restored without
	// replacing unrelated state in the caller's invocation snapshot.
	applySessionState(invocation.Session, snapshotSessionState(current, session.StateMap{
		keys.sessionID: nil, keys.launchFingerprint: nil, keys.agentVersion: nil,
		keys.workspaceID: nil, keys.workspaceWorkDir: nil,
	}))
	return sessionID, nil
}

// readPersistedSession validates storage without mutating the invocation. Prompt
// execution must not write its snapshot while Runner reads that snapshot.
func (a *ACPAgent) readPersistedSession(
	ctx context.Context,
	invocation *agent.Invocation,
	key session.Key,
	workspace SessionWorkspace,
) (*session.Session, acpsdk.SessionId, error) {
	current, err := invocation.SessionService.GetSession(ctx, key)
	if err != nil {
		return nil, "", fmt.Errorf("acpagent: read current session binding: %w", err)
	}
	if current == nil || !sameSessionCreatedAt(current.CreatedAt, invocation.Session.CreatedAt) {
		return nil, "", ErrSessionInstanceChanged
	}
	if err := a.validateRecoveryWorkspace(current); err != nil {
		return nil, "", err
	}
	if err := a.validateSessionWorkspace(current, nil, workspace); err != nil {
		return nil, "", err
	}
	sessionID, err := a.persistedSessionID(current)
	if err != nil {
		return nil, "", err
	}
	snapshotID, err := a.persistedSessionID(invocation.Session)
	if err != nil {
		return nil, "", err
	}
	if snapshotID != "" && snapshotID != sessionID {
		return nil, "", ErrSessionInstanceChanged
	}
	return current, sessionID, nil
}

func (a *ACPAgent) restoreACPSession(
	ctx context.Context,
	process *processConnection,
	sessionID acpsdk.SessionId,
	call metaCall,
	workDir string,
) (sessionConfiguration, error) {
	call.acpSessionID = string(sessionID)
	if process.agentDescriptor.agentCapabilities.SessionCapabilities.Resume != nil {
		debugContext(
			ctx,
			"acpagent: resuming ACP session",
			append(
				processLogFields(process),
				"agent", a.config.Name,
				"acp_session_id", string(sessionID),
			)...,
		)
		var config sessionConfiguration
		err := a.connections.withSessionAuthentication(
			ctx,
			process,
			sessionAcquisitionResume,
			func(callCtx context.Context) error {
				meta, metaErr := a.connections.providerMeta(
					callCtx,
					call,
					MetaOperationSessionResume,
					MetaTargetRequest,
				)
				if metaErr != nil {
					return metaErr
				}
				stopInterrupt := a.connections.interruptStalledOperation(callCtx, process)
				response, err := process.connection.ResumeSession(
					callCtx,
					acpsdk.ResumeSessionRequest{
						SessionId:  sessionID,
						Cwd:        workDir,
						McpServers: []acpsdk.McpServer{},
						Meta:       meta,
					},
				)
				stopInterrupt()
				if err != nil {
					return &sessionRPCError{
						Operation: sessionAcquisitionResume,
						Err:       err,
					}
				}
				a.connections.observerMeta(
					ctx,
					call,
					MetaOperationSessionResume,
					MetaSourceResponse,
					response.Meta,
				)
				config = newSessionConfiguration(response.ConfigOptions)
				infoContext(
					ctx,
					"acpagent: resumed ACP session",
					append(
						processLogFields(process),
						"agent", a.config.Name,
						"acp_session_id", string(sessionID),
					)...,
				)
				return nil
			},
		)
		return config, err
	}
	if process.agentDescriptor.agentCapabilities.LoadSession {
		debugContext(
			ctx,
			"acpagent: loading ACP session",
			append(
				processLogFields(process),
				"agent", a.config.Name,
				"acp_session_id", string(sessionID),
			)...,
		)
		var config sessionConfiguration
		err := a.connections.withSessionAuthentication(
			ctx,
			process,
			sessionAcquisitionLoad,
			func(callCtx context.Context) error {
				meta, metaErr := a.connections.providerMeta(
					callCtx,
					call,
					MetaOperationSessionLoad,
					MetaTargetRequest,
				)
				if metaErr != nil {
					return metaErr
				}
				stopInterrupt := a.connections.interruptStalledOperation(callCtx, process)
				response, err := process.connection.LoadSession(
					callCtx,
					acpsdk.LoadSessionRequest{
						SessionId:  sessionID,
						Cwd:        workDir,
						McpServers: []acpsdk.McpServer{},
						Meta:       meta,
					},
				)
				stopInterrupt()
				if err != nil {
					return &sessionRPCError{
						Operation: sessionAcquisitionLoad,
						Err:       err,
					}
				}
				a.connections.observerMeta(
					ctx,
					call,
					MetaOperationSessionLoad,
					MetaSourceResponse,
					response.Meta,
				)
				config = newSessionConfiguration(response.ConfigOptions)
				infoContext(
					ctx,
					"acpagent: loaded ACP session",
					append(
						processLogFields(process),
						"agent", a.config.Name,
						"acp_session_id", string(sessionID),
					)...,
				)
				return nil
			},
		)
		return config, err
	}
	return sessionConfiguration{}, ErrSessionRecoveryUnsupported
}

func (a *ACPAgent) persistedSessionID(target *session.Session) (acpsdk.SessionId, error) {
	if target == nil {
		return "", nil
	}
	keys := newACPSessionStateKeys(a.config.Name)
	rawID, _ := target.GetState(keys.sessionID)
	rawFingerprint, _ := target.GetState(keys.launchFingerprint)
	if len(rawID) == 0 {
		workspaceID, _ := target.GetState(keys.workspaceID)
		workDir, _ := target.GetState(keys.workspaceWorkDir)
		agentVersion, _ := target.GetState(keys.agentVersion)
		if len(rawFingerprint) != 0 || len(workspaceID) != 0 || len(workDir) != 0 || len(agentVersion) != 0 {
			return "", errors.New("acpagent: persisted session binding has no session id")
		}
		return "", nil
	}
	if string(rawFingerprint) != a.launchFingerprint || len(rawFingerprint) == 0 {
		return "", &sessionError{code: ErrorCodeSessionLaunchMismatch, err: ErrSessionLaunchMismatch}
	}
	return acpsdk.SessionId(rawID), nil
}

func (a *ACPAgent) retireSessionProcess(
	process *processConnection,
	reason error,
) {
	a.connections.retireProcess(process, reason)
	a.sessions.retireProcess(process)
}

func (a *ACPAgent) closeReplacedSession(
	ctx context.Context,
	current *processConnection,
	old *acpSession,
	call metaCall,
) error {
	if old == nil || old.process == nil || old.process != current {
		return nil
	}
	err := a.closeACPSessionWithTimeout(ctx, call, old.process, old.id)
	if errors.Is(err, errSessionCloseUnsupported) {
		return nil
	}
	return err
}

func (a *ACPAgent) retireReplacedSession(
	ctx context.Context,
	current *processConnection,
	old *acpSession,
	call metaCall,
) error {
	if old == nil {
		return nil
	}
	old.retire()
	if err := old.acquirePromptGate(ctx); err != nil {
		return err
	}
	defer old.releasePrompt()
	closeErr := a.closeReplacedSession(ctx, current, old, call)
	a.sessions.remove(old.key, old)
	return closeErr
}

func (a *ACPAgent) publishSessionBinding(binding *acpSession) error {
	manager := a.connections
	if manager == nil {
		return fmt.Errorf("acpagent: publish ACP session binding: %w", errProcessDone)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if err := validateSessionBindingProcessLocked(manager, binding); err != nil {
		return fmt.Errorf("acpagent: publish ACP session binding: %w", err)
	}
	a.sessions.put(binding)
	return nil
}

func (a *ACPAgent) validateSessionBindingProcess(binding *acpSession) error {
	manager := a.connections
	if manager == nil {
		return fmt.Errorf("acpagent: validate ACP session binding: %w", errProcessDone)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if err := validateSessionBindingProcessLocked(manager, binding); err != nil {
		return fmt.Errorf("acpagent: validate ACP session binding: %w", err)
	}
	return nil
}

func validateSessionBindingProcessLocked(
	manager *connectionManager,
	binding *acpSession,
) error {
	if binding == nil || binding.process == nil {
		return errProcessDone
	}
	if manager == nil ||
		manager.closed ||
		manager.current != binding.process ||
		binding.generation != binding.process.generation {
		binding.retire()
		return errProcessDone
	}
	return nil
}

func (a *ACPAgent) rollbackPersistedSessionState(
	ctx context.Context,
	invocation *agent.Invocation,
	key session.Key,
	previous session.StateMap,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rollbackCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		defaultSessionStateRollbackTimeout,
	)
	defer cancel()
	if err := invocation.SessionService.UpdateSessionState(
		rollbackCtx,
		key,
		previous,
	); err != nil {
		return fmt.Errorf("acpagent: rollback ACP session state: %w", err)
	}
	debugContext(
		ctx,
		"acpagent: rolled back ACP session state",
		append(
			sessionLogFields(key),
			"agent", a.config.Name,
		)...,
	)
	return nil
}

func snapshotSessionState(
	target *session.Session,
	state session.StateMap,
) session.StateMap {
	previous := make(session.StateMap, len(state))
	for stateKey := range state {
		value, ok := target.GetState(stateKey)
		if !ok {
			previous[stateKey] = nil
			continue
		}
		previous[stateKey] = value
	}
	return previous
}

func applySessionState(target *session.Session, state session.StateMap) {
	for stateKey, value := range state {
		target.SetState(stateKey, value)
	}
}

func (a *ACPAgent) persistAndPublishSessionBinding(
	ctx context.Context,
	invocation *agent.Invocation,
	binding *acpSession,
	state session.StateMap,
) error {
	if binding == nil {
		return errProcessDone
	}
	unlock := a.sessions.lockState(binding.key)
	defer unlock()
	previous := snapshotSessionState(invocation.Session, state)
	if err := a.validateSessionBindingProcess(binding); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := invocation.SessionService.UpdateSessionState(
		ctx,
		binding.key,
		state,
	); err != nil {
		return err
	}
	binding.boundState = cloneSessionState(state)
	if err := a.publishSessionBinding(binding); err != nil {
		rollbackErr := a.rollbackPersistedSessionState(
			ctx,
			invocation,
			binding.key,
			previous,
		)
		return errors.Join(err, rollbackErr)
	}
	applySessionState(invocation.Session, state)
	return nil
}

func (a *ACPAgent) newSessionBinding(
	key session.Key,
	sessionID acpsdk.SessionId,
	process *processConnection,
	createdAt time.Time,
	boundState session.StateMap,
	config sessionConfiguration,
	workspace SessionWorkspace,
) *acpSession {
	binding := &acpSession{
		key:        key,
		id:         sessionID,
		generation: process.generation,
		process:    process,
		promptGate: make(chan struct{}, 1),
		createdAt:  createdAt,
		boundState: boundState,
		workspace:  workspace,
		config:     config.clone(),
	}
	binding.promptGate <- struct{}{}
	return binding
}

func sameACPSession(binding *acpSession, target *session.Session) bool {
	if binding == nil || target == nil {
		return false
	}
	return sameSessionCreatedAt(binding.createdAt, target.CreatedAt)
}

func sameSessionCreatedAt(left, right time.Time) bool {
	if left.IsZero() || right.IsZero() {
		return left.IsZero() && right.IsZero()
	}
	// Use one precision for every backend and acquisition path. Persistence
	// may discard sub-millisecond digits from the creation snapshot.
	return left.Truncate(time.Millisecond).Equal(right.Truncate(time.Millisecond))
}

func bindingCreatedAfterSession(binding *acpSession, target *session.Session) bool {
	if binding == nil || target == nil || binding.createdAt.IsZero() {
		return false
	}
	if target.CreatedAt.IsZero() {
		return true
	}
	return binding.createdAt.Truncate(time.Millisecond).After(target.CreatedAt.Truncate(time.Millisecond))
}

func (a *ACPAgent) sessionState(
	sessionID acpsdk.SessionId,
	process *processConnection,
	workspace SessionWorkspace,
) session.StateMap {
	keys := newACPSessionStateKeys(a.config.Name)
	agentVersion := ""
	if process.agentDescriptor.agentInfo != nil {
		agentVersion = process.agentDescriptor.agentInfo.Version
	}
	return session.StateMap{
		keys.sessionID:         []byte(sessionID),
		keys.launchFingerprint: []byte(a.launchFingerprint),
		keys.agentVersion:      []byte(agentVersion),
		keys.workspaceID:       []byte(workspace.ID),
		keys.workspaceWorkDir:  []byte(workspace.WorkDir),
	}
}

func (s *acpSessionStore) beginSessionConfigAcquisition(process *processConnection) {
	if s == nil || process == nil || processContextDone(process) {
		return
	}
	s.mu.Lock()
	if s.activeConfigAcquisitions == nil {
		s.activeConfigAcquisitions = make(map[*processConnection]int)
	}
	s.activeConfigAcquisitions[process]++
	s.mu.Unlock()
}

func (s *acpSessionStore) endSessionConfigAcquisition(
	process *processConnection,
	sessionIDs map[acpsdk.SessionId]struct{},
) {
	if s == nil || process == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for sessionID := range sessionIDs {
		delete(s.pendingConfigs, pendingSessionConfigKey{
			process:   process,
			sessionID: sessionID,
		})
	}
	count := s.activeConfigAcquisitions[process]
	if count <= 1 {
		delete(s.activeConfigAcquisitions, process)
		s.clearPendingConfigsForProcessLocked(process)
		return
	}
	s.activeConfigAcquisitions[process] = count - 1
}

func (s *acpSessionStore) applyOrStageSessionConfig(
	process *processConnection,
	sessionID acpsdk.SessionId,
	raw []acpsdk.SessionConfigOption,
) bool {
	if s == nil || process == nil || processContextDone(process) {
		return false
	}
	config := newSessionConfiguration(raw)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if binding := s.byID[sessionID]; binding != nil && binding.process == process {
		binding.applySessionConfig(config)
		return true
	}
	if s.activeConfigAcquisitions[process] == 0 {
		return false
	}
	key := pendingSessionConfigKey{
		process:   process,
		sessionID: sessionID,
	}
	if _, exists := s.pendingConfigs[key]; !exists &&
		len(s.pendingConfigs) >= maxPendingSessionConfigs {
		s.evictOldestPendingConfigLocked()
	}
	if s.pendingConfigs == nil {
		s.pendingConfigs = make(map[pendingSessionConfigKey]pendingSessionConfig)
	}
	s.pendingConfigs[key] = pendingSessionConfig{
		config:   config,
		stagedAt: now,
	}
	return true
}

func (s *acpSessionStore) evictOldestPendingConfigLocked() {
	var (
		oldestKey  pendingSessionConfigKey
		oldestTime time.Time
		found      bool
	)
	for key, pending := range s.pendingConfigs {
		if !found || pending.stagedAt.Before(oldestTime) {
			oldestKey = key
			oldestTime = pending.stagedAt
			found = true
		}
	}
	if !found {
		return
	}
	delete(s.pendingConfigs, oldestKey)
	warnContext(
		context.Background(),
		"acpagent: evicted pending session config at capacity",
		"session_id", string(oldestKey.sessionID),
	)
}

func (s *acpSessionStore) clearPendingConfigsForProcessLocked(
	process *processConnection,
) {
	for key := range s.pendingConfigs {
		if key.process == process {
			delete(s.pendingConfigs, key)
		}
	}
}

func processContextDone(process *processConnection) bool {
	return process != nil && process.ctx != nil && process.ctx.Err() != nil
}

func (s *acpSessionStore) lookup(key session.Key) *acpSession {
	s.mu.RLock()
	binding := s.byKey[key]
	s.mu.RUnlock()
	return binding
}

func (s *acpSessionStore) lockState(key session.Key) func() {
	if s == nil {
		return func() {}
	}
	s.stateLocksMu.Lock()
	if s.stateLocks == nil {
		s.stateLocks = make(map[session.Key]*sessionStateLock)
	}
	lock := s.stateLocks[key]
	if lock == nil {
		lock = &sessionStateLock{}
		s.stateLocks[key] = lock
	}
	lock.refs++
	s.stateLocksMu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		s.stateLocksMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.stateLocks, key)
		}
		s.stateLocksMu.Unlock()
	}
}

func (s *acpSessionStore) lookupByID(sessionID acpsdk.SessionId) *acpSession {
	s.mu.RLock()
	binding := s.byID[sessionID]
	s.mu.RUnlock()
	return binding
}

func (s *acpSessionStore) lookupByIDForProcess(
	sessionID acpsdk.SessionId,
	process *processConnection,
) *acpSession {
	binding := s.lookupByID(sessionID)
	if binding == nil || binding.process != process {
		return nil
	}
	return binding
}

func (s *acpSessionStore) remove(key session.Key, binding *acpSession) {
	if s == nil {
		return
	}
	if binding != nil {
		binding.retire()
	}
	s.mu.Lock()
	if s.byKey[key] == binding {
		delete(s.byKey, key)
	}
	if binding != nil && s.byID[binding.id] == binding {
		delete(s.byID, binding.id)
	}
	if binding != nil {
		delete(s.pendingConfigs, pendingSessionConfigKey{
			process:   binding.process,
			sessionID: binding.id,
		})
	}
	s.mu.Unlock()
}

func (s *acpSessionStore) put(binding *acpSession) {
	if binding == nil {
		return
	}
	s.mu.Lock()
	pendingKey := pendingSessionConfigKey{
		process:   binding.process,
		sessionID: binding.id,
	}
	if pending, ok := s.pendingConfigs[pendingKey]; ok {
		binding.applySessionConfig(pending.config)
		delete(s.pendingConfigs, pendingKey)
	}
	if existing := s.byKey[binding.key]; existing != nil && existing != binding {
		existing.retire()
		if s.byID[existing.id] == existing {
			delete(s.byID, existing.id)
		}
	}
	s.byKey[binding.key] = binding
	s.byID[binding.id] = binding
	s.mu.Unlock()
}

func (s *acpSessionStore) isCurrent(binding *acpSession) bool {
	if s == nil || binding == nil {
		return false
	}
	s.mu.RLock()
	current := s.byKey[binding.key] == binding && s.byID[binding.id] == binding
	s.mu.RUnlock()
	return current
}

func (s *acpSessionStore) retireProcess(process *processConnection) {
	if s == nil || process == nil {
		return
	}
	s.mu.Lock()
	delete(s.activeConfigAcquisitions, process)
	s.clearPendingConfigsForProcessLocked(process)
	for key, binding := range s.byKey {
		if binding == nil || binding.process != process {
			continue
		}
		binding.retire()
		delete(s.byKey, key)
	}
	for sessionID, binding := range s.byID {
		if binding != nil && binding.process == process {
			delete(s.byID, sessionID)
		}
	}
	s.mu.Unlock()
}

func (s *acpSession) applySessionState(target *session.Session) {
	if s == nil || target == nil {
		return
	}
	for key, value := range s.boundState {
		target.SetState(key, value)
	}
}

func (s *acpSession) retire() {
	if s != nil {
		s.retired.Store(true)
	}
}

func (s *acpSession) acquirePrompt(ctx context.Context) error {
	if s == nil || s.promptGate == nil {
		return errors.New("acpagent: ACP session prompt gate is unavailable")
	}
	if err := s.acquirePromptGate(ctx); err != nil {
		return err
	}
	if s.retired.Load() {
		s.releasePrompt()
		return errSessionRetired
	}
	return nil
}

func (s *acpSession) acquirePromptGate(ctx context.Context) error {
	if s == nil || s.promptGate == nil {
		return errors.New("acpagent: ACP session prompt gate is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.promptGate:
		return nil
	}
}

func (s *acpSession) releasePrompt() {
	if s == nil || s.promptGate == nil {
		return
	}
	s.promptGate <- struct{}{}
}

func (a *ACPAgent) closeACPSessionWithTimeout(
	ctx context.Context,
	call metaCall,
	process *processConnection,
	sessionID acpsdk.SessionId,
) error {
	err, timedOut := a.closeACPSessionBounded(ctx, call, process, sessionID)
	if timedOut {
		a.retireSessionProcess(process, err)
	}
	return err
}

func (a *ACPAgent) closeACPSessionBounded(
	ctx context.Context,
	call metaCall,
	process *processConnection,
	sessionID acpsdk.SessionId,
) (error, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := defaultSessionCloseTimeout
	if a != nil && a.connections != nil && a.connections.closeTimeout > 0 {
		timeout = a.connections.closeTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- closeACPSession(ctx, a.connections, process, sessionID, call)
	}()
	select {
	case err := <-done:
		return err, false
	case <-ctx.Done():
		select {
		case err := <-done:
			return err, false
		default:
		}
		return fmt.Errorf("acpagent: close ACP session cleanup: %w", ctx.Err()), true
	}
}

func closeACPSession(
	ctx context.Context,
	connections *connectionManager,
	process *processConnection,
	sessionID acpsdk.SessionId,
	call metaCall,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if process == nil || process.connection == nil {
		err := errors.New("acpagent: ACP process is unavailable for session cleanup")
		warnContext(
			ctx,
			"acpagent: ACP process is unavailable for session cleanup",
			"acp_session_id", string(sessionID),
			"error", err,
		)
		return err
	}
	if process.agentDescriptor.agentCapabilities.SessionCapabilities.Close == nil {
		debugContext(
			ctx,
			"acpagent: session close capability is not advertised",
			append(
				processLogFields(process),
				"acp_session_id", string(sessionID),
			)...,
		)
		return errSessionCloseUnsupported
	}
	call.acpSessionID = string(sessionID)
	meta, err := connections.providerMeta(
		ctx,
		call,
		MetaOperationSessionClose,
		MetaTargetRequest,
	)
	if err != nil {
		return err
	}
	stopInterrupt := connections.interruptStalledOperation(ctx, process)
	response, err := process.connection.CloseSession(ctx, acpsdk.CloseSessionRequest{
		SessionId: sessionID,
		Meta:      meta,
	})
	stopInterrupt()
	if isUnknownSessionError(err) {
		debugContext(
			ctx,
			"acpagent: ACP session is already unknown during close",
			append(
				processLogFields(process),
				"acp_session_id", string(sessionID),
			)...,
		)
		return nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = errors.Join(err, ctxErr)
		}
		return fmt.Errorf("acpagent: close ACP session: %w", err)
	}
	connections.observerMeta(
		ctx,
		call,
		MetaOperationSessionClose,
		MetaSourceResponse,
		response.Meta,
	)
	return nil
}

func isUnknownSessionError(err error) bool {
	var requestErr *acpsdk.RequestError
	return errors.As(err, &requestErr) && requestErr.Code == -32002
}

func sessionCloseOutcomeUncertain(err error) bool {
	if err == nil || errors.Is(err, errSessionCloseUnsupported) {
		return false
	}
	var metaErr *metaProviderError
	if errors.As(err, &metaErr) {
		return false
	}
	return true
}

func computeLaunchFingerprint(config processConfig) (string, error) {
	envValues := make(map[string]string, len(config.Env))
	caseInsensitive := environmentNamesCaseInsensitive()
	for _, entry := range config.Env {
		key, value, _ := strings.Cut(entry, "=")
		key = normalizeEnvironmentKey(key, caseInsensitive)
		envValues[key] = value
	}
	envKeys := make([]string, 0, len(envValues))
	for key := range envValues {
		envKeys = append(envKeys, key)
	}
	sort.Strings(envKeys)
	type envEntry struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	env := make([]envEntry, 0, len(envKeys))
	for _, key := range envKeys {
		env = append(env, envEntry{Key: key, Value: envValues[key]})
	}
	payload, err := json.Marshal(struct {
		Command       string     `json:"command"`
		Args          []string   `json:"args"`
		WorkDirPrefix string     `json:"work_dir_prefix"`
		Env           []envEntry `json:"env"`
	}{
		Command:       config.Command,
		Args:          config.Args,
		WorkDirPrefix: config.WorkDirPrefix,
		Env:           env,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func cloneSessionState(state session.StateMap) session.StateMap {
	cloned := make(session.StateMap, len(state))
	for key, value := range state {
		cloned[key] = append([]byte(nil), value...)
	}
	return cloned
}
