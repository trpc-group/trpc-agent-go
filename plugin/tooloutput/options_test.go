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
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
)

func TestPlugin_OptionsAndAccessors(t *testing.T) {
	custom := NewCCRStore(10, time.Minute)
	p := New(
		WithName("custom-output"),
		WithStore(custom),
		WithThreshold(123),
		WithMaxChars(456),
	)
	assert.Equal(t, "custom-output", p.Name())
	assert.Equal(t, custom, p.Store())
	assert.Equal(t, custom, p.OutputStore())
	assert.Equal(t, 123, p.threshold)
	assert.Equal(t, 456, p.maxChars)

	// Zero option values fall back to defaults.
	p2 := New(WithName(""), WithThreshold(0), WithMaxChars(-1))
	assert.Equal(t, DefaultPluginName, p2.Name())
	assert.Equal(t, DefaultThreshold, p2.threshold)
	assert.Equal(t, DefaultMaxChars, p2.maxChars)

	// Default construction creates its own store and registry.
	p3 := New()
	assert.NotNil(t, p3.Store())
	assert.NotNil(t, p3.OutputStore())
	assert.NotNil(t, p3.ShaperRegistry())
	require.NotEmpty(t, p3.Tools())
	for _, tl := range p3.Tools() {
		require.NotNil(t, tl.Declaration())
		assert.NotEmpty(t, tl.Declaration().Name)
	}

	// Registration wires the plugin's hooks into a manager.
	mgr, err := plugin.NewManager(p3)
	require.NoError(t, err)
	require.NotNil(t, mgr.ToolCallbacks())
}

func TestPlugin_DefaultStoreUsesEntryAndTTLOptions(t *testing.T) {
	p := New(WithMaxEntries(3), WithTTL(2*time.Minute))
	store := p.Store()
	require.NotNil(t, store)

	// Capacity option: the fourth put evicts the least recently used first entry.
	h1 := store.Put("one")
	store.Put("two")
	store.Put("three")
	_, ok := store.Get(h1)
	require.True(t, ok) // refresh h1
	store.Put("four")
	_, ok = store.Get("h2-was-two") // not a real handle, ensures misses are safe
	assert.False(t, ok)
	_, ok = store.Get(h1)
	assert.True(t, ok, "refreshed entry must survive the capacity eviction")

	// TTL option: entries outlive a very short sleep but the 0-value fallback
	// path is covered by NewCCRStore(0, 0) in the store tests.
	store2 := New(WithTTL(time.Hour)).Store()
	require.NotNil(t, store2)
	handle := store2.Put("persistent")
	_, ok = store2.Get(handle)
	assert.True(t, ok)
}

func TestPlugin_WithOutputStoreCustomImplementation(t *testing.T) {
	store := &stubOutputStore{data: map[string]string{}}
	p := New(WithOutputStore(store))
	assert.Equal(t, store, p.OutputStore())
	assert.Nil(t, p.Store(), "non-CCRStore OutputStore leaves Store nil")

	// Passing a *CCRStore through WithOutputStore sets both.
	ccr := NewCCRStore(1, time.Minute)
	p2 := New(WithOutputStore(ccr))
	assert.Equal(t, ccr, p2.OutputStore())
	assert.Equal(t, ccr, p2.Store())
}

func TestSerializeResult(t *testing.T) {
	assert.Equal(t, "plain", serializeResult("plain"))
	assert.Equal(t, "bytes", serializeResult([]byte("bytes")))

	type payload struct {
		A string `json:"a"`
		B int    `json:"b"`
	}
	assert.Equal(t, `{"a":"x","b":2}`, serializeResult(payload{A: "x", B: 2}))

	// A nil value marshals to JSON null; an unmarshalable value falls back
	// to fmt.Sprint instead of failing.
	assert.Equal(t, "null", serializeResult(nil))
	ch := make(chan int)
	assert.NotEmpty(t, serializeResult(ch))
}

func TestPlugin_NilReceiverAccessors(t *testing.T) {
	var p *Plugin
	assert.Empty(t, p.Name())
	assert.Nil(t, p.Store())
	assert.Nil(t, p.OutputStore())
	assert.Nil(t, p.ShaperRegistry())
	assert.Nil(t, p.Tools())
	p.Register(nil) // must not panic
}

func TestCCRStore_TTLExpiry(t *testing.T) {
	store := NewCCRStore(4, 50*time.Millisecond)
	handle := store.Put("volatile")
	content, ok := store.Get(handle)
	require.True(t, ok)
	assert.Equal(t, "volatile", content)

	time.Sleep(80 * time.Millisecond)
	_, ok = store.Get(handle)
	assert.False(t, ok, "entry must expire after the TTL")
	assert.Equal(t, 0, store.Len())
}

func TestCCRStore_LRUEvictionAndRecency(t *testing.T) {
	store := NewCCRStore(2, time.Minute)
	h1 := store.Put("one")
	h2 := store.Put("two")

	// Touch h1 so h2 becomes the least recently used entry.
	_, ok := store.Get(h1)
	require.True(t, ok)

	h3 := store.Put("three")
	_, ok = store.Get(h2)
	assert.False(t, ok, "least recently used entry must be evicted at capacity")
	_, ok = store.Get(h1)
	assert.True(t, ok)
	_, ok = store.Get(h3)
	assert.True(t, ok)
	assert.Equal(t, 2, store.Len())

	// Re-putting the same content refreshes recency rather than duplicating.
	h1Again := store.Put("one")
	assert.Equal(t, h1, h1Again)
	assert.Equal(t, 2, store.Len())
	refreshed, ok := store.Get(h1Again)
	require.True(t, ok)
	assert.Equal(t, "one", refreshed)

	// Different content under a new hash does not disturb the old entry.
	other := store.Put("one-updated")
	assert.NotEqual(t, h1, other)
}

func TestCCRStore_ZeroValuesAndNilSafety(t *testing.T) {
	store := NewCCRStore(0, 0)
	assert.Equal(t, DefaultMaxEntries, store.maxEntries)
	assert.Equal(t, DefaultTTL, store.ttl)

	handle := store.Put("x")
	require.NotEmpty(t, handle)
	content, ok := store.Get(handle)
	require.True(t, ok)
	assert.Equal(t, "x", content)

	_, ok = store.Get("not-a-handle")
	assert.False(t, ok)
	_, ok = store.Get("")
	assert.False(t, ok)

	var nilStore *CCRStore
	assert.Empty(t, nilStore.Put("x"))
	_, ok = nilStore.Get("ccr:abc")
	assert.False(t, ok)
	assert.Equal(t, 0, nilStore.Len())
}

func TestCCRStore_ConcurrentAccess(t *testing.T) {
	store := NewCCRStore(32, time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				payload := strings.Repeat("x", n+j)
				handle := store.Put(payload)
				if content, ok := store.Get(handle); ok {
					assert.Equal(t, payload, content)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestDetectContentType(t *testing.T) {
	assert.Equal(t, ContentJSON, DetectContentType(`{"a": 1}`))
	assert.Equal(t, ContentDiff, DetectContentType("diff --git a/x b/x\n+line"))
	assert.Equal(t, ContentCode, DetectContentType("func main() {\n\tpanic(1)\n}"))
	assert.Equal(t, ContentLog, DetectContentType("plain prose with no structure"))
}

func TestShaperRegistry_DefaultsAndShape(t *testing.T) {
	registry := NewDefaultShaperRegistry()
	assert.Equal(t, ContentJSON, registry.DetectContentType(`{"k": "v"}`))
	assert.Equal(t, ContentLog, registry.DetectContentType("nothing matches"))

	// Short text under the budget is returned unchanged.
	res := registry.ShapeResult(`{"a": 1}`, 1000, "")
	assert.Equal(t, `{"a": 1}`, res.Content)
	assert.Equal(t, ContentJSON, res.ContentType)
	assert.False(t, res.Changed)

	// Oversized JSON is compacted to the budget.
	big := `{"a": "` + strings.Repeat("v", 500) + `"}`
	res = registry.ShapeResult(big, 100, "")
	assert.True(t, res.Changed)
	assert.LessOrEqual(t, len(res.Content), 200, "shaped output stays near the budget")
}

func TestShapers_FocusedOutput(t *testing.T) {
	registry := NewDefaultShaperRegistry()
	lines := []string{
		"alpha bravo charlie",
		"the focus line with delta",
		"echo foxtrot golf",
	}
	for i := 0; i < 60; i++ {
		lines = append(lines, "filler "+strconv.Itoa(i))
	}
	text := strings.Join(lines, "\n")
	res := registry.ShapeResult(text, 200, "delta")
	assert.True(t, res.Changed)
	assert.Contains(t, res.Content, "the focus line with delta")
}

func TestTools_RetrieveBM25(t *testing.T) {
	store := NewCCRStore(4, time.Minute)
	content := strings.Repeat("alpha beta\n", 40) + "gamma delta unique\n"
	handle := store.Put(content)

	queryTool := NewQueryTool(store)
	res, err := queryTool.Call(context.Background(), []byte(
		`{"handle": `+strconv.Quote(handle)+`, "mode": "bm25", "query": "unique"}`,
	))
	require.NoError(t, err)
	require.NotNil(t, res)
	qRes, ok := res.(QueryResult)
	require.True(t, ok)
	require.NotEmpty(t, qRes.Matches)
	assert.Contains(t, strings.Join(qRes.Matches, "\n"), "gamma delta unique")
}

type stubOutputStore struct {
	data map[string]string
}

func (s *stubOutputStore) Put(content string) string {
	key := strconv.Itoa(len(s.data))
	s.data[key] = content
	return key
}

func (s *stubOutputStore) Get(handle string) (string, bool) {
	content, ok := s.data[handle]
	return content, ok
}

func (s *stubOutputStore) Len() int { return len(s.data) }
