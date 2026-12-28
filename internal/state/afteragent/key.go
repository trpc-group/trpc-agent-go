//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package afteragent defines invocation state shared by callbacks and transfer handling.
package afteragent

// PendingReplacement identifies an empty or partial custom response before OnEvent runs.
const PendingReplacement = "internal.afteragent.pending_replacement"

// DeliveryFailed marks an AfterAgent replacement that could not be sent.
const DeliveryFailed = "internal.afteragent.delivery_failed"
