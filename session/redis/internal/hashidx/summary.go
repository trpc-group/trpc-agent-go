//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package hashidx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/redis/internal/util"
)

// =============================================================================
// Summary Operations
// =============================================================================

// Summary storage uses a String key containing a JSON map of all filterKey summaries:
//   Key:   hashidx:sesssum:appName:{userID}:sessionID
//   Type:  String
//   Value: JSON(map[filterKey]*session.Summary)

const summaryNilError = "summary is nil"

// CreateSummary creates or updates a summary for the session.
// Uses Lua script to atomically merge filterKey summary only if newer.
// TTL is set atomically inside the Lua script to avoid orphan keys without expiry.
// UpdatedAt is normalized to UTC before serialization so that the Lua-side
// lexicographic comparison of ISO 8601 strings equals chronological order.
//
// It reports the set-if-newer classification. A stale write is a no-op with no
// error, including when a supplied generation is zero, missing, or no longer
// matches the session. A successful script execution never becomes a
// caller-visible error just because the reply is unrecognized;
// that reply is classified as unknown instead of stored or stale.
func (c *Client) CreateSummary(
	ctx context.Context,
	key session.Key,
	filterKey string,
	sum *session.Summary,
	ttl time.Duration,
	expectedGeneration ...time.Time,
) (write util.SummaryWriteResult, err error) {
	return c.createSummary(ctx, key, filterKey, sum, ttl, nil, false, expectedGeneration...)
}

// CreateSummaryIfPrior writes only if the original generation and branch
// summary still match. A nil prior means the filter entry must not exist.
func (c *Client) CreateSummaryIfPrior(ctx context.Context, key session.Key, filterKey string,
	sum *session.Summary, ttl time.Duration, generation time.Time, prior *session.Summary,
) (util.SummaryWriteResult, error) {
	return c.createSummary(ctx, key, filterKey, sum, ttl, prior, true, generation)
}

func (c *Client) createSummary(
	ctx context.Context, key session.Key, filterKey string, sum *session.Summary,
	ttl time.Duration, prior *session.Summary, comparePrior bool, expectedGeneration ...time.Time,
) (write util.SummaryWriteResult, err error) {
	if sum == nil {
		return util.SummaryWriteUnknown, errors.New(summaryNilError)
	}
	// Normalize to UTC so Lua string comparison of "updated_at" is correct.
	normalized := sum.Clone()
	normalized.UpdatedAt = sum.UpdatedAt.UTC()

	payload, err := json.Marshal(normalized)
	if err != nil {
		return util.SummaryWriteUnknown, fmt.Errorf("marshal summary failed: %w", err)
	}

	ttlSeconds := int64(0)
	if ttl > 0 {
		ttlSeconds = int64(ttl.Seconds())
	}

	sumKey := c.keys.SummaryKey(key)

	keys, args := []string{sumKey}, []any{filterKey, string(payload), ttlSeconds}
	if len(expectedGeneration) > 0 {
		if expectedGeneration[0].IsZero() {
			return util.SummaryWriteStale, nil
		}
		keys = append(keys, c.keys.SessionMetaKey(key))
		args = append(args, expectedGeneration[0].Format(time.RFC3339Nano))
	}
	if comparePrior {
		// JSON null means the branch entry must be absent; an omitted ARGV
		// leaves ordinary and generation-only callers unchanged.
		expected, err := json.Marshal(prior)
		if err != nil {
			return util.SummaryWriteUnknown, fmt.Errorf("marshal prior summary: %w", err)
		}
		args = append(args, string(expected))
	}
	result, err := c.runScript(ctx, luaSummarySetIfNewer, keys, args...).Result()
	if err != nil {
		return util.SummaryWriteUnknown, fmt.Errorf("store summary failed: %w", err)
	}
	return util.ParseSummaryWriteResult(result), nil
}

// GetSummary retrieves all summaries for the session.
func (c *Client) GetSummary(ctx context.Context, key session.Key) (map[string]*session.Summary, error) {
	sumKey := c.keys.SummaryKey(key)

	bytes, err := c.client.Get(ctx, sumKey).Bytes()
	if err == redis.Nil || len(bytes) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get summary failed: %w", err)
	}

	var summaries map[string]*session.Summary
	if err := json.Unmarshal(bytes, &summaries); err != nil {
		return nil, fmt.Errorf("unmarshal summary failed: %w", err)
	}

	return summaries, nil
}
