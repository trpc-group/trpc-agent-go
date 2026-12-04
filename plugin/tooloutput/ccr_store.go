//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package tooloutput

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

const (
	// DefaultMaxEntries is the default maximum number of entries in CCRStore.
	DefaultMaxEntries = 256
	// DefaultTTL is the default time-to-live for entries in CCRStore.
	DefaultTTL = 30 * time.Minute
)

var _ OutputStore = (*CCRStore)(nil)

type ccrEntry struct {
	hash     string
	content  string
	expireAt time.Time
}

// CCRStore is a bounded, thread-safe, expiring in-memory OutputStore keyed by
// SHA-256 content digest. The least recently used entry is evicted when the
// store is full, and entries expire after the configured TTL. Get refreshes
// an entry's recency, so handles the model still reads survive longer.
type CCRStore struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	entries    map[string]*list.Element
	order      *list.List // front = most recently used
	now        func() time.Time
}

// NewCCRStore creates a CCRStore with the given capacity and TTL.
// Non-positive values fall back to DefaultMaxEntries and DefaultTTL.
func NewCCRStore(maxEntries int, ttl time.Duration) *CCRStore {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &CCRStore{
		maxEntries: maxEntries,
		ttl:        ttl,
		entries:    make(map[string]*list.Element, maxEntries),
		order:      list.New(),
		now:        time.Now,
	}
}

// Put stores content under its SHA-256 digest and returns a ⟦ccr:<sha256>⟧ handle.
func (s *CCRStore) Put(content string) string {
	if s == nil {
		return ""
	}
	sum := sha256.Sum256([]byte(content))
	handle := NewCCRHandle(hex.EncodeToString(sum[:]))
	hash := handle.Hash()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		return ""
	}
	if elem, ok := s.entries[hash]; ok {
		entry := elem.Value.(*ccrEntry)
		entry.content = content
		entry.expireAt = s.now().Add(s.ttl)
		s.order.MoveToFront(elem)
		return handle.String()
	}
	elem := s.order.PushFront(&ccrEntry{
		hash:     hash,
		content:  content,
		expireAt: s.now().Add(s.ttl),
	})
	s.entries[hash] = elem
	for s.order.Len() > s.maxEntries {
		s.evictOldestLocked()
	}
	return handle.String()
}

// Get retrieves content by either a ⟦ccr:<sha256>⟧ handle or a raw hex digest.
func (s *CCRStore) Get(handleOrHash string) (string, bool) {
	if s == nil {
		return "", false
	}
	handle := NewCCRHandle(handleOrHash)
	if handle.IsZero() {
		return "", false
	}
	hash := handle.Hash()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		return "", false
	}
	elem, ok := s.entries[hash]
	if !ok {
		return "", false
	}
	entry := elem.Value.(*ccrEntry)
	if s.now().After(entry.expireAt) {
		s.order.Remove(elem)
		delete(s.entries, hash)
		return "", false
	}
	s.order.MoveToFront(elem)
	return entry.content, true
}

// Len returns the number of entries currently in the store.
func (s *CCRStore) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}

// evictOldestLocked removes the least recently used entry. Callers must hold
// s.mu and s.entries must be non-nil.
func (s *CCRStore) evictOldestLocked() {
	oldest := s.order.Back()
	if oldest == nil {
		return
	}
	entry := oldest.Value.(*ccrEntry)
	s.order.Remove(oldest)
	delete(s.entries, entry.hash)
}
