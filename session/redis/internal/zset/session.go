//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package zset implements the ZSet-based Redis session storage logic.
// Events are stored directly in ZSet with timestamp as score.
package zset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/redis/internal/util"
)

// Config holds configuration for ZSet session storage client.
type Config struct {
	SessionTTL time.Duration
	// TrackEventTTL controls track event expiration. Nil falls back to
	// SessionTTL, and non-positive values disable expiration.
	TrackEventTTL     *time.Duration
	AppStateTTL       time.Duration
	UserStateTTL      time.Duration
	SessionEventLimit int
	KeyPrefix         string // Prefix for legacy keys
	// DisableScriptCache runs Lua scripts via EVAL instead of the EVALSHA-first
	// Script.Run. Enable for proxy/cluster backends whose script cache is not
	// reliably maintained (e.g. a Tendis cluster fronted by twemproxy).
	DisableScriptCache bool
}

func (cfg Config) effectiveTrackEventTTL() time.Duration {
	if cfg.TrackEventTTL != nil {
		return *cfg.TrackEventTTL
	}
	return cfg.SessionTTL
}

// Client implements ZSet session storage logic.
type Client struct {
	client redis.UniversalClient
	cfg    Config
}

var errSessionStateNotFound = errors.New("session not found")

// NewClient creates a new ZSet client.
func NewClient(client redis.UniversalClient, cfg Config) *Client {
	return &Client{
		client: client,
		cfg:    cfg,
	}
}

// runScript executes a Lua script against the redis client. By default it uses
// Script.Run (EVALSHA first, EVAL fallback on NOSCRIPT). When cfg.DisableScriptCache
// is set it uses Script.Eval directly, suited to proxy/cluster backends whose script
// cache is not reliably kept (e.g. a Tendis cluster fronted by twemproxy).
func (c *Client) runScript(
	ctx context.Context, script *redis.Script, keys []string, args ...any,
) *redis.Cmd {
	if c.cfg.DisableScriptCache {
		return script.Eval(ctx, c.client, keys, args...)
	}
	return script.Run(ctx, c.client, keys, args...)
}

// SessionState is the state of a session (ZSet structure).
type SessionState struct {
	ID    string           `json:"id"`
	State session.StateMap `json:"state"`
	// Generation fences coordinated state initialization across session recreation.
	// An empty value identifies a legacy record and is populated on first use.
	Generation string `json:"generation,omitempty"`
	// TrackSequence allocates exact sorted-set scores in the event write transaction.
	TrackSequence uint64    `json:"trackSequence,omitempty,string"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

func buildListedSession(
	appName, userID string,
	sessState *SessionState,
	events []event.Event,
	trackEvents map[session.Track][]session.TrackEvent,
	appState, userState session.StateMap,
) *session.Session {
	options := []session.SessionOptions{
		session.WithSessionState(sessState.State),
		session.WithSessionCreatedAt(sessState.CreatedAt),
		session.WithSessionUpdatedAt(sessState.UpdatedAt),
	}
	if events != nil {
		options = append(options, session.WithSessionEvents(events))
	}

	sess := session.NewSession(appName, userID, sessState.ID, options...)
	if len(trackEvents) > 0 {
		util.AttachTrackEvents(sess, []map[session.Track][]session.TrackEvent{trackEvents})
	}
	sess.ServiceMeta = map[string]string{util.ServiceMetaStorageTypeKey: util.StorageTypeZset}
	return util.MergeState(appState, userState, sess)
}

// CreateSession creates a new session using ZSet logic.
// SessionID must be provided by the caller; empty SessionID returns an error.
func (c *Client) CreateSession(
	ctx context.Context,
	key session.Key,
	state session.StateMap,
) (*session.Session, error) {
	if key.SessionID == "" {
		return nil, fmt.Errorf("sessionID is required")
	}

	sessState := &SessionState{
		ID:         key.SessionID,
		State:      make(session.StateMap),
		Generation: uuid.NewString(),
		UpdatedAt:  time.Now(),
		CreatedAt:  time.Now(),
	}
	for k, v := range state {
		if v == nil {
			sessState.State[k] = nil
			continue
		}
		copiedValue := make([]byte, len(v))
		copy(copiedValue, v)
		sessState.State[k] = copiedValue
	}

	sessKey := c.sessionStateKey(key)
	userStateKey := c.userStateKey(key)
	appStateKey := c.appStateKey(key.AppName)

	sessBytes, err := json.Marshal(sessState)
	if err != nil {
		return nil, fmt.Errorf("marshal session failed: %w", err)
	}

	pipe := c.client.Pipeline()
	pipe.HSet(ctx, sessKey, key.SessionID, sessBytes)
	if c.cfg.SessionTTL > 0 {
		pipe.Expire(ctx, sessKey, c.cfg.SessionTTL)
	}
	userStateCmd := pipe.HGetAll(ctx, userStateKey)
	appStateCmd := pipe.HGetAll(ctx, appStateKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("create session (zset) failed: %w", err)
	}

	appState, err := util.ProcessStateCmd(appStateCmd)
	if err != nil {
		return nil, err
	}
	userState, err := util.ProcessStateCmd(userStateCmd)
	if err != nil {
		return nil, err
	}

	sess := session.NewSession(
		key.AppName, key.UserID, key.SessionID,
		session.WithSessionState(sessState.State),
		session.WithSessionCreatedAt(sessState.CreatedAt),
		session.WithSessionUpdatedAt(sessState.UpdatedAt),
	)
	// Inject ZSet version tag into ServiceMeta (not persisted, memory only)
	sess.ServiceMeta = map[string]string{util.ServiceMetaStorageTypeKey: util.StorageTypeZset}

	return util.MergeState(appState, userState, sess), nil
}

// GetSession retrieves a session using ZSet logic.
func (c *Client) GetSession(
	ctx context.Context,
	key session.Key,
	limit int,
	afterTime time.Time,
) (*session.Session, error) {
	sessState, summariesCmd, appState, userState, err := c.fetchSessionMeta(ctx, key)
	if err != nil {
		return nil, err
	}
	if sessState == nil {
		return nil, nil // Not found
	}

	events, err := c.getEventsList(ctx, []session.Key{key}, limit, afterTime)
	if err != nil {
		return nil, fmt.Errorf("get events (zset) failed: %w", err)
	}

	sess := session.NewSession(
		key.AppName, key.UserID, key.SessionID,
		session.WithSessionState(sessState.State),
		session.WithSessionEvents(util.NormalizeSessionEvents(events)),
		session.WithSessionCreatedAt(sessState.CreatedAt),
		session.WithSessionUpdatedAt(sessState.UpdatedAt),
	)

	trackEvents, err := c.getTrackEvents(ctx, []session.Key{key}, []*SessionState{sessState}, limit, afterTime)
	if err != nil {
		return nil, fmt.Errorf("get track events (zset) failed: %w", err)
	}
	util.AttachTrackEvents(sess, trackEvents)
	util.AttachSummaries(sess, summariesCmd)

	// Inject ZSet version tag into ServiceMeta (not persisted, memory only)
	sess.ServiceMeta = map[string]string{util.ServiceMetaStorageTypeKey: util.StorageTypeZset}

	return util.MergeState(appState, userState, sess), nil
}

// Exists checks if a session exists in ZSet storage.
func (c *Client) Exists(ctx context.Context, key session.Key) (bool, error) {
	exists, err := c.client.HExists(ctx, c.sessionStateKey(key), key.SessionID).Result()
	if err != nil {
		return false, fmt.Errorf("check session exists (zset): %w", err)
	}
	return exists, nil
}

// ExistsPipelined adds a ZSet session existence check to the pipeline.
// Returns the BoolCmd that can be evaluated after pipeline execution.
func (c *Client) ExistsPipelined(ctx context.Context, pipe redis.Pipeliner, key session.Key) *redis.BoolCmd {
	return pipe.HExists(ctx, c.sessionStateKey(key), key.SessionID)
}

// AppendEvent persists an event to ZSet storage.
func (c *Client) AppendEvent(ctx context.Context, key session.Key, event *event.Event) error {
	eventBytes, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal event failed: %w", err)
	}

	return c.updateSessionStateCAS(
		ctx,
		key,
		func(_ *redis.Tx, sessState *SessionState) error {
			sessState.UpdatedAt = time.Now()
			session.ApplyEventStateDeltaMap(sessState.State, event)
			return nil
		},
		func(pipe redis.Pipeliner) {
			if event.Response == nil || event.IsPartial || !event.IsValidContent() {
				return
			}
			pipe.ZAdd(ctx, c.eventKey(key), redis.Z{
				Score:  float64(event.Timestamp.UnixNano()),
				Member: eventBytes,
			})
			if c.cfg.SessionTTL > 0 {
				pipe.Expire(ctx, c.eventKey(key), c.cfg.SessionTTL)
			}
		},
	)
}

// ListSessions lists sessions in ZSet.
// When listOnlyMeta is true, events and track events are not loaded from Redis.
func (c *Client) ListSessions(
	ctx context.Context,
	key session.UserKey,
	limit int,
	afterTime time.Time,
	listOnlyMeta bool,
) ([]*session.Session, error) {
	pipe := c.client.Pipeline()
	sessKey := session.Key{AppName: key.AppName, UserID: key.UserID}
	userStateCmd := pipe.HGetAll(ctx, c.userStateKey(sessKey))
	appStateCmd := pipe.HGetAll(ctx, c.appStateKey(sessKey.AppName))
	sessStatesCmd := pipe.HGetAll(ctx, c.sessionStateKey(sessKey))
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, fmt.Errorf("get session state failed: %w", err)
	}

	sessStates, err := processSessStateCmdList(sessStatesCmd)
	if err == redis.Nil || len(sessStates) == 0 {
		return []*session.Session{}, nil
	}
	if err != nil {
		return nil, err
	}

	appState, err := util.ProcessStateCmd(appStateCmd)
	if err != nil {
		return nil, err
	}
	userState, err := util.ProcessStateCmd(userStateCmd)
	if err != nil {
		return nil, err
	}

	sessList := make([]*session.Session, 0, len(sessStates))

	if listOnlyMeta {
		for _, sessState := range sessStates {
			sessList = append(sessList, buildListedSession(
				key.AppName, key.UserID, sessState, nil, nil, appState, userState,
			))
		}
		return sessList, nil
	}

	sessionKeys := make([]session.Key, 0, len(sessStates))
	for _, sessState := range sessStates {
		sessionKeys = append(sessionKeys, session.Key{
			AppName:   key.AppName,
			UserID:    key.UserID,
			SessionID: sessState.ID,
		})
	}
	events, err := c.getEventsList(ctx, sessionKeys, limit, afterTime)
	if err != nil {
		return nil, fmt.Errorf("get events failed: %w", err)
	}
	trackEvents, err := c.getTrackEvents(ctx, sessionKeys, sessStates, limit, afterTime)
	if err != nil {
		return nil, fmt.Errorf("get track events: %w", err)
	}
	if len(trackEvents) != len(sessStates) {
		return nil, fmt.Errorf("track events count mismatch: got %d, want %d", len(trackEvents), len(sessStates))
	}

	for i, sessState := range sessStates {
		sessList = append(sessList, buildListedSession(
			key.AppName, key.UserID, sessState, events[i], trackEvents[i], appState, userState,
		))
	}
	return sessList, nil
}

// UpdateSessionState updates session state in ZSet.
func (c *Client) UpdateSessionState(ctx context.Context, key session.Key, state session.StateMap) error {
	return c.updateSessionStateCAS(
		ctx,
		key,
		func(_ *redis.Tx, sessState *SessionState) error {
			for k, v := range state {
				if v == nil {
					sessState.State[k] = nil
					continue
				}
				copiedValue := make([]byte, len(v))
				copy(copiedValue, v)
				sessState.State[k] = copiedValue
			}
			sessState.UpdatedAt = time.Now()
			return nil
		},
		nil,
	)
}

// DeleteSession deletes a session in ZSet.
func (c *Client) DeleteSession(ctx context.Context, key session.Key) error {
	txPipe := c.client.TxPipeline()
	txPipe.HDel(ctx, c.sessionStateKey(key), key.SessionID)
	txPipe.HDel(ctx, c.sessionSummaryKey(key), key.SessionID)
	txPipe.Del(ctx, c.eventKey(key))
	tracks, err := c.listTracksForDelete(ctx, key)
	if err != nil {
		return fmt.Errorf("list tracks: %w", err)
	}
	for _, track := range tracks {
		txPipe.Del(ctx, c.trackKey(key, track), c.trackCursorKey(key, track))
	}
	txPipe.Del(ctx, c.trackIndexKey(key))
	if _, err := txPipe.Exec(ctx); err != nil && err != redis.Nil {
		return fmt.Errorf("delete session state failed: %w", err)
	}
	return nil
}

// AppendTrackEvent persists a track event to ZSet storage.
func (c *Client) AppendTrackEvent(ctx context.Context, key session.Key, trackEvent *session.TrackEvent) error {
	var sequence uint64
	eventBytes, err := json.Marshal(trackEvent)
	if err != nil {
		return fmt.Errorf("marshal track event failed: %w", err)
	}

	return c.updateSessionStateCAS(
		ctx,
		key,
		func(tx *redis.Tx, sessState *SessionState) error {
			// Legacy writers can drop unknown session metadata. Recover the
			// track's high-water mark before allocating another sequence.
			sequence, err = nextTrackSequence(ctx, tx, c.trackCursorKey(key, trackEvent.Track), sessState.TrackSequence)
			if err != nil {
				return err
			}
			sessState.TrackSequence = sequence

			// The leading field sorts after legacy {"track":...} members and
			// orders equal timestamps by a fixed-width append sequence.
			eventBytes, err = json.Marshal(struct {
				Sequence string `json:"z_sequence"`
				session.TrackEvent
			}{fmt.Sprintf("%020d", sequence), *trackEvent})
			if err != nil {
				return err
			}
			sess := &session.Session{
				ID:      key.SessionID,
				AppName: key.AppName,
				UserID:  key.UserID,
				State:   sessState.State,
			}
			if err := sess.AppendTrackEvent(trackEvent); err != nil {
				return err
			}
			sessState.State = sess.SnapshotState()
			sessState.UpdatedAt = sess.UpdatedAt
			return nil
		},
		func(pipe redis.Pipeliner) {
			trackKey := c.trackKey(key, trackEvent.Track)
			trackIndexKey := c.trackIndexKey(key)
			cursorKey := c.trackCursorKey(key, trackEvent.Track)
			pipe.ZAdd(ctx, cursorKey, redis.Z{Score: float64(sequence), Member: eventBytes})
			pipe.ZAdd(ctx, trackKey, redis.Z{
				Score:  float64(trackEvent.Timestamp.UnixNano()),
				Member: eventBytes,
			})
			pipe.SAdd(ctx, trackIndexKey, string(trackEvent.Track))
			trackTTL := c.cfg.effectiveTrackEventTTL()
			if trackTTL > 0 {
				pipe.Expire(ctx, trackKey, trackTTL)
				pipe.Expire(ctx, cursorKey, trackTTL)
				pipe.Expire(ctx, trackIndexKey, trackTTL)
			} else if c.cfg.TrackEventTTL != nil {
				pipe.Persist(ctx, trackKey)
				pipe.Persist(ctx, cursorKey)
				pipe.Persist(ctx, trackIndexKey)
			}
		},
	)
}

func (c *Client) updateSessionStateCAS(
	ctx context.Context,
	key session.Key,
	mutate func(tx *redis.Tx, sessState *SessionState) error,
	extra func(pipe redis.Pipeliner),
) error {
	sessKey := c.sessionStateKey(key)
	retryDelay := 5 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		err := c.client.Watch(ctx, func(tx *redis.Tx) error {
			stateBytes, err := tx.HGet(ctx, sessKey, key.SessionID).Bytes()
			if err == redis.Nil {
				return errSessionStateNotFound
			}
			if err != nil {
				return fmt.Errorf("get session state failed: %w", err)
			}

			sessState := &SessionState{}
			if err := json.Unmarshal(stateBytes, sessState); err != nil {
				return fmt.Errorf("unmarshal session state failed: %w", err)
			}
			if sessState.State == nil {
				sessState.State = make(session.StateMap)
			}
			if err := mutate(tx, sessState); err != nil {
				return err
			}

			updatedStateBytes, err := json.Marshal(sessState)
			if err != nil {
				return fmt.Errorf("marshal session state failed: %w", err)
			}

			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.HSet(ctx, sessKey, key.SessionID, string(updatedStateBytes))
				if c.cfg.SessionTTL > 0 {
					pipe.Expire(ctx, sessKey, c.cfg.SessionTTL)
				}
				if extra != nil {
					extra(pipe)
				}
				return nil
			})
			return err
		}, sessKey)
		if err == nil {
			return nil
		}
		if errors.Is(err, errSessionStateNotFound) {
			return fmt.Errorf("session not found")
		}
		if err == redis.TxFailedErr {
			timer := time.NewTimer(retryDelay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return ctx.Err()
			case <-timer.C:
			}
			if retryDelay < 100*time.Millisecond {
				retryDelay *= 2
				if retryDelay > 100*time.Millisecond {
					retryDelay = 100 * time.Millisecond
				}
			}
			continue
		}
		return err
	}
}

// Internal methods

func (c *Client) fetchSessionMeta(
	ctx context.Context,
	key session.Key,
) (*SessionState, *redis.StringCmd, session.StateMap, session.StateMap, error) {
	sessKey := c.sessionStateKey(key)
	userStateKey := c.userStateKey(key)
	appStateKey := c.appStateKey(key.AppName)
	sessSummaryKey := c.sessionSummaryKey(key)

	pipe := c.client.Pipeline()
	userStateCmd := pipe.HGetAll(ctx, userStateKey)
	appStateCmd := pipe.HGetAll(ctx, appStateKey)
	sessCmd := pipe.HGet(ctx, sessKey, key.SessionID)
	summariesCmd := pipe.HGet(ctx, sessSummaryKey, key.SessionID)

	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, nil, nil, nil, fmt.Errorf("get session state failed: %w", err)
	}

	sessState, err := processSessionStateCmd(sessCmd)
	if err != nil || sessState == nil {
		return sessState, nil, nil, nil, err
	}

	appState, err := util.ProcessStateCmd(appStateCmd)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	userState, err := util.ProcessStateCmd(userStateCmd)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	return sessState, summariesCmd, appState, userState, nil
}

func (c *Client) appendSessionTTL(
	ctx context.Context,
	pipe redis.Pipeliner,
	key session.Key,
	sessKey string,
	sessSummaryKey string,
	appStateKey string,
	userStateKey string,
) {
	if c.cfg.SessionTTL > 0 {
		pipe.Expire(ctx, sessKey, c.cfg.SessionTTL)
		pipe.Expire(ctx, c.eventKey(key), c.cfg.SessionTTL)
		pipe.Expire(ctx, sessSummaryKey, c.cfg.SessionTTL)
	}
	if c.cfg.AppStateTTL > 0 {
		pipe.Expire(ctx, appStateKey, c.cfg.AppStateTTL)
	}
	if c.cfg.UserStateTTL > 0 {
		pipe.Expire(ctx, userStateKey, c.cfg.UserStateTTL)
	}
}

func (c *Client) getEventsList(
	ctx context.Context,
	sessionKeys []session.Key,
	limit int,
	afterTime time.Time,
) ([][]event.Event, error) {
	pipe := c.client.Pipeline()
	for _, key := range sessionKeys {
		pipe.ZRange(ctx, c.eventKey(key), 0, -1)
	}
	cmds, err := pipe.Exec(ctx)
	if err != nil && err != redis.Nil {
		return nil, fmt.Errorf("get events failed: %w", err)
	}

	sessEventsList := make([][]event.Event, 0, len(cmds))
	for _, cmd := range cmds {
		eventCmd, ok := cmd.(*redis.StringSliceCmd)
		if !ok {
			return nil, fmt.Errorf("get events failed: %w", err)
		}
		events, err := util.ProcessEventCmd(ctx, eventCmd)
		if err != nil {
			return nil, fmt.Errorf("process event cmd failed: %w", err)
		}
		sess := &session.Session{
			Events: events,
		}
		if limit <= 0 {
			limit = c.cfg.SessionEventLimit
		}
		sess.ApplyEventFiltering(session.WithEventNum(limit), session.WithEventTime(afterTime))
		sessEventsList = append(sessEventsList, sess.Events)
	}
	return sessEventsList, nil
}

func (c *Client) listTracksForSession(ctx context.Context, key session.Key) ([]session.Track, error) {
	bytes, err := c.client.HGet(ctx, c.sessionStateKey(key), key.SessionID).Bytes()
	if err != nil {
		if err == redis.Nil {
			return nil, nil
		}
		return nil, err
	}
	sessState := &SessionState{}
	if err := json.Unmarshal(bytes, sessState); err != nil {
		return nil, err
	}
	return session.TracksFromState(sessState.State)
}

func (c *Client) listTracksForDelete(ctx context.Context, key session.Key) ([]session.Track, error) {
	tracks, err := c.listTracksForSession(ctx, key)
	if err != nil {
		return nil, err
	}
	indexedTracks, err := c.client.SMembers(ctx, c.trackIndexKey(key)).Result()
	if err != nil && err != redis.Nil {
		return nil, err
	}
	return mergeTrackNames(tracks, indexedTracks), nil
}

func mergeTrackNames(tracks []session.Track, indexedTracks []string) []session.Track {
	if len(indexedTracks) == 0 {
		return tracks
	}
	result := make([]session.Track, 0, len(tracks)+len(indexedTracks))
	seen := make(map[session.Track]struct{}, len(tracks)+len(indexedTracks))
	for _, track := range tracks {
		if _, ok := seen[track]; ok {
			continue
		}
		seen[track] = struct{}{}
		result = append(result, track)
	}
	for _, indexedTrack := range indexedTracks {
		track := session.Track(indexedTrack)
		if _, ok := seen[track]; ok {
			continue
		}
		seen[track] = struct{}{}
		result = append(result, track)
	}
	return result
}

func (c *Client) getTrackEvents(
	ctx context.Context,
	sessionKeys []session.Key,
	sessionStates []*SessionState,
	limit int,
	afterTime time.Time,
) ([]map[session.Track][]session.TrackEvent, error) {
	if len(sessionKeys) == 0 {
		return nil, nil
	}
	trackLists, err := buildTrackLists(sessionStates)
	if err != nil {
		return nil, err
	}
	return c.getTrackEventsByTrackLists(ctx, sessionKeys, trackLists, limit, afterTime)
}

// GetTrackEvents retrieves persisted track events for the given session tracks.
func (c *Client) GetTrackEvents(
	ctx context.Context,
	key session.Key,
	tracks []session.Track,
	limit int,
	afterTime time.Time,
) (map[session.Track][]session.TrackEvent, error) {
	if len(tracks) == 0 {
		return make(map[session.Track][]session.TrackEvent), nil
	}
	results, err := c.getTrackEventsByTrackLists(ctx, []session.Key{key}, [][]session.Track{tracks}, limit, afterTime)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return make(map[session.Track][]session.TrackEvent), nil
	}
	return results[0], nil
}

func (c *Client) getTrackEventsByTrackLists(
	ctx context.Context,
	sessionKeys []session.Key,
	trackLists [][]session.Track,
	limit int,
	afterTime time.Time,
) ([]map[session.Track][]session.TrackEvent, error) {
	queries := make([]*trackQuery, 0)
	dataPipe := c.client.Pipeline()
	minScore := fmt.Sprintf("%d", afterTime.UnixNano())
	maxScore := fmt.Sprintf("%d", time.Now().UnixNano())
	for i, key := range sessionKeys {
		tracks := trackLists[i]
		for _, track := range tracks {
			trackKey := c.trackKey(key, track)
			zrangeBy := &redis.ZRangeBy{
				Min: minScore,
				Max: maxScore,
			}
			if limit > 0 {
				zrangeBy.Offset = 0
				zrangeBy.Count = int64(limit)
			}
			cmd := dataPipe.ZRevRangeByScore(ctx, trackKey, zrangeBy)
			queries = append(queries, &trackQuery{
				sessionIdx: i,
				track:      track,
				cmd:        cmd,
			})
		}
	}

	if len(queries) == 0 {
		return newTrackResults(len(sessionKeys)), nil
	}

	if _, err := dataPipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, fmt.Errorf("get track events: %w", err)
	}
	return collectTrackQueryResults(queries, len(sessionKeys))
}

// Helpers - Key generation functions

// prefixedKey adds the configured key prefix to the given base key.
func (c *Client) prefixedKey(base string) string {
	if c.cfg.KeyPrefix != "" {
		return c.cfg.KeyPrefix + ":" + base
	}
	return base
}

// appStateKey returns the Redis key for app state (with prefix).
func (c *Client) appStateKey(appName string) string {
	return c.prefixedKey(fmt.Sprintf("appstate:{%s}", appName))
}

// userStateKey returns the Redis key for user state (with prefix).
func (c *Client) userStateKey(key session.Key) string {
	return c.prefixedKey(fmt.Sprintf("userstate:{%s}:%s", key.AppName, key.UserID))
}

// eventKey returns the Redis key for session events (with prefix).
func (c *Client) eventKey(key session.Key) string {
	return c.prefixedKey(fmt.Sprintf("event:{%s}:%s:%s", key.AppName, key.UserID, key.SessionID))
}

// trackKey returns the Redis key for track events (with prefix).
func (c *Client) trackKey(key session.Key, track session.Track) string {
	return c.prefixedKey(fmt.Sprintf("track:{%s}:%s:%s:%s", key.AppName, key.UserID, key.SessionID, track))
}

// trackCursorKey isolates the append-order index from user-chosen track names.
func (c *Client) trackCursorKey(key session.Key, track session.Track) string {
	return c.prefixedKey(fmt.Sprintf("trackcursor:{%s}:%s:%s:%s", key.AppName, key.UserID, key.SessionID, track))
}

// trackIndexKey returns the Redis key for session track names.
func (c *Client) trackIndexKey(key session.Key) string {
	return c.prefixedKey(fmt.Sprintf("trackidx:{%s}:%s:%s", key.AppName, key.UserID, key.SessionID))
}

// sessionStateKey returns the Redis key for session state (with prefix).
func (c *Client) sessionStateKey(key session.Key) string {
	return c.prefixedKey(fmt.Sprintf("sess:{%s}:%s", key.AppName, key.UserID))
}

// sessionSummaryKey returns the Redis key for session summaries (with prefix).
func (c *Client) sessionSummaryKey(key session.Key) string {
	return c.prefixedKey(fmt.Sprintf("sesssum:{%s}:%s", key.AppName, key.UserID))
}

// UpdateAppState updates app-level state in ZSet.
func (c *Client) UpdateAppState(ctx context.Context, appName string, state session.StateMap, ttl time.Duration) error {
	pipe := c.client.TxPipeline()
	appStateKey := c.appStateKey(appName)
	for k, v := range state {
		k = strings.TrimPrefix(k, session.StateAppPrefix)
		pipe.HSet(ctx, appStateKey, k, v)
	}
	if ttl > 0 {
		pipe.Expire(ctx, appStateKey, ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("update app state (zset): %w", err)
	}
	return nil
}

// ListAppStates lists app-level states in ZSet.
func (c *Client) ListAppStates(ctx context.Context, appName string) (session.StateMap, error) {
	appState, err := c.client.HGetAll(ctx, c.appStateKey(appName)).Result()
	if err == redis.Nil {
		return make(session.StateMap), nil
	}
	if err != nil {
		return nil, fmt.Errorf("list app states (zset): %w", err)
	}
	result := make(session.StateMap)
	for k, v := range appState {
		result[k] = []byte(v)
	}
	return result, nil
}

// DeleteAppState deletes a key from app-level state in ZSet.
func (c *Client) DeleteAppState(ctx context.Context, appName string, key string) error {
	if _, err := c.client.HDel(ctx, c.appStateKey(appName), key).Result(); err != nil {
		return fmt.Errorf("delete app state (zset): %w", err)
	}
	return nil
}

// UpdateUserState updates user-level state in ZSet.
func (c *Client) UpdateUserState(ctx context.Context, userKey session.UserKey, state session.StateMap, ttl time.Duration) error {
	pipe := c.client.TxPipeline()
	userStateKey := c.userStateKey(session.Key{AppName: userKey.AppName, UserID: userKey.UserID})
	for k, v := range state {
		k = strings.TrimPrefix(k, session.StateUserPrefix)
		pipe.HSet(ctx, userStateKey, k, v)
	}
	if ttl > 0 {
		pipe.Expire(ctx, userStateKey, ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("update user state (zset): %w", err)
	}
	return nil
}

// ListUserStates lists user-level states in ZSet.
func (c *Client) ListUserStates(ctx context.Context, userKey session.UserKey) (session.StateMap, error) {
	userState, err := c.client.HGetAll(ctx, c.userStateKey(session.Key{AppName: userKey.AppName, UserID: userKey.UserID})).Result()
	if err == redis.Nil {
		return make(session.StateMap), nil
	}
	if err != nil {
		return nil, fmt.Errorf("list user states (zset): %w", err)
	}
	result := make(session.StateMap)
	for k, v := range userState {
		result[k] = []byte(v)
	}
	return result, nil
}

// DeleteUserState deletes a key from user-level state in ZSet.
func (c *Client) DeleteUserState(ctx context.Context, userKey session.UserKey, key string) error {
	if _, err := c.client.HDel(ctx, c.userStateKey(session.Key{AppName: userKey.AppName, UserID: userKey.UserID}), key).Result(); err != nil {
		return fmt.Errorf("delete user state (zset): %w", err)
	}
	return nil
}

// GetAppStateKey returns the Redis key for app state (without prefix, for external use).
func GetAppStateKey(appName string) string {
	return fmt.Sprintf("appstate:{%s}", appName)
}

// GetUserStateKey returns the Redis key for user state (without prefix, for external use).
func GetUserStateKey(key session.Key) string {
	return fmt.Sprintf("userstate:{%s}:%s", key.AppName, key.UserID)
}

// GetEventKey returns the Redis key for session events (without prefix, for external use).
func GetEventKey(key session.Key) string {
	return fmt.Sprintf("event:{%s}:%s:%s", key.AppName, key.UserID, key.SessionID)
}

// GetTrackKey returns the Redis key for track events (without prefix, for external use).
func GetTrackKey(key session.Key, track session.Track) string {
	return fmt.Sprintf("track:{%s}:%s:%s:%s", key.AppName, key.UserID, key.SessionID, track)
}

// GetSessionStateKey returns the Redis key for session state (without prefix, for external use).
func GetSessionStateKey(key session.Key) string {
	return fmt.Sprintf("sess:{%s}:%s", key.AppName, key.UserID)
}

// GetSessionSummaryKey returns the Redis key for session summaries (without prefix, for external use).
func GetSessionSummaryKey(key session.Key) string {
	return fmt.Sprintf("sesssum:{%s}:%s", key.AppName, key.UserID)
}

func processSessionStateCmd(cmd *redis.StringCmd) (*SessionState, error) {
	bytes, err := cmd.Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get session state failed: %w", err)
	}
	sessState := &SessionState{}
	if err := json.Unmarshal(bytes, sessState); err != nil {
		return nil, fmt.Errorf("unmarshal session state failed: %w", err)
	}
	return sessState, nil
}

func processSessStateCmdList(cmd *redis.MapStringStringCmd) ([]*SessionState, error) {
	statesBytes, err := cmd.Result()
	if err == redis.Nil || len(statesBytes) == 0 {
		return []*SessionState{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("redis session service get session states failed: %w", err)
	}
	sessStates := make([]*SessionState, 0, len(statesBytes))
	for _, sessState := range statesBytes {
		state := &SessionState{}
		if err := json.Unmarshal([]byte(sessState), state); err != nil {
			return nil, fmt.Errorf("unmarshal session state failed: %w", err)
		}
		sessStates = append(sessStates, state)
	}
	return sessStates, nil
}

func buildTrackLists(sessionStates []*SessionState) ([][]session.Track, error) {
	trackLists := make([][]session.Track, len(sessionStates))
	for i := range sessionStates {
		tracks, err := session.TracksFromState(sessionStates[i].State)
		if err != nil {
			return nil, fmt.Errorf("get track list failed: %w", err)
		}
		trackLists[i] = tracks
	}
	return trackLists, nil
}

type trackQuery struct {
	sessionIdx int
	track      session.Track
	cmd        *redis.StringSliceCmd
}

func newTrackResults(count int) []map[session.Track][]session.TrackEvent {
	results := make([]map[session.Track][]session.TrackEvent, count)
	for i := range results {
		results[i] = make(map[session.Track][]session.TrackEvent)
	}
	return results
}

func collectTrackQueryResults(queries []*trackQuery, sessionCount int) ([]map[session.Track][]session.TrackEvent, error) {
	results := newTrackResults(sessionCount)
	for _, query := range queries {
		values, err := query.cmd.Result()
		if err != nil {
			if err == redis.Nil {
				continue
			}
			return nil, fmt.Errorf("get track events: %w", err)
		}
		events := make([]session.TrackEvent, 0, len(values))
		for _, raw := range values {
			var event session.TrackEvent
			if err := json.Unmarshal([]byte(raw), &event); err != nil {
				return nil, fmt.Errorf("unmarshal track event: %w", err)
			}
			events = append(events, event)
		}
		if len(events) > 1 {
			slices.Reverse(events)
		}
		results[query.sessionIdx][query.track] = events
	}
	return results, nil
}

// =============================================================================
// TrimConversations
// =============================================================================

const trimScanBatchSize int64 = 32

// TrimConversations trims recent conversations and returns the deleted events.
// A conversation is defined as all events sharing the same RequestID.
func (c *Client) TrimConversations(ctx context.Context, key session.Key, count int) ([]event.Event, error) {
	if count <= 0 {
		count = 1
	}

	eventKey := c.eventKey(key)
	targetReqIDs := make(map[string]struct{})
	var toDelete []any
	var deletedEvents []event.Event
	var offset int64
	stop := false

	for !stop {
		batch, err := c.client.ZRevRange(ctx, eventKey, offset, offset+trimScanBatchSize-1).Result()
		if err != nil && err != redis.Nil {
			return nil, fmt.Errorf("trim events: load events: %w", err)
		}
		if len(batch) == 0 {
			break
		}

		for _, raw := range batch {
			var evt event.Event
			if err := json.Unmarshal([]byte(raw), &evt); err != nil {
				return nil, fmt.Errorf("trim events: unmarshal event: %w", err)
			}
			if evt.RequestID == "" {
				continue
			}

			if _, ok := targetReqIDs[evt.RequestID]; !ok {
				if len(targetReqIDs) >= count {
					stop = true
					break
				}
				targetReqIDs[evt.RequestID] = struct{}{}
			}

			toDelete = append(toDelete, raw)
			deletedEvents = append(deletedEvents, evt)
		}

		if stop {
			break
		}
		offset += trimScanBatchSize
	}

	if len(toDelete) == 0 {
		return nil, nil
	}

	// Batch remove from ZSet and refresh TTL.
	pipe := c.client.TxPipeline()
	pipe.ZRem(ctx, eventKey, toDelete...)

	sessKey := c.sessionStateKey(key)
	sumKey := c.sessionSummaryKey(key)
	appStateKey := c.appStateKey(key.AppName)
	userStateKey := c.userStateKey(key)
	c.appendSessionTTL(ctx, pipe, key, sessKey, sumKey, appStateKey, userStateKey)

	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("trim events: remove events: %w", err)
	}

	// Reverse to return events in chronological order.
	slices.Reverse(deletedEvents)
	return deletedEvents, nil
}

// =============================================================================
// Summary Operations
// =============================================================================

// CreateSummary creates or updates a summary for the session.
// Uses Lua script to atomically merge filterKey summary only if newer.
//
// It reports the set-if-newer classification. A successful script execution
// never becomes a caller-visible error just because the reply is unrecognized;
// that reply is classified as unknown instead of stored or stale. The TTL
// refresh runs whenever the script itself succeeds, as it always has, because
// the stored key stays live either way.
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
	payload, err := json.Marshal(sum)
	if err != nil {
		return util.SummaryWriteUnknown, fmt.Errorf("marshal summary failed: %w", err)
	}

	sumKey := c.sessionSummaryKey(key)
	hashField := key.SessionID

	keys, args := []string{sumKey}, []any{hashField, filterKey, string(payload)}
	if len(expectedGeneration) > 0 {
		if expectedGeneration[0].IsZero() {
			return util.SummaryWriteStale, nil
		}
		keys = append(keys, c.sessionStateKey(key))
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
	result, err := c.runScript(ctx, luaSummariesSetIfNewer, keys, args...).Result()
	if err != nil {
		return util.SummaryWriteUnknown, fmt.Errorf("store summary (lua) failed: %w", err)
	}
	// A protected no-op must not refresh even the shared key TTL.
	if result == int64(-1) {
		return util.SummaryWriteStale, nil
	}
	write = util.ParseSummaryWriteResult(result)

	// A guarded conflict is a no-op, including for the shared summary TTL.
	if comparePrior && write != util.SummaryWriteApplied {
		return write, nil
	}

	if ttl > 0 {
		if err := c.client.Expire(ctx, sumKey, ttl).Err(); err != nil {
			return write, fmt.Errorf("expire summary failed: %w", err)
		}
	}

	return write, nil
}

// GetSummary retrieves summaries for the session.
func (c *Client) GetSummary(ctx context.Context, key session.Key) (map[string]*session.Summary, error) {
	sumKey := c.sessionSummaryKey(key)
	hashField := key.SessionID

	bytes, err := c.client.HGet(ctx, sumKey, hashField).Bytes()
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
