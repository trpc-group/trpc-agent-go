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
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestRecoveryErrorCodesPreserveCausesAndSurviveEventSerialization(t *testing.T) {
	t.Parallel()
	unknown := &acpsdk.RequestError{Code: -32002, Message: "session missing"}
	for _, tc := range []struct {
		name  string
		cause error
		code  string
	}{
		{"resume unknown", &sessionRPCError{Operation: sessionAcquisitionResume, Err: unknown}, ErrorCodeSessionUnknown},
		{"load unknown", &sessionRPCError{Operation: sessionAcquisitionLoad, Err: unknown}, ErrorCodeSessionUnknown},
		{"unsupported", ErrSessionRecoveryUnsupported, ErrorCodeSessionRecoveryUnsupported},
		{"timeout", context.DeadlineExceeded, ErrorCodeSessionRecoveryFailed},
		{"metadata", &metaProviderError{Err: unknown}, ErrorCodeSessionRecoveryFailed},
		{"authentication", errors.New("authentication failed"), ErrorCodeSessionRecoveryFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := sessionRecoveryFailure(tc.cause)
			require.ErrorIs(t, err, tc.cause)
			if errors.Is(tc.cause, unknown) {
				var requestErr *acpsdk.RequestError
				require.ErrorAs(t, err, &requestErr)
				require.Same(t, unknown, requestErr)
			}
			// Reacquisition joins the retired binding with the recovery failure.
			joined := errors.Join(errSessionRetired, fmt.Errorf("wrapped: %w", err))
			var coded interface{ ErrorCode() string }
			require.ErrorAs(t, joined, &coded)
			require.Equal(t, tc.code, coded.ErrorCode())
			acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
			evt := acpAgent.promptTerminalErrorEvent(&agent.Invocation{InvocationID: "invocation"}, joined)
			data, marshalErr := json.Marshal(evt)
			require.NoError(t, marshalErr)
			var decoded event.Event
			require.NoError(t, json.Unmarshal(data, &decoded))
			require.Equal(t, "test-agent", decoded.Author)
			require.Equal(t, "invocation", decoded.InvocationID)
			require.Equal(t, model.ObjectTypeError, decoded.Object)
			require.True(t, decoded.Done)
			require.Equal(t, model.ErrorTypeRunError, decoded.Error.Type)
			require.Equal(t, tc.code, *decoded.Error.Code)
			require.Equal(t, joined.Error(), decoded.Error.Message)
		})
	}
}

func TestPromptErrorDoesNotAcquireRecoveryCode(t *testing.T) {
	t.Parallel()
	acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
	for _, err := range []error{
		errors.New("prompt failed"),
		&acpsdk.RequestError{Code: -32002, Message: "prompt session missing"},
		&sessionRPCError{Operation: sessionAcquisitionNew, Err: &acpsdk.RequestError{Code: -32002}},
		context.Canceled,
	} {
		evt := acpAgent.promptTerminalErrorEvent(&agent.Invocation{}, err)
		require.Nil(t, evt.Error.Code)
		require.Equal(t, err.Error(), evt.Error.Message)
	}
}

func TestRecoveryClassificationOverridesCodedMetadataCause(t *testing.T) {
	t.Parallel()
	code := "metadata_failure"
	cause := &model.ResponseError{Type: model.ErrorTypeRunError, Code: &code, Message: "metadata rejected"}
	err := sessionRecoveryFailure(&metaProviderError{Err: cause})
	var coded interface{ ErrorCode() string }
	require.ErrorAs(t, err, &coded)
	require.Equal(t, ErrorCodeSessionRecoveryFailed, coded.ErrorCode())
	require.ErrorIs(t, err, cause)
	var responseCause *model.ResponseError
	require.ErrorAs(t, err, &responseCause)
	require.Same(t, cause, responseCause)
	responseErr := model.ResponseErrorFromError(err, model.ErrorTypeRunError)
	// The shared converter retains the cause's fields. ACP applies its own
	// recovery classification only when constructing an ACP terminal event.
	require.Equal(t, "metadata_failure", *responseErr.Code)
	require.Equal(t, cause.Message, responseErr.Message)
	acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
	joined := errors.Join(errSessionRetired, fmt.Errorf("wrapped: %w", err))
	evt := acpAgent.promptTerminalErrorEvent(&agent.Invocation{}, joined)
	require.Equal(t, ErrorCodeSessionRecoveryFailed, *evt.Error.Code)
	require.Equal(t, joined.Error(), evt.Error.Message)
	require.Equal(t, "metadata_failure", *cause.Code)
	require.Equal(t, "metadata rejected", cause.Message)
}
