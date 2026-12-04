//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package tool

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireNormalizedJSON(t *testing.T, input, want string, wantChanges []SchemaChange) {
	t.Helper()
	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(input), &schema))

	normalized, changes := NormalizeSchema(schema)
	encoded, err := json.Marshal(normalized)
	require.NoError(t, err)
	assert.JSONEq(t, want, string(encoded))
	if wantChanges == nil {
		assert.Empty(t, changes)
		return
	}
	require.Len(t, changes, len(wantChanges))
	for i, want := range wantChanges {
		assert.Equal(t, want.Path, changes[i].Path)
		assert.Equal(t, want.Kind, changes[i].Kind)
		assert.ElementsMatch(t, want.Keys, changes[i].Keys)
	}
}

func TestNormalizeSchema_InputNotMutated(t *testing.T) {
	schema := map[string]any{
		"type":   "string",
		"oneOf":  []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}},
		"const":  "a",
		"format": "email",
	}
	input, err := json.Marshal(schema)
	require.NoError(t, err)

	_, _ = NormalizeSchema(schema)

	after, err := json.Marshal(schema)
	require.NoError(t, err)
	assert.JSONEq(t, string(input), string(after), "NormalizeSchema must not mutate its input")
}

func TestNormalizeSchema_UnencodableInputReturnedUnchanged(t *testing.T) {
	schema := map[string]any{"type": make(chan int)}
	normalized, changes := NormalizeSchema(schema)
	assert.Equal(t, schema, normalized)
	assert.Empty(t, changes)
}

func TestNormalizeSchema_NilAndEmpty(t *testing.T) {
	normalized, changes := NormalizeSchema(nil)
	assert.Empty(t, normalized)
	assert.Empty(t, changes)

	normalized, changes = NormalizeSchema(map[string]any{})
	assert.Empty(t, normalized)
	assert.Empty(t, changes)
}

func TestNormalizeSchema_OneOfBecomesAnyOf(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": "string", "oneOf": [{"minLength": 1}, {"maxLength": 3}]}`,
		`{"type": "string", "anyOf": [{"minLength": 1}, {"maxLength": 3}]}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeOneOf, Keys: []string{"oneOf", "type"}}})
}

func TestNormalizeSchema_ConstBecomesEnum(t *testing.T) {
	requireNormalizedJSON(t,
		`{"const": 3}`,
		`{"enum": [3], "type": "integer"}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeConst, Keys: []string{"const"}}})
}

func TestNormalizeSchema_ConstKeepsNodeType(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": "string", "const": "a"}`,
		`{"type": "string", "enum": ["a"]}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeConst, Keys: []string{"const", "type"}}})
}

func TestNormalizeSchema_AllOfMerge(t *testing.T) {
	requireNormalizedJSON(t,
		`{"allOf": [{"type": "string"}, {"description": "member"}]}`,
		`{"type": "string", "description": "member"}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeAllOfMerge, Keys: []string{"allOf"}}})
}

func TestNormalizeSchema_AllOfMemberAnnotationsFillMissingNodeValues(t *testing.T) {
	// A member's annotation fills in when the node has none of its own, and
	// the first member that carries one supplies it.
	requireNormalizedJSON(t,
		`{"allOf": [{"type": "string"}, {"description": "first", "default": "x"}, {"description": "second"}]}`,
		`{"type": "string", "description": "first", "default": "x"}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeAllOfMerge, Keys: []string{"allOf"}}})
}

func TestNormalizeSchema_TypeListKeywordSplit(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": ["array", "string"], "items": {"type": "integer"}, "pattern": "^x$"}`,
		`{"anyOf": [{"type": "array", "items": {"type": "integer"}}, {"type": "string", "pattern": "^x$"}]}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeTypeList, Keys: []string{"items", "pattern", "type"}}})
}

func TestNormalizeSchema_TypeListDropsForeignKeywords(t *testing.T) {
	// A keyword for a type the list does not contain can never apply to a
	// value, so it is dropped instead of hanging beside the branches.
	requireNormalizedJSON(t,
		`{"type": ["string", "array"], "properties": {"a": {"type": "integer"}}, "minLength": 2}`,
		`{"anyOf": [{"type": "string", "minLength": 2}, {"type": "array"}]}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeTypeList, Keys: []string{"minLength", "properties", "type"}}})
}

func TestNormalizeSchema_SingleTypeListKeepsKeywordsInPlace(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": ["array"], "items": {"type": "integer"}}`,
		`{"anyOf": [{"type": "array"}], "items": {"type": "integer"}}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeTypeList, Keys: []string{"items", "type"}}})
}

func TestNormalizeSchema_BooleanSchemaValues(t *testing.T) {
	// true means any value and becomes the empty schema; false means no value
	// at all, which Schema cannot express, so the property is dropped with a
	// change record.
	requireNormalizedJSON(t,
		`{"type": "object", "properties": {"a": true, "b": false}}`,
		`{"type": "object", "properties": {"a": {}}}`,
		[]SchemaChange{
			{Path: "properties.a", Kind: SchemaChangeBoolean},
			{Path: "properties.b", Kind: SchemaChangeBoolean},
		})
}

func TestNormalizeSchema_MalformedKeywordsDropped(t *testing.T) {
	// A keyword whose value has the wrong JSON shape is dropped so the rest
	// of the schema still converts.
	requireNormalizedJSON(t,
		`{"type": "string", "pattern": 7, "required": ["a", 3, "b"]}`,
		`{"type": "string", "required": ["a", "b"]}`,
		[]SchemaChange{
			{Path: "pattern", Kind: SchemaChangeMalformed, Keys: []string{"pattern"}},
			{Path: "required", Kind: SchemaChangeMalformed, Keys: []string{"required"}},
		})
}

func TestNormalizeSchema_DraftFourBooleanExclusiveMinimum(t *testing.T) {
	// A draft-4 boolean exclusiveMinimum of true turns minimum into the
	// numeric exclusive bound; false just disappears.
	requireNormalizedJSON(t,
		`{"type": "number", "minimum": 0, "exclusiveMinimum": true}`,
		`{"type": "number", "exclusiveMinimum": 0}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeDraft, Keys: []string{"exclusiveMinimum", "minimum", "type"}}})
	requireNormalizedJSON(t,
		`{"type": "number", "minimum": 0, "exclusiveMinimum": false}`,
		`{"type": "number", "minimum": 0}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeDraft, Keys: []string{"exclusiveMinimum", "minimum", "type"}}})
}

func TestNormalizeSchema_DraftThreeRequiredOnProperty(t *testing.T) {
	// A draft-3 "required": true on a property moves into the parent's
	// required list, keeping existing names and listing added ones in order.
	requireNormalizedJSON(t,
		`{"type": "object", "required": ["z"], "properties": {"b": {"type": "string", "required": true}, "a": {"type": "integer", "required": true}, "o": {"type": "string", "required": false}}}`,
		`{"type": "object", "required": ["z", "a", "b"], "properties": {"a": {"type": "integer"}, "b": {"type": "string"}, "o": {"type": "string"}}}`,
		[]SchemaChange{
			{Path: "properties.a", Kind: SchemaChangeDraft, Keys: []string{"required", "type"}},
			{Path: "properties.b", Kind: SchemaChangeDraft, Keys: []string{"required", "type"}},
			{Path: "properties.o", Kind: SchemaChangeDraft, Keys: []string{"required", "type"}},
		})
}

func TestNormalizeSchema_TupleItemsCollapse(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": "array", "items": [{"type": "string"}, {"type": "integer"}]}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "integer"}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"items"}}})
}

func TestNormalizeSchema_NestedPathChangeRecords(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": "object", "properties": {"params": {"type": "array", "items": [{"type": "string"}, {"type": "integer"}]}}}`,
		`{"type": "object", "properties": {"params": {"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "integer"}]}}}}`,
		[]SchemaChange{{Path: "properties.params.items", Kind: SchemaChangeTuple, Keys: []string{"items"}}})
}

func TestNormalizeSchema_UnknownKeywordsPreserved(t *testing.T) {
	// Keywords Schema has no field for keep their values in the returned map;
	// a later JSON round trip into Schema drops them, which the MCP converter
	// accepts as the closest representable form.
	requireNormalizedJSON(t,
		`{"type": "string", "minLength": 5, "deprecated": true}`,
		`{"type": "string", "minLength": 5, "deprecated": true}`,
		nil)
}

func TestNormalizeSchema_DeduplicatesConsecutiveSameKindChanges(t *testing.T) {
	_, changes := NormalizeSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"type": "string", "pattern": 7},
			"b": map[string]any{"type": "string", "pattern": 7},
		},
	})
	require.Len(t, changes, 2)
	assert.Equal(t, "properties.a.pattern", changes[0].Path)
	assert.Equal(t, "properties.b.pattern", changes[1].Path)
}
