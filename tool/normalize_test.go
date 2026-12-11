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
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func decodeWithNumbers(t *testing.T, raw string) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	var out any
	require.NoError(t, dec.Decode(&out))
	return out
}

func requireNormalizedJSON(t *testing.T, input, want string, wantChanges []SchemaChange) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader([]byte(input)))
	dec.UseNumber()
	var schema map[string]any
	require.NoError(t, dec.Decode(&schema))

	normalized, changes := NormalizeSchema(schema)
	encoded, err := json.Marshal(normalized)
	require.NoError(t, err)
	assert.True(t, jsonValuesEqual(decodeWithNumbers(t, want), decodeWithNumbers(t, string(encoded))),
		"normalized JSON mismatch:\nwant: %s\ngot:  %s", want, string(encoded))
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

func TestNormalizeSchema_TypeListKeepsRefTargetResolvable(t *testing.T) {
	// A sibling $ref points at properties.options.properties.name; splitting
	// options' type list must not move that target to a new pointer.
	requireNormalizedJSON(t,
		`{"properties": {
			"options": {"type": ["object", "null"], "properties": {"name": {"type": "string"}}},
			"alias": {"$ref": "#/properties/options/properties/name"}
		}}`,
		`{"properties": {
			"options": {"anyOf": [{"type": "object", "properties": {"name": {"type": "string"}}}, {"type": "null"}], "properties": {"name": {"type": "string"}}},
			"alias": {"$ref": "#/properties/options/properties/name"}
		}}`,
		[]SchemaChange{{Path: "properties.options", Kind: SchemaChangeTypeList, Keys: []string{"properties", "type"}}})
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
	// Absent or true additionalItems allows any trailing value; false closes the
	// tuple; an object additionalItems joins the position union.
	requireNormalizedJSON(t,
		`{"type": "array", "items": [{"type": "string"}, {"type": "integer"}]}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "integer"}, {}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"items"}}})
	requireNormalizedJSON(t,
		`{"type": "array", "items": [{"type": "string"}], "additionalItems": true}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"items"}}})
	requireNormalizedJSON(t,
		`{"type": "array", "items": [{"type": "string"}, {"type": "integer"}], "additionalItems": false}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "integer"}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"items"}}})
	requireNormalizedJSON(t,
		`{"type": "array", "items": [{"type": "string"}], "additionalItems": {"type": "number"}}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "number"}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"items"}}})
}

func TestNormalizeSchema_NestedPathChangeRecords(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": "object", "properties": {"params": {"type": "array", "items": [{"type": "string"}, {"type": "integer"}], "additionalItems": false}}}`,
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

func TestNormalizeSchema_MergesKeywordsOfRepeatedSamePathReports(t *testing.T) {
	// Two conflicting keywords at one path reuse a single record whose Keys
	// union both keywords, so the report does not depend on map order.
	normalized, changes := NormalizeSchema(map[string]any{
		"type":    "string",
		"pattern": "^x$",
		"allOf": []any{
			map[string]any{"type": "integer"},
			map[string]any{"pattern": "^y$"},
		},
	})
	assert.Equal(t, "string", normalized["type"])
	require.NotEmpty(t, changes)
	var conflict *SchemaChange
	for i := range changes {
		if changes[i].Kind == SchemaChangeAllOfConflict {
			conflict = &changes[i]
			break
		}
	}
	require.NotNil(t, conflict, "an allOf conflict must be recorded")
	assert.Contains(t, conflict.Keys, "type")
	assert.Contains(t, conflict.Keys, "pattern")
}

func TestNormalizeSchema_RequiredKeepsValidEntriesAndReportsOncePerPath(t *testing.T) {
	// A required list with one valid and two invalid entries keeps the valid
	// name and reports the malformed keyword once for that path.
	requireNormalizedJSON(t,
		`{"type": "object", "required": ["ok", 3, 4]}`,
		`{"type": "object", "required": ["ok"]}`,
		[]SchemaChange{{Path: "required", Kind: SchemaChangeMalformed, Keys: []string{"required"}}})
}

func TestNormalizeSchema_PreservesExactLargeIntegerConst(t *testing.T) {
	// Direct json.Number input keeps the exact token without float64 rounding.
	directOut, directChanges := NormalizeSchema(map[string]any{
		"const": json.Number("9007199254740993"),
	})
	assert.Equal(t, "integer", directOut["type"])
	assert.Equal(t, []any{json.Number("9007199254740993")}, directOut["enum"])
	require.Len(t, directChanges, 1)
	assert.Equal(t, SchemaChangeConst, directChanges[0].Kind)

	// High-precision fractional token must infer "number", not round to integer.
	fracOut, _ := NormalizeSchema(map[string]any{
		"const": json.Number("1.0000000000000001"),
	})
	assert.Equal(t, "number", fracOut["type"])
	assert.Equal(t, []any{json.Number("1.0000000000000001")}, fracOut["enum"])

	// Exact bound comparisons above 2^53 pick the stricter operand.
	boundsOut, _ := NormalizeSchema(map[string]any{
		"minimum": json.Number("9007199254740992"),
		"maximum": json.Number("9007199254740993"),
		"allOf": []any{
			map[string]any{
				"minimum": json.Number("9007199254740993"),
				"maximum": json.Number("9007199254740992"),
			},
		},
	})
	assert.Equal(t, json.Number("9007199254740993"), boundsOut["minimum"])
	assert.Equal(t, json.Number("9007199254740992"), boundsOut["maximum"])

	// Mathematical numeric equality matches 1 against 1.0 in const/enum intersection.
	numEnumOut, _ := NormalizeSchema(map[string]any{
		"const": json.Number("1"),
		"enum":  []any{json.Number("1.0"), json.Number("2.0")},
	})
	assert.Equal(t, []any{json.Number("1.0")}, numEnumOut["enum"])
	assert.Equal(t, "integer", numEnumOut["type"])

	requireNormalizedJSON(t,
		`{"const": 9007199254740993}`,
		`{"enum": [9007199254740993], "type": "integer"}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeConst, Keys: []string{"const"}}})
}

func TestNormalizeSchema_ConstIntersectsSiblingEnum(t *testing.T) {
	requireNormalizedJSON(t,
		`{"const": "US", "enum": ["US", "CA"]}`,
		`{"enum": ["US"], "type": "string"}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeConst, Keys: []string{"const", "enum"}}})
}

func TestNormalizeSchema_ConstReplacesMalformedSiblingEnum(t *testing.T) {
	requireNormalizedJSON(t,
		`{"const": "US", "enum": "invalid"}`,
		`{"enum": ["US"], "type": "string"}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeConst, Keys: []string{"const", "enum"}}})
}

func TestNormalizeSchema_AllOfKeepsValidEnumWhenParentEnumMalformed(t *testing.T) {
	requireNormalizedJSON(t,
		`{"enum": "invalid", "allOf": [{"enum": ["x"]}]}`,
		`{"enum": ["x"]}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeAllOfMerge, Keys: []string{"allOf", "enum"}}})
}

func TestNormalizeSchema_TrueBranchStaysInBranchList(t *testing.T) {
	// A boolean true branch accepts any value; dropping it would narrow the
	// schema, so it becomes the empty schema instead.
	requireNormalizedJSON(t,
		`{"anyOf": [{"type": "string"}, true, false]}`,
		`{"anyOf": [{"type": "string"}, {}]}`,
		[]SchemaChange{{Path: "anyOf", Kind: SchemaChangeBoolean, Keys: []string{"anyOf"}}})
}

func TestNormalizeSchema_MalformedBranchReportedAsMalformed(t *testing.T) {
	_, changes := NormalizeSchema(map[string]any{
		"anyOf": []any{map[string]any{"type": "string"}, 7},
	})
	kinds := map[SchemaChangeKind]bool{}
	for _, ch := range changes {
		kinds[ch.Kind] = true
	}
	assert.True(t, kinds[SchemaChangeMalformed], "a numeric branch is malformed, not a boolean schema")
}

func TestNormalizeSchema_TuplePrefixKeepsUnrestrictedTail(t *testing.T) {
	// items: true, items omitted, and items: {} all allow any trailing value,
	// and must not overwrite or neutralize an existing anyOf on the array node.
	requireNormalizedJSON(t,
		`{"type": "array", "prefixItems": [{"type": "string"}], "items": true, "anyOf": [{"minItems": 1}]}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {}]}, "anyOf": [{"minItems": 1}]}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"prefixItems"}}})
	requireNormalizedJSON(t,
		`{"type": "array", "prefixItems": [{"type": "string"}]}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"prefixItems"}}})
	requireNormalizedJSON(t,
		`{"type": "array", "prefixItems": [{"type": "string"}], "items": {}}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"prefixItems"}}})
}

func TestNormalizeSchema_TupleClosedTailJoinsPositions(t *testing.T) {
	requireNormalizedJSON(t,
		`{"type": "array", "prefixItems": [{"type": "string"}], "items": {"type": "number"}}`,
		`{"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "number"}]}}`,
		[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"prefixItems"}}})
}

func TestNormalizeSchema_SiblingOneOfAnyOfIntersectsWhenPairable(t *testing.T) {
	// Both keywords must hold: every oneOf branch pairs with an anyOf branch,
	// so the merge keeps only the intersections.
	requireNormalizedJSON(t,
		`{"anyOf": [{"type": "string"}, {"type": "integer", "minimum": 3}], "oneOf": [{"type": "string", "pattern": "^x$"}, {"type": "integer", "maximum": 10}]}`,
		`{"anyOf": [{"type": "string", "pattern": "^x$"}, {"type": "integer", "minimum": 3, "maximum": 10}]}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeOneOf, Keys: []string{"anyOf", "oneOf"}}})
}

func TestNormalizeSchema_SiblingOneOfAnyOfFallsBackToUnionWhenUnpairable(t *testing.T) {
	// No oneOf branch pairs with any anyOf branch; the exact intersection is
	// empty and unrepresentable, so the merge widens to the union.
	requireNormalizedJSON(t,
		`{"anyOf": [{"type": "string"}], "oneOf": [{"type": "integer"}]}`,
		`{"anyOf": [{"type": "string"}, {"type": "integer"}]}`,
		[]SchemaChange{{Path: "", Kind: SchemaChangeOneOf, Keys: []string{"anyOf", "oneOf"}}})
}

func TestNormalizeSchema_ReviewFollowUps(t *testing.T) {
	t.Run("partial oneOf/anyOf overlap keeps only compatible pairs and all matching anyOf branches", func(t *testing.T) {
		requireNormalizedJSON(t,
			`{"anyOf": [{"type": "string"}, {"type": "boolean"}], "oneOf": [{"type": "string"}, {"type": "integer"}]}`,
			`{"anyOf": [{"type": "string"}]}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeOneOf, Keys: []string{"anyOf", "oneOf"}}})

		requireNormalizedJSON(t,
			`{"anyOf": [{"type": "string", "enum": ["a"]}, {"type": "string", "enum": ["b"]}], "oneOf": [{"type": "string"}]}`,
			`{"anyOf": [{"type": "string", "enum": ["a"]}, {"type": "string", "enum": ["b"]}]}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeOneOf, Keys: []string{"anyOf", "oneOf"}}})

		requireNormalizedJSON(t,
			`{"anyOf": [{"type": "number", "minimum": 0}], "oneOf": [{"type": "integer", "maximum": 10}]}`,
			`{"anyOf": [{"type": "integer", "minimum": 0, "maximum": 10}]}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeOneOf, Keys: []string{"anyOf", "oneOf"}}})
	})

	t.Run("type list intersects conjunctively with existing anyOf", func(t *testing.T) {
		requireNormalizedJSON(t,
			`{"type": ["string", "null"], "anyOf": [{"enum": ["x"]}]}`,
			`{"anyOf": [{"type": "string", "enum": ["x"]}]}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeTypeList, Keys: []string{"anyOf", "type"}}})

		requireNormalizedJSON(t,
			`{"type": ["string", "null"], "pattern": "^a", "anyOf": [{"pattern": "z$"}]}`,
			`{"anyOf": [{"type": "string", "pattern": "^a", "anyOf": [{"pattern": "z$"}]}, {"type": "null", "anyOf": [{"pattern": "z$"}]}]}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeTypeList, Keys: []string{"anyOf", "pattern", "type"}}})

		requireNormalizedJSON(t,
			`{"$defs": {"V": {"type": ["string", "null"], "pattern": "^a", "anyOf": [{"pattern": "z$"}]}}, "properties": {"r": {"$ref": "#/$defs/V/anyOf/0"}}}`,
			`{"$defs": {"V": {"anyOf": [{"type": "string", "pattern": "^a", "anyOf": [{"pattern": "z$"}]}, {"type": "null", "anyOf": [{"pattern": "z$"}]}]}}, "properties": {"r": {"$ref": "#/$defs/V/anyOf/0/anyOf/0"}}}`,
			[]SchemaChange{{Path: "$defs.V", Kind: SchemaChangeTypeList, Keys: []string{"anyOf", "pattern", "type"}}})
	})

	t.Run("local refs survive numeric property names, unclaimed keywords, and filtered branch shifts", func(t *testing.T) {
		requireNormalizedJSON(t,
			`{"properties": {
				"0": {"type": ["object", "null"], "properties": {"name": {"type": "string"}}},
				"alias": {"$ref": "#/properties/0/properties/name"}
			}}`,
			`{"properties": {
				"0": {"anyOf": [{"type": "object", "properties": {"name": {"type": "string"}}}, {"type": "null"}], "properties": {"name": {"type": "string"}}},
				"alias": {"$ref": "#/properties/0/properties/name"}
			}}`,
			[]SchemaChange{{Path: "properties.0", Kind: SchemaChangeTypeList, Keys: []string{"properties", "type"}}})

		requireNormalizedJSON(t,
			`{"properties": {
				"options": {"type": ["string", "null"], "properties": {"name": {"type": "string"}}},
				"alias": {"$ref": "#/properties/options/properties/name"}
			}}`,
			`{"properties": {
				"options": {"anyOf": [{"type": "string"}, {"type": "null"}], "properties": {"name": {"type": "string"}}},
				"alias": {"$ref": "#/properties/options/properties/name"}
			}}`,
			[]SchemaChange{{Path: "properties.options", Kind: SchemaChangeTypeList, Keys: []string{"properties", "type"}}})

		requireNormalizedJSON(t,
			`{"$defs": {"V": {"anyOf": [false, {"type": "string"}]}}, "properties": {"v": {"$ref": "#/$defs/V/anyOf/1"}}}`,
			`{"$defs": {"V": {"anyOf": [{"type": "string"}]}}, "properties": {"v": {"$ref": "#/$defs/V/anyOf/0"}}}`,
			[]SchemaChange{{Path: "$defs.V.anyOf", Kind: SchemaChangeBoolean, Keys: []string{"anyOf"}}})
	})

	t.Run("true-only boolean branch emits audit record", func(t *testing.T) {
		requireNormalizedJSON(t,
			`{"anyOf": [true]}`,
			`{"anyOf": [{}]}`,
			[]SchemaChange{{Path: "anyOf", Kind: SchemaChangeBoolean, Keys: []string{"anyOf"}}})
	})

	t.Run("malformed parent keyword is discarded before resolving allOf merge", func(t *testing.T) {
		requireNormalizedJSON(t,
			`{"type": "string", "pattern": 7, "allOf": [{"pattern": "^x$"}]}`,
			`{"type": "string", "pattern": "^x$"}`,
			[]SchemaChange{
				{Path: "", Kind: SchemaChangeAllOfMerge, Keys: []string{"allOf", "pattern", "type"}},
				{Path: "pattern", Kind: SchemaChangeMalformed, Keys: []string{"pattern"}},
			})
	})

	t.Run("data-valued keywords keep literal $ref maps untouched", func(t *testing.T) {
		requireNormalizedJSON(t,
			`{"anyOf": [false, {"type": "object"}], "default": {"$ref": "#/anyOf/1"}, "properties": {"default": {"$ref": "#/anyOf/1"}}}`,
			`{"anyOf": [{"type": "object"}], "default": {"$ref": "#/anyOf/1"}, "properties": {"default": {"$ref": "#/anyOf/0"}}}`,
			[]SchemaChange{{Path: "anyOf", Kind: SchemaChangeBoolean, Keys: []string{"anyOf"}}})
	})

	t.Run("refs into allOf, prefixItems, legacy tuple items, and branch intersections stay resolvable", func(t *testing.T) {
		requireNormalizedJSON(t,
			`{"allOf": [{"properties": {"a": {"type": "string"}}}], "properties": {"b": {"$ref": "#/allOf/0/properties/a"}}}`,
			`{"properties": {"a": {"type": "string"}, "b": {"$ref": "#/properties/a"}}}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeAllOfMerge, Keys: []string{"allOf", "properties"}}})

		requireNormalizedJSON(t,
			`{"allOf": [{"type": "object", "properties": {"a": {"type": "string"}}}], "properties": {"b": {"$ref": "#/allOf/0"}}}`,
			`{"type": "object", "allOf": [{"type": "object", "properties": {"a": {"type": "string"}}}], "properties": {"a": {"type": "string"}, "b": {"$ref": "#/allOf/0"}}}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeAllOfMerge, Keys: []string{"allOf", "properties"}}})

		requireNormalizedJSON(t,
			`{"type": "array", "prefixItems": [{"type": "string"}], "items": {"type": "number"}, "properties": {"p": {"$ref": "#/prefixItems/0"}, "t": {"$ref": "#/items"}}}`,
			`{"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "number"}]}, "properties": {"p": {"$ref": "#/items/anyOf/0"}, "t": {"$ref": "#/items/anyOf/1"}}}`,
			[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"prefixItems"}}})

		requireNormalizedJSON(t,
			`{"type": "array", "items": [{"type": "string"}], "additionalItems": false, "properties": {"p": {"$ref": "#/items/0"}}}`,
			`{"type": "array", "items": {"anyOf": [{"type": "string"}]}, "properties": {"p": {"$ref": "#/items/anyOf/0"}}}`,
			[]SchemaChange{{Path: "items", Kind: SchemaChangeTuple, Keys: []string{"items"}}})

		requireNormalizedJSON(t,
			`{"anyOf": [{"type": "boolean"}, {"type": "string"}], "oneOf": [{"type": "string"}], "properties": {"b": {"$ref": "#/anyOf/0"}, "s": {"$ref": "#/oneOf/0"}}}`,
			`{"anyOf": [{"type": "boolean"}, {"type": "string"}, {"type": "string"}], "properties": {"b": {"$ref": "#/anyOf/0"}, "s": {"$ref": "#/anyOf/2"}}}`,
			[]SchemaChange{{Path: "", Kind: SchemaChangeOneOf, Keys: []string{"anyOf", "oneOf", "properties"}}})
	})
}
