//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package toolsearch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// EmbeddingStore is the port for content-addressed embedding persistence.
// A store maps a tool declaration's content hash to its embedding vector so a
// SemanticToolIndex can reuse a previously computed vector instead of calling
// the embedder again.
type EmbeddingStore interface {
	// Get returns the cached embedding for a content hash, if present.
	Get(hash string) ([]float64, bool)
	// Put stores an embedding under a content hash.
	Put(hash string, vec []float64)
	// Len reports the number of cached embeddings.
	Len() int
}

// ComputeToolContentHash computes a deterministic SHA-256 content hash over:
//
//	name + "\x00" + description + "\x00" + schema_json
//
// Repeated indexing or startup uses this digest to skip re-embedding tools
// whose name, description, and input schema have not changed. A nil tool
// hashes to the empty string.
func ComputeToolContentHash(t tool.Tool) string {
	if t == nil {
		return ""
	}
	return ComputeDeclarationContentHash(t.Declaration())
}

// ComputeDeclarationContentHash computes a deterministic SHA-256 content hash
// over decl.Name + "\x00" + decl.Description + "\x00" + schema_json, where
// schema_json is the JSON encoding of decl.InputSchema (empty when absent or
// unencodable). A nil declaration hashes to the empty string.
func ComputeDeclarationContentHash(decl *tool.Declaration) string {
	if decl == nil {
		return ""
	}
	var schemaJSON string
	if decl.InputSchema != nil {
		data, err := json.Marshal(decl.InputSchema)
		if err == nil {
			schemaJSON = string(data)
		}
	}
	payload := decl.Name + "\x00" + decl.Description + "\x00" + schemaJSON
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

var _ EmbeddingStore = (*EmbeddingCache)(nil)

// EmbeddingCache is a thread-safe in-memory EmbeddingStore that maps content
// hashes to previously computed embedding vectors. It never evicts: entries
// are keyed by declaration content, so a re-listed unchanged tool, or a tool
// that reverts to an earlier declaration, always finds its vector. For
// persistent or process-shared reuse implement EmbeddingStore and pass it via
// WithEmbeddingStore.
type EmbeddingCache struct {
	mu     sync.RWMutex
	byHash map[string][]float64
}

// NewEmbeddingCache creates an empty EmbeddingCache.
func NewEmbeddingCache() *EmbeddingCache {
	return &EmbeddingCache{
		byHash: make(map[string][]float64),
	}
}

// Get returns a defensive copy of the cached embedding for hash, if present.
func (c *EmbeddingCache) Get(hash string) ([]float64, bool) {
	if c == nil || hash == "" {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	vec, ok := c.byHash[hash]
	if !ok {
		return nil, false
	}
	cp := make([]float64, len(vec))
	copy(cp, vec)
	return cp, true
}

// Put stores a copy of vec under hash.
func (c *EmbeddingCache) Put(hash string, vec []float64) {
	if c == nil || hash == "" || len(vec) == 0 {
		return
	}
	cp := make([]float64, len(vec))
	copy(cp, vec)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byHash == nil {
		c.byHash = make(map[string][]float64)
	}
	c.byHash[hash] = cp
}

// Len reports the number of cached embeddings.
func (c *EmbeddingCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.byHash)
}
