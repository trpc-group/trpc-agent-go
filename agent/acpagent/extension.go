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
)

// ErrExtensionMethodNotHandled indicates that an ExtensionMethodHandler does
// not support the received ACP extension method. The ACPAgent responds with
// MethodNotFound for extension requests and ignores the error for extension
// notifications.
var ErrExtensionMethodNotHandled = errors.New("acpagent: extension method not handled")

// ExtensionMethodCall describes one inbound ACP extension method call.
//
// ACP extension method names begin with an underscore. The same handler is
// used for extension requests and notifications. For notifications, the
// handler result is ignored.
type ExtensionMethodCall struct {
	// Method is the ACP extension method name.
	Method string
	// Params contains the raw JSON parameters.
	Params json.RawMessage
}

// ExtensionMethodHandler handles inbound ACP extension methods.
//
// A handler may be called concurrently. It should decode Params without
// retaining references to the slice, return promptly, and return
// ErrExtensionMethodNotHandled for methods it does not support. Slow work
// should be dispatched asynchronously.
type ExtensionMethodHandler interface {
	// HandleExtensionMethod handles one inbound ACP extension method.
	//
	// For extension requests, a JSON-serializable result is returned to the
	// agent. For notifications, the result is ignored.
	HandleExtensionMethod(
		ctx context.Context,
		call ExtensionMethodCall,
	) (any, error)
}

// ExtensionMethodHandlerFunc adapts a function into an ExtensionMethodHandler.
type ExtensionMethodHandlerFunc func(
	context.Context,
	ExtensionMethodCall,
) (any, error)

// HandleExtensionMethod implements ExtensionMethodHandler.
func (f ExtensionMethodHandlerFunc) HandleExtensionMethod(
	ctx context.Context,
	call ExtensionMethodCall,
) (any, error) {
	if f == nil {
		return nil, ErrExtensionMethodNotHandled
	}
	return f(ctx, call)
}
