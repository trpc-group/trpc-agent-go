//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package externalization provides internal session content externalization.
package externalization

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/artifact"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const (
	artifactScheme = "artifact://"
	defaultMime    = "application/octet-stream"
)

var (
	// ErrArtifactServiceNil indicates content externalization needed an artifact
	// service but none was configured.
	ErrArtifactServiceNil = errors.New("session externalization: artifact service is nil")
	// ErrInvalidArtifactRef indicates an internal content reference cannot be
	// resolved into a pinned artifact name and version.
	ErrInvalidArtifactRef = errors.New("session externalization hydrate: invalid artifact ref")
)

// Config controls internal session content externalization.
type Config struct {
	Enabled bool
}

// Wrap wraps a session service with content externalization and hydration.
func Wrap(inner session.Service, artifactService artifact.Service, cfg Config) session.Service {
	if inner == nil || !cfg.Enabled {
		return inner
	}
	base := &Service{
		Service:         inner,
		artifactService: artifactService,
		cfg:             cfg,
	}
	return wrapOptionalInterfaces(base, inner)
}

// Service decorates a session service with content externalization.
type Service struct {
	session.Service
	artifactService artifact.Service
	cfg             Config
}

// The following wrapper types intentionally enumerate optional session service
// interface combinations. Go type assertions depend on the concrete wrapper's
// method set, so adding a new optional session interface requires extending
// this factory to preserve the wrapped backend's ok semantics.
type searchableService struct {
	*Service
	session.SearchableService
}

func (s *searchableService) SearchEvents(
	ctx context.Context,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	return s.Service.searchEvents(ctx, s.SearchableService, req)
}

type windowService struct {
	*Service
	session.WindowService
}

func (s *windowService) GetEventWindow(
	ctx context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	return s.Service.getEventWindow(ctx, s.WindowService, req)
}

type trackService struct {
	*Service
	session.TrackService
}

type trackEventReader interface {
	GetTrackEvents(ctx context.Context, key session.Key, track session.Track, opts ...session.Option) (*session.TrackEvents, error)
}

type searchableWindowService struct {
	*Service
	session.SearchableService
	session.WindowService
}

func (s *searchableWindowService) SearchEvents(
	ctx context.Context,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	return s.Service.searchEvents(ctx, s.SearchableService, req)
}

func (s *searchableWindowService) GetEventWindow(
	ctx context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	return s.Service.getEventWindow(ctx, s.WindowService, req)
}

type searchableTrackService struct {
	*Service
	session.SearchableService
	session.TrackService
}

func (s *searchableTrackService) SearchEvents(
	ctx context.Context,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	return s.Service.searchEvents(ctx, s.SearchableService, req)
}

type windowTrackService struct {
	*Service
	session.WindowService
	session.TrackService
}

func (s *windowTrackService) GetEventWindow(
	ctx context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	return s.Service.getEventWindow(ctx, s.WindowService, req)
}

type trackReaderService struct {
	*Service
	session.TrackService
	trackEventReader
}

type searchableWindowTrackService struct {
	*Service
	session.SearchableService
	session.WindowService
	session.TrackService
}

func (s *searchableWindowTrackService) SearchEvents(
	ctx context.Context,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	return s.Service.searchEvents(ctx, s.SearchableService, req)
}

func (s *searchableWindowTrackService) GetEventWindow(
	ctx context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	return s.Service.getEventWindow(ctx, s.WindowService, req)
}

type searchableWindowTrackReaderService struct {
	*Service
	session.SearchableService
	session.WindowService
	session.TrackService
	trackEventReader
}

func (s *searchableWindowTrackReaderService) SearchEvents(
	ctx context.Context,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	return s.Service.searchEvents(ctx, s.SearchableService, req)
}

func (s *searchableWindowTrackReaderService) GetEventWindow(
	ctx context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	return s.Service.getEventWindow(ctx, s.WindowService, req)
}

type searchableTrackReaderService struct {
	*Service
	session.SearchableService
	session.TrackService
	trackEventReader
}

func (s *searchableTrackReaderService) SearchEvents(
	ctx context.Context,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	return s.Service.searchEvents(ctx, s.SearchableService, req)
}

type windowTrackReaderService struct {
	*Service
	session.WindowService
	session.TrackService
	trackEventReader
}

func (s *windowTrackReaderService) GetEventWindow(
	ctx context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	return s.Service.getEventWindow(ctx, s.WindowService, req)
}

type stateUpdateService interface {
	UpdateSessionStateIfEmpty(context.Context, session.Key, session.StateMap) error
}

type conditionalStateUpdateService struct {
	*Service
	stateUpdateService
}

type conditionalStateUpdateSearchableService struct {
	*searchableService
	stateUpdateService
}

type conditionalStateUpdateWindowService struct {
	*windowService
	stateUpdateService
}

type conditionalStateUpdateTrackService struct {
	*trackService
	stateUpdateService
}

type conditionalStateUpdateSearchableWindowService struct {
	*searchableWindowService
	stateUpdateService
}

type conditionalStateUpdateSearchableTrackService struct {
	*searchableTrackService
	stateUpdateService
}

type conditionalStateUpdateWindowTrackService struct {
	*windowTrackService
	stateUpdateService
}

type conditionalStateUpdateTrackReaderService struct {
	*trackReaderService
	stateUpdateService
}

type conditionalStateUpdateSearchableWindowTrackService struct {
	*searchableWindowTrackService
	stateUpdateService
}

type conditionalStateUpdateSearchableWindowTrackReaderService struct {
	*searchableWindowTrackReaderService
	stateUpdateService
}

type conditionalStateUpdateSearchableTrackReaderService struct {
	*searchableTrackReaderService
	stateUpdateService
}

type conditionalStateUpdateWindowTrackReaderService struct {
	*windowTrackReaderService
	stateUpdateService
}

type stateInitializingService struct {
	*Service
	session.StateInitializationService
}

type stateInitializingSearchableService struct {
	*searchableService
	session.StateInitializationService
}

type stateInitializingWindowService struct {
	*windowService
	session.StateInitializationService
}

type stateInitializingTrackService struct {
	*trackService
	session.StateInitializationService
}

type stateInitializingSearchableWindowService struct {
	*searchableWindowService
	session.StateInitializationService
}

type stateInitializingSearchableTrackService struct {
	*searchableTrackService
	session.StateInitializationService
}

type stateInitializingWindowTrackService struct {
	*windowTrackService
	session.StateInitializationService
}

type stateInitializingTrackReaderService struct {
	*trackReaderService
	session.StateInitializationService
}

type stateInitializingSearchableWindowTrackService struct {
	*searchableWindowTrackService
	session.StateInitializationService
}

type stateInitializingSearchableWindowTrackReaderService struct {
	*searchableWindowTrackReaderService
	session.StateInitializationService
}

type stateInitializingSearchableTrackReaderService struct {
	*searchableTrackReaderService
	session.StateInitializationService
}

type stateInitializingWindowTrackReaderService struct {
	*windowTrackReaderService
	session.StateInitializationService
}

type stateInitializingConditionalStateUpdateService struct {
	*stateInitializingService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateSearchableService struct {
	*stateInitializingSearchableService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateWindowService struct {
	*stateInitializingWindowService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateTrackService struct {
	*stateInitializingTrackService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateSearchableWindowService struct {
	*stateInitializingSearchableWindowService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateSearchableTrackService struct {
	*stateInitializingSearchableTrackService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateWindowTrackService struct {
	*stateInitializingWindowTrackService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateTrackReaderService struct {
	*stateInitializingTrackReaderService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateSearchableWindowTrackService struct {
	*stateInitializingSearchableWindowTrackService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateSearchableWindowTrackReaderService struct {
	*stateInitializingSearchableWindowTrackReaderService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateSearchableTrackReaderService struct {
	*stateInitializingSearchableTrackReaderService
	stateUpdateService
}

type stateInitializingConditionalStateUpdateWindowTrackReaderService struct {
	*stateInitializingWindowTrackReaderService
	stateUpdateService
}

func wrapOptionalInterfaces(base *Service, inner session.Service) session.Service {
	wrapped := wrapExistingOptionalInterfaces(base, inner)
	if initializer, ok := inner.(session.StateInitializationService); ok {
		wrapped = wrapStateInitializationInterface(wrapped, initializer)
	}
	if updater, ok := inner.(stateUpdateService); ok {
		wrapped = wrapStateUpdateInterface(wrapped, updater)
	}
	return wrapped
}

func wrapExistingOptionalInterfaces(base *Service, inner session.Service) session.Service {
	searchable, hasSearch := inner.(session.SearchableService)
	window, hasWindow := inner.(session.WindowService)
	track, hasTrack := inner.(session.TrackService)
	reader, hasReader := inner.(trackEventReader)
	if hasTrack {
		return wrapTrackOptionalInterfaces(base, searchable, hasSearch, window, hasWindow, track, reader, hasReader)
	}
	switch {
	case hasSearch && hasWindow:
		return &searchableWindowService{
			Service:           base,
			SearchableService: searchable,
			WindowService:     window,
		}
	case hasSearch:
		return &searchableService{
			Service:           base,
			SearchableService: searchable,
		}
	case hasWindow:
		return &windowService{
			Service:       base,
			WindowService: window,
		}
	default:
		return base
	}
}

func wrapStateInitializationInterface(
	wrapped session.Service,
	initializer session.StateInitializationService,
) session.Service {
	switch service := wrapped.(type) {
	case *searchableWindowTrackReaderService:
		return &stateInitializingSearchableWindowTrackReaderService{
			searchableWindowTrackReaderService: service,
			StateInitializationService:         initializer,
		}
	case *searchableWindowTrackService:
		return &stateInitializingSearchableWindowTrackService{
			searchableWindowTrackService: service,
			StateInitializationService:   initializer,
		}
	case *searchableTrackReaderService:
		return &stateInitializingSearchableTrackReaderService{
			searchableTrackReaderService: service,
			StateInitializationService:   initializer,
		}
	case *windowTrackReaderService:
		return &stateInitializingWindowTrackReaderService{
			windowTrackReaderService:   service,
			StateInitializationService: initializer,
		}
	case *searchableWindowService:
		return &stateInitializingSearchableWindowService{
			searchableWindowService:    service,
			StateInitializationService: initializer,
		}
	case *searchableTrackService:
		return &stateInitializingSearchableTrackService{
			searchableTrackService:     service,
			StateInitializationService: initializer,
		}
	case *windowTrackService:
		return &stateInitializingWindowTrackService{
			windowTrackService:         service,
			StateInitializationService: initializer,
		}
	case *trackReaderService:
		return &stateInitializingTrackReaderService{
			trackReaderService:         service,
			StateInitializationService: initializer,
		}
	case *searchableService:
		return &stateInitializingSearchableService{
			searchableService:          service,
			StateInitializationService: initializer,
		}
	case *windowService:
		return &stateInitializingWindowService{
			windowService:              service,
			StateInitializationService: initializer,
		}
	case *trackService:
		return &stateInitializingTrackService{
			trackService:               service,
			StateInitializationService: initializer,
		}
	case *Service:
		return &stateInitializingService{
			Service:                    service,
			StateInitializationService: initializer,
		}
	default:
		return wrapped
	}
}

func wrapStateUpdateInterface(
	wrapped session.Service,
	updater stateUpdateService,
) session.Service {
	switch service := wrapped.(type) {
	case *stateInitializingSearchableWindowTrackReaderService:
		return &stateInitializingConditionalStateUpdateSearchableWindowTrackReaderService{
			stateInitializingSearchableWindowTrackReaderService: service,
			stateUpdateService: updater,
		}
	case *stateInitializingSearchableWindowTrackService:
		return &stateInitializingConditionalStateUpdateSearchableWindowTrackService{
			stateInitializingSearchableWindowTrackService: service,
			stateUpdateService:                            updater,
		}
	case *stateInitializingSearchableTrackReaderService:
		return &stateInitializingConditionalStateUpdateSearchableTrackReaderService{
			stateInitializingSearchableTrackReaderService: service,
			stateUpdateService:                            updater,
		}
	case *stateInitializingWindowTrackReaderService:
		return &stateInitializingConditionalStateUpdateWindowTrackReaderService{
			stateInitializingWindowTrackReaderService: service,
			stateUpdateService:                        updater,
		}
	case *stateInitializingSearchableWindowService:
		return &stateInitializingConditionalStateUpdateSearchableWindowService{
			stateInitializingSearchableWindowService: service,
			stateUpdateService:                       updater,
		}
	case *stateInitializingSearchableTrackService:
		return &stateInitializingConditionalStateUpdateSearchableTrackService{
			stateInitializingSearchableTrackService: service,
			stateUpdateService:                      updater,
		}
	case *stateInitializingWindowTrackService:
		return &stateInitializingConditionalStateUpdateWindowTrackService{
			stateInitializingWindowTrackService: service,
			stateUpdateService:                  updater,
		}
	case *stateInitializingTrackReaderService:
		return &stateInitializingConditionalStateUpdateTrackReaderService{
			stateInitializingTrackReaderService: service,
			stateUpdateService:                  updater,
		}
	case *stateInitializingSearchableService:
		return &stateInitializingConditionalStateUpdateSearchableService{
			stateInitializingSearchableService: service,
			stateUpdateService:                 updater,
		}
	case *stateInitializingWindowService:
		return &stateInitializingConditionalStateUpdateWindowService{
			stateInitializingWindowService: service,
			stateUpdateService:             updater,
		}
	case *stateInitializingTrackService:
		return &stateInitializingConditionalStateUpdateTrackService{
			stateInitializingTrackService: service,
			stateUpdateService:            updater,
		}
	case *stateInitializingService:
		return &stateInitializingConditionalStateUpdateService{
			stateInitializingService: service,
			stateUpdateService:       updater,
		}
	case *searchableWindowTrackReaderService:
		return &conditionalStateUpdateSearchableWindowTrackReaderService{
			searchableWindowTrackReaderService: service,
			stateUpdateService:                 updater,
		}
	case *searchableWindowTrackService:
		return &conditionalStateUpdateSearchableWindowTrackService{
			searchableWindowTrackService: service,
			stateUpdateService:           updater,
		}
	case *searchableTrackReaderService:
		return &conditionalStateUpdateSearchableTrackReaderService{
			searchableTrackReaderService: service,
			stateUpdateService:           updater,
		}
	case *windowTrackReaderService:
		return &conditionalStateUpdateWindowTrackReaderService{
			windowTrackReaderService: service,
			stateUpdateService:       updater,
		}
	case *searchableWindowService:
		return &conditionalStateUpdateSearchableWindowService{
			searchableWindowService: service,
			stateUpdateService:      updater,
		}
	case *searchableTrackService:
		return &conditionalStateUpdateSearchableTrackService{
			searchableTrackService: service,
			stateUpdateService:     updater,
		}
	case *windowTrackService:
		return &conditionalStateUpdateWindowTrackService{
			windowTrackService: service,
			stateUpdateService: updater,
		}
	case *trackReaderService:
		return &conditionalStateUpdateTrackReaderService{
			trackReaderService: service,
			stateUpdateService: updater,
		}
	case *searchableService:
		return &conditionalStateUpdateSearchableService{
			searchableService:  service,
			stateUpdateService: updater,
		}
	case *windowService:
		return &conditionalStateUpdateWindowService{
			windowService:      service,
			stateUpdateService: updater,
		}
	case *trackService:
		return &conditionalStateUpdateTrackService{
			trackService:       service,
			stateUpdateService: updater,
		}
	case *Service:
		return &conditionalStateUpdateService{
			Service:            service,
			stateUpdateService: updater,
		}
	default:
		return wrapped
	}
}

func wrapTrackOptionalInterfaces(
	base *Service,
	searchable session.SearchableService,
	hasSearch bool,
	window session.WindowService,
	hasWindow bool,
	track session.TrackService,
	reader trackEventReader,
	hasReader bool,
) session.Service {
	switch {
	case hasSearch && hasWindow && hasReader:
		return &searchableWindowTrackReaderService{
			Service:           base,
			SearchableService: searchable,
			WindowService:     window,
			TrackService:      track,
			trackEventReader:  reader,
		}
	case hasSearch && hasWindow:
		return &searchableWindowTrackService{
			Service:           base,
			SearchableService: searchable,
			WindowService:     window,
			TrackService:      track,
		}
	case hasSearch && hasReader:
		return &searchableTrackReaderService{
			Service:           base,
			SearchableService: searchable,
			TrackService:      track,
			trackEventReader:  reader,
		}
	case hasSearch:
		return &searchableTrackService{
			Service:           base,
			SearchableService: searchable,
			TrackService:      track,
		}
	case hasWindow && hasReader:
		return &windowTrackReaderService{
			Service:          base,
			WindowService:    window,
			TrackService:     track,
			trackEventReader: reader,
		}
	case hasWindow:
		return &windowTrackService{
			Service:       base,
			WindowService: window,
			TrackService:  track,
		}
	case hasReader:
		return &trackReaderService{
			Service:          base,
			TrackService:     track,
			trackEventReader: reader,
		}
	default:
		return &trackService{
			Service:      base,
			TrackService: track,
		}
	}
}

// CreateSession returns a caller-owned runtime session view.
func (s *Service) CreateSession(
	ctx context.Context,
	key session.Key,
	state session.StateMap,
	options ...session.Option,
) (*session.Session, error) {
	sess, err := s.Service.CreateSession(ctx, key, state, options...)
	if err != nil || sess == nil {
		return sess, err
	}
	// Keep the wrapper's runtime session view decoupled from the backend-owned
	// session value; AppendEvent maintains distinct runtime and persisted views.
	return sess.Clone(), nil
}

// AppendEvent externalizes supported inline content before persistence.
func (s *Service) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	evt *event.Event,
	options ...session.Option,
) error {
	if !s.cfg.Enabled || evt == nil {
		return s.Service.AppendEvent(ctx, sess, evt, options...)
	}
	if sess == nil {
		return session.ErrNilSession
	}
	info := sessionInfoFromSession(sess)
	persisted, saved, changed, err := externalizeEvent(
		ctx,
		evt,
		info,
		s.artifactService,
	)
	if err != nil {
		bestEffortDelete(ctx, s.artifactService, info, saved)
		return err
	}
	if !changed {
		return s.Service.AppendEvent(ctx, sess, evt, options...)
	}
	persistedSess := sess.Clone()
	beforeEvents := len(persistedSess.Events)
	if err := s.Service.AppendEvent(ctx, persistedSess, persisted, options...); err != nil {
		return err
	}
	if !appendObserved(persistedSess, persisted.ID, beforeEvents) {
		return nil
	}
	sess.UpdateUserSession(evt, options...)
	return nil
}

// GetSession hydrates internal content references before returning a session.
func (s *Service) GetSession(
	ctx context.Context,
	key session.Key,
	options ...session.Option,
) (*session.Session, error) {
	sess, err := s.Service.GetSession(ctx, key, options...)
	if err != nil || sess == nil || !s.cfg.Enabled {
		return sess, err
	}
	info := sessionInfoFromKey(key)
	return hydrateSession(ctx, sess, info, s.artifactService)
}

// ListSessions hydrates full session results. Metadata-only list calls skip
// hydration because they intentionally omit event payloads.
func (s *Service) ListSessions(
	ctx context.Context,
	userKey session.UserKey,
	options ...session.Option,
) ([]*session.Session, error) {
	sessions, err := s.Service.ListSessions(ctx, userKey, options...)
	if err != nil || !s.cfg.Enabled || listSessionOnlyMeta(options) {
		return sessions, err
	}
	for i, sess := range sessions {
		if sess == nil {
			continue
		}
		info := sessionInfoFromSession(sess)
		hydrated, err := hydrateSession(ctx, sess, info, s.artifactService)
		if err != nil {
			return nil, err
		}
		sessions[i] = hydrated
	}
	return sessions, nil
}

func (s *Service) searchEvents(
	ctx context.Context,
	searchable session.SearchableService,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	results, err := searchable.SearchEvents(ctx, req)
	if err != nil || !s.cfg.Enabled {
		return results, err
	}
	for i := range results {
		info := sessionInfoFromKey(results[i].SessionKey)
		evt, changed, err := hydrateEvent(ctx, &results[i].Event, info, s.artifactService)
		if err != nil {
			return nil, err
		}
		if changed {
			results[i].Event = *evt
		}
	}
	return results, nil
}

func (s *Service) getEventWindow(
	ctx context.Context,
	window session.WindowService,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	result, err := window.GetEventWindow(ctx, req)
	if err != nil || result == nil || !s.cfg.Enabled {
		return result, err
	}
	info := sessionInfoFromKey(result.SessionKey)
	for i := range result.Entries {
		evt, changed, err := hydrateEvent(ctx, &result.Entries[i].Event, info, s.artifactService)
		if err != nil {
			return nil, err
		}
		if changed {
			result.Entries[i].Event = *evt
		}
	}
	return result, nil
}

type externalizeTarget struct {
	data         []byte
	mimeType     string
	originalName string
	fromDataURL  bool
	apply        func(*model.ContentPart, *model.ContentRef)
}

var choiceMessageTargets = []func(*model.Choice) *model.Message{
	func(choice *model.Choice) *model.Message { return &choice.Message },
	func(choice *model.Choice) *model.Message { return &choice.Delta },
}

func externalizeEvent(
	ctx context.Context,
	evt *event.Event,
	info artifact.SessionInfo,
	svc artifact.Service,
) (*event.Event, []string, bool, error) {
	if evt == nil || evt.Response == nil {
		return evt, nil, false, nil
	}
	if !shouldPersistEvent(evt) {
		return evt, nil, false, nil
	}
	var (
		cloned  *event.Event
		saved   []string
		changed bool
	)
	for choiceIndex := range evt.Response.Choices {
		for _, target := range choiceMessageTargets {
			artifacts, externalized, err := externalizeChoiceMessage(
				ctx,
				evt,
				&cloned,
				choiceIndex,
				target,
				info,
				svc,
			)
			if err != nil {
				return nil, append(saved, artifacts...), true, err
			}
			if !externalized {
				continue
			}
			saved = append(saved, artifacts...)
			changed = true
		}
	}
	if !changed {
		return evt, nil, false, nil
	}
	return cloned, saved, true, nil
}

func externalizeChoiceMessage(
	ctx context.Context,
	evt *event.Event,
	cloned **event.Event,
	choiceIndex int,
	target func(*model.Choice) *model.Message,
	info artifact.SessionInfo,
	svc artifact.Service,
) ([]string, bool, error) {
	msg := target(&evt.Response.Choices[choiceIndex])
	if !hasExternalizableContent(*msg) {
		return nil, false, nil
	}
	if svc == nil {
		return nil, false, fmt.Errorf("session content externalization: %w", ErrArtifactServiceNil)
	}
	if *cloned == nil {
		*cloned = cloneEventForMutation(evt)
	}
	targetMsg := target(&(*cloned).Response.Choices[choiceIndex])
	artifacts, err := externalizeMessage(
		ctx,
		targetMsg,
		info,
		svc,
		evt.ID,
		evt.RequestID,
		choiceIndex,
	)
	return artifacts, true, err
}

func externalizeMessage(
	ctx context.Context,
	msg *model.Message,
	info artifact.SessionInfo,
	svc artifact.Service,
	eventID string,
	requestID string,
	choiceIndex int,
) ([]string, error) {
	saved := make([]string, 0)
	for partIndex := range msg.ContentParts {
		target, ok, err := externalizeTargetForPart(&msg.ContentParts[partIndex])
		if err != nil {
			return saved, err
		}
		if !ok {
			continue
		}
		filename := artifactName(target.data, target.mimeType, target.originalName)
		version, err := svc.SaveArtifact(ctx, info, filename, &artifact.Artifact{
			Data:     cloneBytes(target.data),
			MimeType: target.mimeType,
			Name:     target.originalName,
		})
		if err != nil {
			return saved, fmt.Errorf("session content externalization: save artifact %s: %w", filename, err)
		}
		saved = append(saved, filename)
		ref := &model.ContentRef{
			ArtifactRef:     fmt.Sprintf("%s%s@%d", artifactScheme, filename, version),
			ArtifactName:    filename,
			ArtifactVersion: version,
			MimeType:        target.mimeType,
			SizeBytes:       int64(len(target.data)),
			SHA256:          sha256Hex(target.data),
			OriginalName:    target.originalName,
			EventID:         eventID,
			RequestID:       requestID,
		}
		target.apply(&msg.ContentParts[partIndex], ref)
	}
	return saved, nil
}

func externalizeTargetForPart(part *model.ContentPart) (externalizeTarget, bool, error) {
	if part == nil || part.ContentRef != nil {
		return externalizeTarget{}, false, nil
	}
	switch part.Type {
	case model.ContentTypeImage:
		if part.Image == nil {
			return externalizeTarget{}, false, nil
		}
		if len(part.Image.Data) > 0 {
			data := cloneBytes(part.Image.Data)
			mimeType := imageMimeType(part.Image.Format)
			return externalizeTarget{
				data:     data,
				mimeType: mimeType,
				apply: func(p *model.ContentPart, ref *model.ContentRef) {
					p.Image.Data = nil
					p.ContentRef = ref
				},
			}, true, nil
		}
		if data, mimeType, ok, err := parseDataURL(part.Image.URL); ok || err != nil {
			if err != nil {
				return externalizeTarget{}, false, err
			}
			return externalizeTarget{
				data:        data,
				mimeType:    chooseNonEmpty(mimeType, imageMimeType(part.Image.Format)),
				fromDataURL: true,
				apply: func(p *model.ContentPart, ref *model.ContentRef) {
					p.Image.URL = ""
					p.ContentRef = ref
				},
			}, true, nil
		}
	case model.ContentTypeAudio:
		if part.Audio == nil || len(part.Audio.Data) == 0 {
			return externalizeTarget{}, false, nil
		}
		data := cloneBytes(part.Audio.Data)
		return externalizeTarget{
			data:     data,
			mimeType: audioMimeType(part.Audio.Format),
			apply: func(p *model.ContentPart, ref *model.ContentRef) {
				p.Audio.Data = nil
				p.ContentRef = ref
			},
		}, true, nil
	case model.ContentTypeFile:
		if part.File == nil {
			return externalizeTarget{}, false, nil
		}
		if len(part.File.Data) > 0 {
			data := cloneBytes(part.File.Data)
			mimeType := chooseNonEmpty(part.File.MimeType, mimeFromName(part.File.Name))
			return externalizeTarget{
				data:         data,
				mimeType:     normalizeMime(mimeType),
				originalName: part.File.Name,
				apply: func(p *model.ContentPart, ref *model.ContentRef) {
					p.File.Data = nil
					p.ContentRef = ref
				},
			}, true, nil
		}
		if data, mimeType, ok, err := parseDataURL(part.File.URL); ok || err != nil {
			if err != nil {
				return externalizeTarget{}, false, err
			}
			return externalizeTarget{
				data:         data,
				mimeType:     chooseNonEmpty(mimeType, part.File.MimeType, mimeFromName(part.File.Name)),
				originalName: part.File.Name,
				fromDataURL:  true,
				apply: func(p *model.ContentPart, ref *model.ContentRef) {
					p.File.URL = ""
					p.ContentRef = ref
				},
			}, true, nil
		}
	}
	return externalizeTarget{}, false, nil
}

func hydrateSession(
	ctx context.Context,
	sess *session.Session,
	info artifact.SessionInfo,
	svc artifact.Service,
) (*session.Session, error) {
	if sess == nil {
		return nil, nil
	}
	needsHydrate := false
	for i := range sess.Events {
		if eventNeedsHydrate(&sess.Events[i]) {
			needsHydrate = true
			break
		}
	}
	if !needsHydrate {
		return sess, nil
	}
	if svc == nil {
		return nil, fmt.Errorf("session externalization hydrate: %w", ErrArtifactServiceNil)
	}
	hydrated := sess.Clone()
	for i := range hydrated.Events {
		evt, changed, err := hydrateEvent(ctx, &hydrated.Events[i], info, svc)
		if err != nil {
			return nil, err
		}
		if changed {
			hydrated.Events[i] = *evt
		}
	}
	return hydrated, nil
}

func hydrateEvent(
	ctx context.Context,
	evt *event.Event,
	info artifact.SessionInfo,
	svc artifact.Service,
) (*event.Event, bool, error) {
	if evt == nil || evt.Response == nil || !eventNeedsHydrate(evt) {
		return evt, false, nil
	}
	if svc == nil {
		return nil, false, fmt.Errorf("session externalization hydrate: %w", ErrArtifactServiceNil)
	}
	cloned := cloneEventForMutation(evt)
	for choiceIndex := range cloned.Response.Choices {
		if err := hydrateMessage(ctx, &cloned.Response.Choices[choiceIndex].Message, info, svc); err != nil {
			return nil, false, err
		}
		if err := hydrateMessage(ctx, &cloned.Response.Choices[choiceIndex].Delta, info, svc); err != nil {
			return nil, false, err
		}
	}
	return cloned, true, nil
}

func hydrateMessage(
	ctx context.Context,
	msg *model.Message,
	info artifact.SessionInfo,
	svc artifact.Service,
) error {
	for partIndex := range msg.ContentParts {
		part := &msg.ContentParts[partIndex]
		if part.ContentRef == nil {
			continue
		}
		ref := part.ContentRef
		name, version, err := artifactNameVersion(ref)
		if err != nil {
			return err
		}
		art, err := svc.LoadArtifact(ctx, info, name, &version)
		if err != nil {
			return fmt.Errorf("session externalization hydrate: load artifact %s@%d: %w", name, version, err)
		}
		if art == nil {
			return fmt.Errorf("session externalization hydrate: artifact not found: %s@%d", name, version)
		}
		data := cloneBytes(art.Data)
		if err := validateHydratedArtifact(ref, data, name, version); err != nil {
			return err
		}
		hydrated := false
		switch part.Type {
		case model.ContentTypeImage:
			if part.Image == nil {
				part.Image = &model.Image{}
			}
			part.Image.Data = data
			part.Image.Format = chooseNonEmpty(part.Image.Format, imageFormat(ref.MimeType, art.MimeType))
			hydrated = true
		case model.ContentTypeAudio:
			if part.Audio == nil {
				part.Audio = &model.Audio{}
			}
			part.Audio.Data = data
			part.Audio.Format = chooseNonEmpty(part.Audio.Format, audioFormat(ref.MimeType, art.MimeType))
			hydrated = true
		case model.ContentTypeFile:
			if part.File == nil {
				part.File = &model.File{}
			}
			part.File.Data = data
			part.File.Name = chooseNonEmpty(part.File.Name, ref.OriginalName, art.Name)
			part.File.MimeType = chooseNonEmpty(part.File.MimeType, ref.MimeType, art.MimeType)
			hydrated = true
		}
		if hydrated {
			part.ContentRef = nil
		}
	}
	return nil
}

func validateHydratedArtifact(
	ref *model.ContentRef,
	data []byte,
	name string,
	version int,
) error {
	if ref.SizeBytes > 0 && int64(len(data)) != ref.SizeBytes {
		return fmt.Errorf(
			"session externalization hydrate: artifact size mismatch: %s@%d",
			name,
			version,
		)
	}
	if ref.SHA256 != "" && !strings.EqualFold(sha256Hex(data), ref.SHA256) {
		return fmt.Errorf(
			"session externalization hydrate: artifact sha256 mismatch: %s@%d",
			name,
			version,
		)
	}
	return nil
}

func hasExternalizableContent(msg model.Message) bool {
	for _, part := range msg.ContentParts {
		if part.ContentRef != nil {
			continue
		}
		switch part.Type {
		case model.ContentTypeImage:
			if part.Image != nil &&
				(len(part.Image.Data) > 0 || isDataURL(part.Image.URL)) {
				return true
			}
		case model.ContentTypeAudio:
			if part.Audio != nil && len(part.Audio.Data) > 0 {
				return true
			}
		case model.ContentTypeFile:
			if part.File != nil &&
				(len(part.File.Data) > 0 || isDataURL(part.File.URL)) {
				return true
			}
		}
	}
	return false
}

func shouldPersistEvent(evt *event.Event) bool {
	return evt != nil &&
		evt.Response != nil &&
		!evt.IsPartial &&
		evt.Response.IsValidContent()
}

func appendObserved(sess *session.Session, eventID string, beforeEvents int) bool {
	// This only controls whether the caller-owned live session should mirror the
	// runtime event. It is not a persistence signal: backend filtering can hide a
	// persisted event from the runtime session view.
	if sess == nil {
		return false
	}
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	if eventID == "" {
		return len(sess.Events) > beforeEvents
	}
	for _, evt := range sess.Events {
		if evt.ID == eventID {
			return true
		}
	}
	return false
}

func listSessionOnlyMeta(options []session.Option) bool {
	opt := &session.Options{}
	for _, option := range options {
		if option != nil {
			option(opt)
		}
	}
	return opt.ListSessionOnlyMeta
}

func sessionInfoFromSession(sess *session.Session) artifact.SessionInfo {
	if sess == nil {
		return artifact.SessionInfo{}
	}
	return artifact.SessionInfo{
		AppName:   sess.AppName,
		UserID:    sess.UserID,
		SessionID: sess.ID,
	}
}

func sessionInfoFromKey(key session.Key) artifact.SessionInfo {
	return artifact.SessionInfo{
		AppName:   key.AppName,
		UserID:    key.UserID,
		SessionID: key.SessionID,
	}
}

func isDataURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "data:")
}

func eventNeedsHydrate(evt *event.Event) bool {
	if evt == nil || evt.Response == nil {
		return false
	}
	for _, choice := range evt.Response.Choices {
		if messageNeedsHydrate(choice.Message) || messageNeedsHydrate(choice.Delta) {
			return true
		}
	}
	return false
}

func messageNeedsHydrate(msg model.Message) bool {
	for _, part := range msg.ContentParts {
		if part.ContentRef == nil {
			continue
		}
		switch part.Type {
		case model.ContentTypeImage:
			if part.Image == nil || len(part.Image.Data) == 0 {
				return true
			}
		case model.ContentTypeAudio:
			if part.Audio == nil || len(part.Audio.Data) == 0 {
				return true
			}
		case model.ContentTypeFile:
			if part.File == nil || len(part.File.Data) == 0 {
				return true
			}
		}
	}
	return false
}

func cloneEventForMutation(evt *event.Event) *event.Event {
	clone := evt.Clone()
	// event.Clone prepares a new logical event. Governance needs a mutable view
	// of the same logical event, so restore identity fields after cloning.
	clone.ID = evt.ID
	clone.Version = evt.Version
	clone.FilterKey = evt.FilterKey
	clone.Response = cloneResponseForMutation(evt.Response)
	return clone
}

func cloneResponseForMutation(rsp *model.Response) *model.Response {
	if rsp == nil {
		return nil
	}
	clone := rsp.Clone()
	for i := range clone.Choices {
		clone.Choices[i].Message = cloneMessage(rsp.Choices[i].Message)
		clone.Choices[i].Delta = cloneMessage(rsp.Choices[i].Delta)
	}
	return clone
}

func cloneMessage(msg model.Message) model.Message {
	clone := msg
	if msg.ContentParts != nil {
		clone.ContentParts = make([]model.ContentPart, len(msg.ContentParts))
		for i, part := range msg.ContentParts {
			clone.ContentParts[i] = cloneContentPart(part)
		}
	}
	if msg.ToolCalls != nil {
		clone.ToolCalls = append([]model.ToolCall(nil), msg.ToolCalls...)
	}
	return clone
}

func cloneContentPart(part model.ContentPart) model.ContentPart {
	clone := part
	if part.Text != nil {
		text := *part.Text
		clone.Text = &text
	}
	if part.Image != nil {
		image := *part.Image
		image.Data = cloneBytes(part.Image.Data)
		clone.Image = &image
	}
	if part.Audio != nil {
		audio := *part.Audio
		audio.Data = cloneBytes(part.Audio.Data)
		clone.Audio = &audio
	}
	if part.Video != nil {
		video := *part.Video
		video.Data = cloneBytes(part.Video.Data)
		clone.Video = &video
	}
	if part.File != nil {
		file := *part.File
		file.Data = cloneBytes(part.File.Data)
		clone.File = &file
	}
	if part.ContentRef != nil {
		ref := *part.ContentRef
		clone.ContentRef = &ref
	}
	return clone
}

func parseDataURL(raw string) ([]byte, string, bool, error) {
	if !isDataURL(raw) {
		return nil, "", false, nil
	}
	payload := strings.TrimSpace(raw)[len("data:"):]
	comma := strings.Index(payload, ",")
	if comma < 0 {
		return nil, "", true, fmt.Errorf("session content externalization: invalid data URL")
	}
	meta := payload[:comma]
	body := payload[comma+1:]
	parts := strings.Split(meta, ";")
	mimeType := defaultMime
	if parts[0] != "" {
		mimeType = parts[0]
	}
	if hasDataURLFlag(parts[1:], "base64") {
		data, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return nil, "", true, fmt.Errorf("session content externalization: decode data URL: %w", err)
		}
		return data, normalizeMime(mimeType), true, nil
	}
	data, err := url.PathUnescape(body)
	if err != nil {
		return nil, "", true, fmt.Errorf("session content externalization: decode data URL: %w", err)
	}
	return []byte(data), normalizeMime(mimeType), true, nil
}

func hasDataURLFlag(parts []string, flag string) bool {
	for _, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part), flag) {
			return true
		}
	}
	return false
}

func artifactName(data []byte, mimeType, originalName string) string {
	sum := sha256.Sum256(data)
	hashPrefix := hex.EncodeToString(sum[:])[:16]
	return fmt.Sprintf(
		"sessionpart_%d_%s_%s%s",
		time.Now().UnixMilli(),
		hashPrefix,
		uuid.NewString(),
		artifactExt(mimeType, originalName),
	)
}

func artifactExt(mimeType, originalName string) string {
	ext := ""
	if mimeType != "" {
		if exts, err := mime.ExtensionsByType(mimeType); err == nil && len(exts) > 0 {
			ext = exts[0]
		}
	}
	if ext == "" && originalName != "" {
		ext = filepath.Ext(originalName)
	}
	if ext == "" {
		ext = ".bin"
	}
	ext = strings.ToLower(ext)
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	if strings.ContainsAny(ext, `/\`) {
		return ".bin"
	}
	return ext
}

func artifactNameVersion(ref *model.ContentRef) (string, int, error) {
	if ref == nil {
		return "", 0, fmt.Errorf("%w: content ref is nil", ErrInvalidArtifactRef)
	}
	if ref.ArtifactName != "" {
		return ref.ArtifactName, ref.ArtifactVersion, nil
	}
	raw := strings.TrimSpace(ref.ArtifactRef)
	if !strings.HasPrefix(raw, artifactScheme) {
		return "", 0, fmt.Errorf("%w: %s", ErrInvalidArtifactRef, raw)
	}
	rest := strings.TrimPrefix(raw, artifactScheme)
	idx := strings.LastIndex(rest, "@")
	if idx <= 0 || idx == len(rest)-1 {
		return "", 0, fmt.Errorf("%w: artifact ref must pin version: %s", ErrInvalidArtifactRef, raw)
	}
	version, err := strconv.Atoi(rest[idx+1:])
	if err != nil {
		return "", 0, fmt.Errorf("%w: invalid artifact version: %s", ErrInvalidArtifactRef, raw)
	}
	return rest[:idx], version, nil
}

func bestEffortDelete(
	ctx context.Context,
	svc artifact.Service,
	info artifact.SessionInfo,
	saved []string,
) {
	if svc == nil {
		return
	}
	seen := make(map[string]struct{}, len(saved))
	for _, name := range saved {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		_ = svc.DeleteArtifact(ctx, info, name)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func cloneBytes(in []byte) []byte {
	if in == nil {
		return nil
	}
	out := make([]byte, len(in))
	copy(out, in)
	return out
}

func chooseNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func normalizeMime(mimeType string) string {
	if strings.TrimSpace(mimeType) == "" {
		return defaultMime
	}
	return strings.TrimSpace(mimeType)
}

func imageMimeType(format string) string {
	format = strings.TrimSpace(format)
	if format == "" {
		return defaultMime
	}
	if strings.Contains(format, "/") {
		return format
	}
	if format == "jpg" {
		format = "jpeg"
	}
	return "image/" + format
}

func audioMimeType(format string) string {
	format = strings.TrimSpace(format)
	if format == "" {
		return defaultMime
	}
	if strings.Contains(format, "/") {
		return format
	}
	return "audio/" + format
}

func imageFormat(values ...string) string {
	mimeType := chooseNonEmpty(values...)
	if strings.HasPrefix(mimeType, "image/") {
		format := strings.TrimPrefix(mimeType, "image/")
		if format == "jpeg" {
			return "jpg"
		}
		return format
	}
	return ""
}

func audioFormat(values ...string) string {
	mimeType := chooseNonEmpty(values...)
	if strings.HasPrefix(mimeType, "audio/") {
		return strings.TrimPrefix(mimeType, "audio/")
	}
	return ""
}

func mimeFromName(name string) string {
	if ext := filepath.Ext(name); ext != "" {
		return mime.TypeByExtension(ext)
	}
	return ""
}
