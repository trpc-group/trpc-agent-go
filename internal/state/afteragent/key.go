//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package afteragent defines invocation state shared by callbacks and transfer handling.
package afteragent

import "trpc.group/trpc-go/trpc-agent-go/model"

// PendingReplacement identifies a custom response that needs OnEvent to turn it into a reply.
const PendingReplacement = "internal.afteragent.pending_replacement"

// DeliveryFailed marks an AfterAgent replacement that could not be sent.
const DeliveryFailed = "internal.afteragent.delivery_failed"

// IsTransferReply reports whether a response supersedes an earlier transfer reply.
// A superseding response may still be incomplete or filtered before delivery.
func IsTransferReply(r *model.Response) bool {
	return r != nil && !r.IsPartial && len(r.Choices) > 0 &&
		(r.Choices[0].Message.Role == model.RoleAssistant || r.IsFinalResponse())
}
