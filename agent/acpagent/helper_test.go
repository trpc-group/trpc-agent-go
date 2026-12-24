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
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
)

const helperSensitiveAuthData = "super-secret-api-key"

func TestACPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stderr, "acp helper stderr")
	mode := os.Getenv("ACP_HELPER_MODE")
	echoMeta := os.Getenv("ACP_HELPER_ECHO_META") == "1"
	if mode == "stderr_holder" {
		fmt.Fprintln(os.Stderr, "held stderr open")
		if releaseFile := os.Getenv("ACP_HELPER_STDERR_RELEASE_FILE"); releaseFile != "" {
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
				if _, err := os.Stat(releaseFile); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		} else {
			time.Sleep(2 * time.Second)
		}
		os.Exit(0)
	}
	if mode == "spawn_stderr_holder" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestACPHelperProcess$")
		cmd.Env = append(os.Environ(),
			"GO_WANT_ACP_HELPER=1",
			"ACP_HELPER_MODE=stderr_holder",
		)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "spawn stderr holder:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if mode == "hang_initialize" {
		time.Sleep(time.Hour)
		os.Exit(0)
	}

	decoder := json.NewDecoder(os.Stdin)
	initialized := false
	authenticated := os.Getenv("ACP_HELPER_SKIP_AUTH") == "1"
	authCalls := 0
	sessionCount := 0
	sessionNewCount := 0
	promptCount := 0
	configUnknownSent := false
	sessions := make(map[acpsdk.SessionId]struct{})
	sessionWorkDirs := make(map[acpsdk.SessionId]string)
	var parallelPrompt *helperRequest
	var parallelSession acpsdk.SessionId
	model := "model-1"
	readOnly := false
	var pendingCancelID json.RawMessage
	var pendingCancelSession acpsdk.SessionId
	var pendingExtensionResponseID json.RawMessage
	for {
		var request helperRequest
		if err := decoder.Decode(&request); err != nil {
			if err == io.EOF {
				os.Exit(0)
			}
			writeHelperError(request.ID, acpsdk.NewParseError(err.Error()))
			os.Exit(1)
		}
		if len(pendingExtensionResponseID) > 0 &&
			string(request.ID) == string(pendingExtensionResponseID) {
			params := map[string]any{"result": request.Result}
			if request.Error != nil {
				params["error"] = request.Error
			}
			writeHelperExtensionNotification("_helper.request_result", params)
			pendingExtensionResponseID = nil
			continue
		}
		if path := os.Getenv("ACP_HELPER_REQUEST_LOG"); path != "" {
			file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				os.Exit(1)
			}
			_, _ = fmt.Fprintln(file, request.Method)
			_ = file.Close()
		}
		switch request.Method {
		case acpsdk.AgentMethodInitialize:
			if initialized {
				writeHelperError(request.ID, acpsdk.NewInternalError("already initialized"))
				continue
			}
			var params acpsdk.InitializeRequest
			if err := json.Unmarshal(request.Params, &params); err != nil {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(err.Error()))
				continue
			}
			if err := validateHelperInitializeRequest(params); err != nil {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(map[string]any{
					"error": err.Error(),
				}))
				continue
			}
			if mode == "initialize_error" {
				writeHelperError(request.ID, acpsdk.NewInternalError("initialize failed"))
				os.Exit(1)
			}
			response := helperInitializeResponseForMode(mode)
			if mode == "bad_protocol" {
				response.ProtocolVersion = supportedProtocolVersion + 1
			}
			if echoMeta {
				response.Meta = map[string]any{
					"request":             params.Meta,
					"client_capabilities": params.ClientCapabilities.Meta,
					"auth_capabilities":   params.ClientCapabilities.Auth.Meta,
				}
			}
			writeHelperResult(request.ID, response)
			initialized = true
			switch mode {
			case "load_block_read_once":
				marker := os.Getenv("ACP_HELPER_BLOCK_READ_MARKER")
				if _, err := os.Stat(marker); os.IsNotExist(err) {
					if err := os.WriteFile(marker, []byte("blocked"), 0o600); err != nil {
						os.Exit(1)
					}
					time.Sleep(time.Hour)
				}
			case "extension_notification":
				writeHelperExtensionNotification(
					"_helper.notification",
					map[string]any{"value": "received"},
				)
			case "extension_request_success":
				pendingExtensionResponseID = json.RawMessage(`"helper-extension-success"`)
				writeHelperExtensionRequest(
					pendingExtensionResponseID,
					"_helper.request",
					map[string]any{"value": "request"},
				)
			case "extension_request_declined":
				pendingExtensionResponseID = json.RawMessage(`"helper-extension-declined"`)
				writeHelperExtensionRequest(
					pendingExtensionResponseID,
					"_helper.unsupported",
					map[string]any{"value": "declined"},
				)
			}
			switch mode {
			case "exit_after_init":
				time.Sleep(100 * time.Millisecond)
				os.Exit(7)
			case "hang":
				time.Sleep(time.Hour)
				os.Exit(0)
			}
		case acpsdk.AgentMethodSessionNew:
			var params acpsdk.NewSessionRequest
			_ = json.Unmarshal(request.Params, &params)
			if !initialized {
				writeHelperError(request.ID, acpsdk.NewInvalidRequest("not initialized"))
				continue
			}
			if mode == "always_auth_required" || !authenticated {
				writeHelperError(request.ID, acpsdk.NewAuthRequired(helperAuthData()))
				if mode == "load_auth_block_read_once" {
					marker := os.Getenv("ACP_HELPER_BLOCK_READ_MARKER")
					if _, err := os.Stat(marker); os.IsNotExist(err) {
						if err := os.WriteFile(marker, []byte("blocked"), 0o600); err != nil {
							os.Exit(1)
						}
						time.Sleep(time.Hour)
					}
				}
				continue
			}
			if mode == "session_new_error" {
				writeHelperError(request.ID, &acpsdk.RequestError{
					Code:    -32603,
					Message: "new session failed",
					Data: map[string]any{
						"api_key": helperSensitiveAuthData,
					},
				})
				continue
			}
			sessionNewCount++
			if mode == "session_new_hang_once" && sessionNewCount == 1 {
				continue
			}
			sessionCount++
			sessionID := acpsdk.SessionId(fmt.Sprintf("helper-session-%d", sessionCount))
			sessions[sessionID] = struct{}{}
			sessionWorkDirs[sessionID] = params.Cwd
			if mode == "session_new_config_update" {
				writeHelperNotification(sessionID, acpsdk.SessionUpdate{
					ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
						ConfigOptions: helperSessionConfigOptions("model-2", true),
					},
				})
			}
			writeHelperResult(request.ID, acpsdk.NewSessionResponse{
				SessionId:     sessionID,
				ConfigOptions: helperSessionConfigOptions(model, readOnly),
				Meta:          helperEchoResponseMeta(echoMeta, params.Meta),
			})
			if mode == "load_session_block_read_once" && sessionCount == 2 {
				marker := os.Getenv("ACP_HELPER_BLOCK_READ_MARKER")
				if _, err := os.Stat(marker); os.IsNotExist(err) {
					if err := os.WriteFile(marker, []byte("blocked"), 0o600); err != nil {
						os.Exit(1)
					}
					time.Sleep(time.Hour)
				}
			}
		case acpsdk.AgentMethodSessionClose:
			if !initialized {
				writeHelperError(request.ID, acpsdk.NewInvalidRequest("not initialized"))
				continue
			}
			if marker := os.Getenv("ACP_HELPER_CLOSE_MARKER"); marker != "" {
				_ = os.WriteFile(marker, []byte("closed"), 0o600)
			}
			if mode == "close_hang" {
				continue
			}
			if mode == "close_error" ||
				mode == "prompt_cancel_hold_close_error" ||
				mode == "prompt_overflow_ignore_cancel_close_error" {
				writeHelperError(request.ID, acpsdk.NewInternalError("session close called"))
				continue
			}
			var params acpsdk.CloseSessionRequest
			_ = json.Unmarshal(request.Params, &params)
			if params.SessionId == pendingCancelSession {
				pendingCancelID = nil
				pendingCancelSession = ""
			}
			delete(sessions, params.SessionId)
			writeHelperResult(request.ID, acpsdk.CloseSessionResponse{
				Meta: helperEchoResponseMeta(echoMeta, params.Meta),
			})
		case acpsdk.AgentMethodSessionPrompt:
			var params acpsdk.PromptRequest
			if err := json.Unmarshal(request.Params, &params); err != nil {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(err.Error()))
				continue
			}
			if _, ok := sessions[params.SessionId]; !ok {
				writeHelperError(request.ID, &acpsdk.RequestError{
					Code:    -32002,
					Message: "Resource not found",
					Data:    map[string]any{"sessionId": params.SessionId},
				})
				continue
			}
			writeHelperMarker("ACP_HELPER_PROMPT_RECEIVED_MARKER")
			if len(pendingCancelID) > 0 {
				writeHelperError(
					request.ID,
					acpsdk.NewInternalError("prompt arrived before pending cancel completed"),
				)
				continue
			}
			promptCount++
			if mode == "load_disconnect_once" {
				marker := os.Getenv("ACP_HELPER_DISCONNECT_MARKER")
				if _, err := os.Stat(marker); os.IsNotExist(err) {
					if err := os.WriteFile(marker, []byte("disconnected"), 0o600); err != nil {
						os.Exit(1)
					}
					_ = os.Stdout.Close()
					time.Sleep(time.Hour)
				}
			}
			if mode == "load_prompt_error" {
				writeHelperError(request.ID, acpsdk.NewInvalidParams("prompt rejected"))
				continue
			}
			if mode == "workspace_parallel" {
				writeHelperNotification(params.SessionId, acpsdk.UpdateAgentMessageText("started"))
				if parallelPrompt == nil {
					parallelPrompt = &request
					parallelSession = params.SessionId
					continue
				}
				if parallelSession == params.SessionId {
					writeHelperError(request.ID, acpsdk.NewInternalError("same session prompts overlapped"))
					continue
				}
				writeHelperResult(parallelPrompt.ID, acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn})
			}
			if mode == "workspace" || mode == "load_workspace" || mode == "resume_workspace" {
				data, err := os.ReadFile(filepath.Join(sessionWorkDirs[params.SessionId], "shared.txt"))
				if err != nil {
					writeHelperError(request.ID, acpsdk.NewInternalError(err.Error()))
					continue
				}
				processDir, err := os.Getwd()
				if err != nil {
					writeHelperError(request.ID, acpsdk.NewInternalError(err.Error()))
					continue
				}
				encoded, _ := json.Marshal(map[string]string{
					"cwd": sessionWorkDirs[params.SessionId], "process_cwd": processDir, "content": string(data),
				})
				writeHelperNotification(params.SessionId, acpsdk.UpdateAgentMessageText(string(encoded)))
			}
			if mode == "prompt_media_echo" {
				encoded, err := json.Marshal(params.Prompt)
				if err != nil {
					writeHelperError(request.ID, acpsdk.NewInternalError(err.Error()))
					continue
				}
				writeHelperNotification(
					params.SessionId,
					acpsdk.UpdateAgentMessageText(string(encoded)),
				)
			}
			if mode == "prompt_process_exit" {
				exitMarker := os.Getenv("ACP_HELPER_PROCESS_EXIT_MARKER")
				if exitMarker == "" {
					writeHelperNotification(params.SessionId, acpsdk.UpdateAgentMessageText("partial"))
					os.Exit(7)
				}
				if _, err := os.Stat(exitMarker); os.IsNotExist(err) {
					if writeErr := os.WriteFile(exitMarker, []byte("exited"), 0o600); writeErr != nil {
						writeHelperError(request.ID, acpsdk.NewInternalError(writeErr.Error()))
						continue
					}
					writeHelperNotification(params.SessionId, acpsdk.UpdateAgentMessageText("partial"))
					os.Exit(7)
				}
			}
			if strings.HasPrefix(mode, "prompt_cancel_hold") {
				marker := os.Getenv("ACP_HELPER_CANCEL_MARKER")
				if marker == "" {
					pendingCancelID = append(json.RawMessage(nil), request.ID...)
					pendingCancelSession = params.SessionId
					continue
				}
				if _, err := os.Stat(marker); os.IsNotExist(err) {
					if writeErr := os.WriteFile(marker, []byte("holding"), 0o600); writeErr != nil {
						writeHelperError(request.ID, acpsdk.NewInternalError(writeErr.Error()))
						continue
					}
					pendingCancelID = append(json.RawMessage(nil), request.ID...)
					pendingCancelSession = params.SessionId
					continue
				}
			}
			if mode == "prompt_cancel" {
				pendingCancelID = append(json.RawMessage(nil), request.ID...)
				pendingCancelSession = params.SessionId
				continue
			}
			shouldDelayCancel := mode == "prompt_overflow_wait_cancel" && promptCount == 1
			if (mode == "prompt_overflow_ignore_cancel_once" ||
				mode == "prompt_overflow_ignore_cancel_close_error") &&
				promptCount == 1 {
				marker := os.Getenv("ACP_HELPER_OVERFLOW_MARKER")
				if marker == "" {
					shouldDelayCancel = true
				} else if _, err := os.Stat(marker); os.IsNotExist(err) {
					if writeErr := os.WriteFile(marker, []byte("overflowed"), 0o600); writeErr != nil {
						writeHelperError(request.ID, acpsdk.NewInternalError(writeErr.Error()))
						continue
					}
					shouldDelayCancel = true
				}
			}
			if shouldDelayCancel {
				for i := 0; i < defaultSessionUpdateQueueSize*2; i++ {
					writeHelperNotification(
						params.SessionId,
						acpsdk.UpdateAgentMessageText("x"),
					)
				}
				pendingCancelID = append(json.RawMessage(nil), request.ID...)
				pendingCancelSession = params.SessionId
				continue
			}
			if mode == "prompt_config_update" {
				model = "model-2"
				writeHelperNotification(
					params.SessionId,
					acpsdk.SessionUpdate{
						ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
							ConfigOptions: helperSessionConfigOptions(model, readOnly),
						},
					},
				)
			}
			helperWritePromptUpdates(params.SessionId, mode)
			writeHelperResult(request.ID, acpsdk.PromptResponse{
				StopReason: acpsdk.StopReasonEndTurn,
				Meta:       helperEchoResponseMeta(echoMeta, params.Meta),
				Usage: &acpsdk.Usage{
					InputTokens:  3,
					OutputTokens: 5,
					TotalTokens:  8,
				},
			})
		case acpsdk.AgentMethodSessionCancel:
			var params acpsdk.CancelNotification
			_ = json.Unmarshal(request.Params, &params)
			if mode == "prompt_overflow_ignore_cancel_once" ||
				mode == "prompt_overflow_ignore_cancel_close_error" ||
				strings.HasPrefix(mode, "prompt_cancel_hold") {
				continue
			}
			if len(pendingCancelID) > 0 && params.SessionId == pendingCancelSession {
				if mode == "prompt_overflow_wait_cancel" {
					time.Sleep(100 * time.Millisecond)
				}
				writeHelperResult(pendingCancelID, acpsdk.PromptResponse{
					StopReason: acpsdk.StopReasonCancelled,
				})
				pendingCancelID = nil
				pendingCancelSession = ""
			}
			continue
		case acpsdk.AgentMethodSessionResume:
			if !strings.HasPrefix(mode, "resume_") {
				writeHelperError(request.ID, acpsdk.NewMethodNotFound(request.Method))
				continue
			}
			var params acpsdk.ResumeSessionRequest
			if err := json.Unmarshal(request.Params, &params); err != nil {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(err.Error()))
				continue
			}
			if mode == "resume_unknown" {
				writeHelperError(request.ID, helperUnknownSessionError(params.SessionId))
				continue
			}
			if mode == "resume_error" || mode == "resume_both_error" {
				writeHelperError(request.ID, acpsdk.NewInternalError("resume failed"))
				continue
			}
			sessions[params.SessionId] = struct{}{}
			sessionWorkDirs[params.SessionId] = params.Cwd
			writeHelperResult(request.ID, acpsdk.ResumeSessionResponse{
				ConfigOptions: helperSessionConfigOptions(model, readOnly),
				Meta:          helperEchoResponseMeta(echoMeta, params.Meta),
			})
		case acpsdk.AgentMethodSessionLoad:
			if mode == "resume_both_success" || mode == "resume_both_error" {
				writeHelperError(request.ID, acpsdk.NewInternalError("load must not be called"))
				continue
			}
			if !strings.HasPrefix(mode, "load_") && mode != "prompt_process_exit" {
				writeHelperError(request.ID, acpsdk.NewMethodNotFound(request.Method))
				continue
			}
			var params acpsdk.LoadSessionRequest
			if err := json.Unmarshal(request.Params, &params); err != nil {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(err.Error()))
				continue
			}
			if mode == "load_auth_required" && !authenticated {
				writeHelperError(request.ID, acpsdk.NewAuthRequired(helperAuthData()))
				continue
			}
			if mode == "load_unknown" {
				writeHelperError(request.ID, helperUnknownSessionError(params.SessionId))
				continue
			}
			if mode == "load_error" {
				writeHelperError(request.ID, acpsdk.NewInternalError("load failed"))
				continue
			}
			sessions[params.SessionId] = struct{}{}
			sessionWorkDirs[params.SessionId] = params.Cwd
			if mode == "load_config_update" {
				writeHelperNotification(params.SessionId, acpsdk.SessionUpdate{
					ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
						ConfigOptions: helperSessionConfigOptions("model-2", true),
					},
				})
			}
			writeHelperResult(request.ID, acpsdk.LoadSessionResponse{
				ConfigOptions: helperSessionConfigOptions(model, readOnly),
				Meta:          helperEchoResponseMeta(echoMeta, params.Meta),
			})
		case acpsdk.AgentMethodSessionSetConfigOption:
			if marker := os.Getenv("ACP_HELPER_CONFIG_SET_MARKER"); marker != "" {
				_ = os.WriteFile(marker, []byte("received"), 0o600)
			}
			if mode == "config_set_hang" {
				continue
			}
			var params acpsdk.SetSessionConfigOptionRequest
			if err := json.Unmarshal(request.Params, &params); err != nil {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(err.Error()))
				continue
			}
			var sessionID acpsdk.SessionId
			switch {
			case params.ValueId != nil:
				sessionID = params.ValueId.SessionId
			case params.Boolean != nil:
				sessionID = params.Boolean.SessionId
			default:
				writeHelperError(request.ID, acpsdk.NewInvalidParams("missing config option value"))
				continue
			}
			if mode == "load_config_unknown_once" && !configUnknownSent {
				configUnknownSent = true
				delete(sessions, sessionID)
				writeHelperError(request.ID, helperUnknownSessionError(sessionID))
				continue
			}
			if _, ok := sessions[sessionID]; !ok {
				writeHelperError(request.ID, helperUnknownSessionError(sessionID))
				continue
			}
			if mode == "set_config_error" {
				writeHelperError(request.ID, acpsdk.NewInternalError("set config failed"))
				continue
			}
			switch {
			case params.ValueId != nil:
				if params.ValueId.ConfigId != "model" ||
					(params.ValueId.Value != "model-1" &&
						params.ValueId.Value != "model-2") {
					writeHelperError(request.ID, acpsdk.NewInvalidParams("unknown select config option"))
					continue
				}
				model = string(params.ValueId.Value)
			case params.Boolean != nil:
				if params.Boolean.ConfigId != "read_only" {
					writeHelperError(request.ID, acpsdk.NewInvalidParams("unknown boolean config option"))
					continue
				}
				readOnly = params.Boolean.Value
			}
			writeHelperResult(request.ID, acpsdk.SetSessionConfigOptionResponse{
				ConfigOptions: helperSessionConfigOptions(model, readOnly),
				Meta:          helperEchoResponseMeta(echoMeta, sessionConfigRequestMeta(params)),
			})
		case acpsdk.AgentMethodAuthenticate:
			authCalls++
			if authCalls > 1 {
				writeHelperError(request.ID, acpsdk.NewInternalError("authenticate called more than once"))
				continue
			}
			var params acpsdk.AuthenticateRequest
			if err := json.Unmarshal(request.Params, &params); err != nil {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(err.Error()))
				continue
			}
			if params.MethodId != "agent-login" || params.Meta["tenant"] != "acme" {
				writeHelperError(request.ID, acpsdk.NewInvalidParams(map[string]any{
					"methodId": params.MethodId,
					"meta":     params.Meta,
				}))
				continue
			}
			if mode == "authenticate_error" {
				writeHelperError(request.ID, &acpsdk.RequestError{
					Code:    -32603,
					Message: "authenticate failed",
					Data: map[string]any{
						"api_key": helperSensitiveAuthData,
					},
				})
				continue
			}
			authenticated = true
			writeHelperResult(request.ID, acpsdk.AuthenticateResponse{
				Meta: helperEchoResponseMeta(echoMeta, params.Meta),
			})
		default:
			writeHelperError(request.ID, acpsdk.NewMethodNotFound(request.Method))
		}
	}
}

type helperRequest struct {
	ID     json.RawMessage      `json:"id"`
	Method string               `json:"method"`
	Params json.RawMessage      `json:"params"`
	Result json.RawMessage      `json:"result"`
	Error  *acpsdk.RequestError `json:"error"`
}

func validateHelperInitializeRequest(request acpsdk.InitializeRequest) error {
	if request.ProtocolVersion != supportedProtocolVersion {
		return fmt.Errorf("protocol version = %d, want %d", request.ProtocolVersion, supportedProtocolVersion)
	}
	expectedTerminalAuth := os.Getenv("ACP_HELPER_EXPECT_TERMINAL_AUTH") == "1"
	if request.ClientCapabilities.Auth.Terminal != expectedTerminalAuth {
		return fmt.Errorf(
			"auth.terminal capability = %t, want %t",
			request.ClientCapabilities.Auth.Terminal,
			expectedTerminalAuth,
		)
	}
	if request.ClientCapabilities.Fs.ReadTextFile || request.ClientCapabilities.Fs.WriteTextFile {
		return fmt.Errorf("file system capability was advertised")
	}
	if request.ClientCapabilities.Terminal {
		return fmt.Errorf("terminal capability was advertised")
	}
	if request.ClientCapabilities.Session == nil ||
		request.ClientCapabilities.Session.ConfigOptions == nil ||
		request.ClientCapabilities.Session.ConfigOptions.Boolean == nil {
		return fmt.Errorf("boolean session config capability was not advertised")
	}
	return nil
}

func helperInitializeResponse() acpsdk.InitializeResponse {
	return helperInitializeResponseForMode("")
}

func helperInitializeResponseForMode(mode string) acpsdk.InitializeResponse {
	sessionCapabilities := acpsdk.SessionCapabilities{
		Close: &acpsdk.SessionCloseCapabilities{},
	}
	if mode == "prompt_cancel_hold_no_close" {
		sessionCapabilities.Close = nil
	}
	loadSession := true
	if strings.HasPrefix(mode, "resume_") {
		loadSession = false
		sessionCapabilities.Resume = &acpsdk.SessionResumeCapabilities{}
	}
	if mode == "resume_both_success" || mode == "resume_both_error" {
		loadSession = true
		sessionCapabilities.Resume = &acpsdk.SessionResumeCapabilities{}
	}
	if mode == "new_only" {
		loadSession = false
	}
	promptCapabilities := acpsdk.PromptCapabilities{}
	if mode == "prompt_media_echo" {
		promptCapabilities.Image = true
		promptCapabilities.Audio = true
		promptCapabilities.EmbeddedContext = true
	}
	return acpsdk.InitializeResponse{
		ProtocolVersion: supportedProtocolVersion,
		AgentCapabilities: acpsdk.AgentCapabilities{
			LoadSession:         loadSession,
			PromptCapabilities:  promptCapabilities,
			SessionCapabilities: sessionCapabilities,
		},
		AgentInfo: &acpsdk.Implementation{
			Name:    "helper-agent",
			Version: "1.2.3",
		},
		AuthMethods: []acpsdk.AuthMethod{
			{
				Agent: &acpsdk.AuthMethodAgent{
					Id:   "agent-login",
					Name: "Agent login",
				},
			},
			{
				Terminal: &acpsdk.AuthMethodTerminalInline{
					Id:   "terminal-login",
					Name: "Terminal login",
					Type: "terminal",
				},
			},
		},
	}
}

func helperUnknownSessionError(sessionID acpsdk.SessionId) *acpsdk.RequestError {
	return &acpsdk.RequestError{
		Code:    -32002,
		Message: "Resource not found",
		Data:    map[string]any{"sessionId": sessionID},
	}
}

func writeHelperResult(id json.RawMessage, result any) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeHelperError(id json.RawMessage, requestErr *acpsdk.RequestError) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   requestErr,
	})
}

func helperAuthData() map[string]any {
	return map[string]any{
		"loginUrl": "https://example.test/login",
	}
}

func helperEchoResponseMeta(enabled bool, meta map[string]any) map[string]any {
	if !enabled {
		return nil
	}
	return meta
}

func sessionConfigRequestMeta(request acpsdk.SetSessionConfigOptionRequest) map[string]any {
	switch {
	case request.ValueId != nil:
		return request.ValueId.Meta
	case request.Boolean != nil:
		return request.Boolean.Meta
	default:
		return nil
	}
}

func helperSessionConfigOptions(model string, readOnly bool) []acpsdk.SessionConfigOption {
	modelCategory := acpsdk.SessionConfigOptionCategoryModel
	modelValues := acpsdk.SessionConfigSelectOptionsUngrouped{
		{
			Value:       "model-1",
			Name:        "Model 1",
			Description: acpsdk.Ptr("The first model"),
		},
		{
			Value: "model-2",
			Name:  "Model 2",
		},
	}
	return []acpsdk.SessionConfigOption{
		{
			Select: &acpsdk.SessionConfigOptionSelect{
				Id:           "model",
				Name:         "Model",
				Description:  acpsdk.Ptr("Select the model"),
				Category:     &modelCategory,
				Type:         "select",
				CurrentValue: acpsdk.SessionConfigValueId(model),
				Options: acpsdk.SessionConfigSelectOptions{
					Ungrouped: &modelValues,
				},
			},
		},
		{
			Boolean: &acpsdk.SessionConfigOptionBoolean{
				Id:           "read_only",
				Name:         "Read Only",
				Description:  acpsdk.Ptr("Prevent file modifications"),
				Type:         "boolean",
				CurrentValue: readOnly,
			},
		},
	}
}

func helperWritePromptUpdates(sessionID acpsdk.SessionId, mode string) {
	if mode == "prompt_overflow" {
		for i := 0; i < defaultSessionUpdateQueueSize*2; i++ {
			writeHelperNotification(sessionID, acpsdk.UpdateAgentMessageText("x"))
		}
		return
	}
	if mode == "prompt_tool_result" {
		writeHelperNotification(sessionID, acpsdk.StartToolCall(
			"tool-1",
			"Read file",
			acpsdk.WithStartRawInput(map[string]any{"path": "file.txt"}),
		))
		status := acpsdk.ToolCallStatusCompleted
		writeHelperNotification(sessionID, acpsdk.SessionUpdate{
			ToolCallUpdate: &acpsdk.SessionToolCallUpdate{
				ToolCallId: "tool-1",
				Status:     &status,
				RawOutput:  "file contents",
			},
		})
		return
	}
	if mode != "prompt_stream" {
		return
	}
	writeHelperNotification(sessionID, acpsdk.UpdateAgentThoughtText("thinking"))
	writeHelperNotification(sessionID, acpsdk.UpdateAgentMessageText("hello"))
	writeHelperNotification(
		sessionID,
		acpsdk.StartToolCall(
			"tool-1",
			"Read file",
			acpsdk.WithStartKind(acpsdk.ToolKindRead),
			acpsdk.WithStartRawInput(map[string]any{"path": "file.txt"}),
		),
	)
	writeHelperNotification(sessionID, acpsdk.UpdatePlan(acpsdk.PlanEntry{
		Content:  "Inspect file",
		Priority: acpsdk.PlanEntryPriorityHigh,
		Status:   acpsdk.PlanEntryStatusInProgress,
	}))
	writeHelperNotification(sessionID, acpsdk.UpdateAgentMessageText(" world"))
}

func writeHelperNotification(sessionID acpsdk.SessionId, update acpsdk.SessionUpdate) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"jsonrpc": "2.0",
		"method":  acpsdk.ClientMethodSessionUpdate,
		"params": acpsdk.SessionNotification{
			SessionId: sessionID,
			Update:    update,
		},
	})
}

func writeHelperMarker(envName string) {
	path := os.Getenv(envName)
	if path == "" {
		return
	}
	_ = os.WriteFile(path, []byte("ready"), 0o600)
}

func writeHelperExtensionNotification(method string, params any) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func writeHelperExtensionRequest(id json.RawMessage, method string, params any) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
}
