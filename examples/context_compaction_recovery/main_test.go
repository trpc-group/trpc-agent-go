//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package main

import (
	"strings"
	"testing"
)

func TestVerifyCapturedRequests(t *testing.T) {
	const placeholder = `[elided] Previous tool call succeeded.
event_id: evt-1
tool_call_id: call-1
reason: historical_compaction`
	raws := []string{tailorHeadMarker + tailorTailMarker, "tool result", placeholder, tailSentinel}
	if err := verifyCapturedRequests(raws, "evt-1", "call-1"); err != nil {
		t.Fatalf("recovered result rejected: %v", err)
	}
	for _, marker := range []string{"historical_compaction", "evt-1", "call-1"} {
		raws[2] = strings.Replace(placeholder, marker, "unrelated", 1)
		if err := verifyCapturedRequests(raws, "evt-1", "call-1"); err == nil {
			t.Errorf("accepted placeholder with wrong %q", marker)
		}
	}
}
