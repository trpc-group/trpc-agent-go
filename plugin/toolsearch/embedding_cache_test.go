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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/knowledge/vectorstore/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type cacheCountingEmbedder struct {
	fakeEmbedder
	calls int
}

func (e *cacheCountingEmbedder) GetEmbeddingWithUsage(ctx context.Context, text string) ([]float64, map[string]any, error) {
	e.calls++
	return e.fakeEmbedder.GetEmbeddingWithUsage(ctx, text)
}

func TestComputeToolContentHash_ExactFormat(t *testing.T) {
	schema := &tool.Schema{
		Type: "object",
		Properties: map[string]*tool.Schema{
			"city": {Type: "string", Description: "Target city"},
		},
	}
	tl := function.NewFunctionTool(
		func(ctx context.Context, in struct{}) (string, error) { return "", nil },
		function.WithName("get_weather"),
		function.WithDescription("Get weather forecast"),
		function.WithInputSchema(schema),
	)

	schemaJSON, err := json.Marshal(tl.Declaration().InputSchema)
	require.NoError(t, err)
	expectedRaw := "get_weather\x00Get weather forecast\x00" + string(schemaJSON)
	expectedSum := sha256.Sum256([]byte(expectedRaw))
	expectedHex := hex.EncodeToString(expectedSum[:])

	assert.Equal(t, expectedHex, ComputeToolContentHash(tl))
	assert.Empty(t, ComputeToolContentHash(nil))
	assert.Empty(t, ComputeDeclarationContentHash(nil))
}

func TestEmbeddingCache_SkipsReEmbeddingAcrossRestarts(t *testing.T) {
	weather := newTestTool("get_weather", "weather forecast")
	timeTool := newTestTool("get_time", "current time")

	emb := &cacheCountingEmbedder{
		fakeEmbedder: fakeEmbedder{vectors: map[string][]float64{
			"weather":            {1, 0, 0},
			toolToText(weather):  {1, 0, 0},
			toolToText(timeTool): {0, 1, 0},
		}},
	}
	sharedCache := NewEmbeddingCache()

	// First startup / index pass embeds both tools + 1 query = 3 embedder calls.
	k1, err := NewSemanticToolIndex(emb, WithVectorStore(inmemory.New()), WithEmbeddingCache(sharedCache))
	require.NoError(t, err)
	p1 := New(nil,
		WithSemanticToolIndex(k1),
		WithToolboxes([]Toolbox{{
			Name:  "utility",
			Tools: []tool.Tool{weather, timeTool},
		}}),
	)
	ctx, _ := ctxWithInvocation()
	res1 := callSearch(t, ctx, p1, toolSearchInput{Queries: []string{"weather"}, MaxResults: 1})
	require.Len(t, res1.Tools, 1)
	assert.Equal(t, "get_weather", res1.Tools[0].Name)
	assert.Equal(t, 3, emb.calls, "first run embeds 2 tools + 1 query")
	assert.Equal(t, 2, sharedCache.Len())

	// Second startup with a fresh SemanticToolIndex sharing the EmbeddingCache
	// skips re-embedding the 2 unchanged tools and only embeds the query (1 call).
	k2, err := NewSemanticToolIndex(emb, WithVectorStore(inmemory.New()), WithEmbeddingCache(sharedCache))
	require.NoError(t, err)
	p2 := New(nil,
		WithSemanticToolIndex(k2),
		WithToolboxes([]Toolbox{{
			Name:  "utility",
			Tools: []tool.Tool{weather, timeTool},
		}}),
	)
	res2 := callSearch(t, ctx, p2, toolSearchInput{Queries: []string{"weather"}, MaxResults: 1})
	require.Len(t, res2.Tools, 1)
	assert.Equal(t, "get_weather", res2.Tools[0].Name)
	assert.Equal(t, 4, emb.calls, "second run must reuse cached tool vectors and only embed the query")
}

func TestEmbeddingCache_DefensiveCopiesAndZeroValues(t *testing.T) {
	cache := NewEmbeddingCache()

	vec, ok := cache.Get("missing")
	assert.False(t, ok)
	assert.Nil(t, vec)

	cache.Put("h1", []float64{1, 2, 3})
	stored := []float64{1, 2, 3}
	cache.Put("h2", stored)
	stored[0] = 99
	got, ok := cache.Get("h2")
	require.True(t, ok)
	assert.Equal(t, []float64{1, 2, 3}, got, "Put must copy the caller's slice")

	got[0] = 42
	again, _ := cache.Get("h2")
	assert.Equal(t, float64(1), again[0], "Get must copy the cached slice")

	cache.Put("", []float64{1})
	cache.Put("h3", nil)
	assert.Equal(t, 2, cache.Len(), "empty hash and nil vector are ignored")

	var nilCache *EmbeddingCache
	_, ok = nilCache.Get("h1")
	assert.False(t, ok)
	nilCache.Put("h1", []float64{1})
	assert.Equal(t, 0, nilCache.Len())

	// A zero-value struct is usable without a constructor.
	var zero EmbeddingCache
	zero.Put("h1", []float64{1, 2, 3})
	got, ok = zero.Get("h1")
	require.True(t, ok, "zero-value cache must store after Put")
	assert.Equal(t, []float64{1, 2, 3}, got)
	assert.Equal(t, 1, zero.Len())
}

func TestEmbeddingCache_ConcurrentAccess(t *testing.T) {
	cache := NewEmbeddingCache()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				cache.Put("hash-a", []float64{1, 2, 3})
				cache.Get("hash-a")
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, cache.Len())
}

func TestEmbeddingCache_CustomStoreUsedByIndex(t *testing.T) {
	weather := newTestTool("get_weather", "weather forecast")
	customStore := &mapEmbeddingStore{data: map[string][]float64{}}
	emb := &cacheCountingEmbedder{
		fakeEmbedder: fakeEmbedder{vectors: map[string][]float64{
			"weather":           {1, 0, 0},
			toolToText(weather): {1, 0, 0},
		}},
	}

	idx, err := NewSemanticToolIndex(emb, WithVectorStore(inmemory.New()), WithEmbeddingStore(customStore))
	require.NoError(t, err)
	assert.Equal(t, EmbeddingStore(customStore), idx.embeddingStore)

	p := New(nil,
		WithSemanticToolIndex(idx),
		WithToolboxes([]Toolbox{{
			Name:  "utility",
			Tools: []tool.Tool{weather},
		}}),
	)
	ctx, _ := ctxWithInvocation()
	res := callSearch(t, ctx, p, toolSearchInput{Queries: []string{"weather"}, MaxResults: 1})
	require.Len(t, res.Tools, 1)
	assert.Equal(t, 1, customStore.Len(), "custom store should hold the tool embedding")
}

type mapEmbeddingStore struct {
	mu   sync.RWMutex
	data map[string][]float64
}

func (s *mapEmbeddingStore) Get(hash string) ([]float64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vec, ok := s.data[hash]
	return vec, ok
}

func (s *mapEmbeddingStore) Put(hash string, vec []float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[hash] = vec
}

func (s *mapEmbeddingStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.data)
}
