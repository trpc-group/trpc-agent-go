//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package replaytest

import (
	"fmt"
	"sort"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func (want *ReloadExpectation) validate(step string) error {
	if want.Messages == nil && len(want.State) == 0 {
		return fmt.Errorf("step %q has empty reload expectation", step)
	}
	if len(want.Messages) > maxReplayEvents {
		return fmt.Errorf("step %q: too many expected messages", step)
	}
	seen := make(map[string]bool, len(want.Messages))
	total := 0
	for _, msg := range want.Messages {
		if msg.LogicalID == "" || seen[msg.LogicalID] {
			return fmt.Errorf("step %q: expected message IDs must be unique and non-empty", step)
		}
		if err := validateBoundedUTF8String("expected logical ID", msg.LogicalID, maxReplayIdentifierSize); err != nil {
			return err
		}
		if err := validateBoundedUTF8String("expected message text", msg.Text, maxReplayEventSize); err != nil {
			return err
		}
		if err := validateBoundedUTF8String("expected message role", string(msg.Role), maxReplayIdentifierSize); err != nil {
			return err
		}
		total += len(msg.Text) + len(msg.LogicalID) + len(msg.Role)
		if total > maxReplayEventsTotalSize {
			return fmt.Errorf("step %q: expected transcript exceeds size limit", step)
		}
		seen[msg.LogicalID] = true
	}
	return validateStateKeys(step, StateScopeSession, want.State, nil)
}

func (want *ReloadExpectation) check(sess *session.Session) error {
	if want == nil {
		return nil
	}
	if want.Messages != nil {
		if err := checkReloadMessages(sess, want.Messages); err != nil {
			return err
		}
	}
	if len(want.State) == 0 {
		return nil
	}

	keys := make([]string, 0, len(want.State))
	for key := range want.State {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value, ok := sess.GetState(key)
		if !ok {
			return fmt.Errorf("reloaded session is missing state key %q", key)
		}
		if !equivalentStateValue(value, want.State[key]) {
			return fmt.Errorf("reloaded session state differs at key %q", key)
		}
	}
	return nil
}

func checkReloadMessages(sess *session.Session, want []ExpectedMessage) error {
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	if len(sess.Events) != len(want) {
		return fmt.Errorf("reloaded session has %d events, expected %d", len(sess.Events), len(want))
	}
	for i, expected := range want {
		evt := &sess.Events[i]
		id, ok, err := event.GetExtension[string](evt, logicalEventIDExtension)
		if err != nil {
			return fmt.Errorf("reloaded event %d: %w", i, err)
		}
		if !ok || id != expected.LogicalID {
			return fmt.Errorf("reloaded event %d has logical ID %q, expected %q", i, id, expected.LogicalID)
		}
		if evt.Response == nil || len(evt.Response.Choices) == 0 || evt.Response.Choices[0].Message.Content != expected.Text {
			return fmt.Errorf("reloaded event %d (%q) differs at choices/0/message/content", i, id)
		}
		if expected.Role != "" && evt.Response.Choices[0].Message.Role != expected.Role {
			return fmt.Errorf("reloaded event %d (%q) differs at choices/0/message/role", i, id)
		}
	}
	return nil
}
