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

// requireNormalized runs NormalizeSchema over input and returns the decoded
// result for assertions that need raw maps. The input decodes with UseNumber
// like the MCP converter, so exact numeric tokens survive.
func normalizedJSON(t *testing.T, input string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader([]byte(input)))
	dec.UseNumber()
	var schema map[string]any
	require.NoError(t, dec.Decode(&schema))
	normalized, _ := NormalizeSchema(schema)
	return normalized
}

func TestNormalizeSchema_AllOfBoundsMergePicksStricter(t *testing.T) {
	// pickStricterNumber: lower bounds keep the larger, upper bounds the
	// smaller; non-numeric operands fall back to the other side.
	out := normalizedJSON(t,
		`{"minimum": 0, "maximum": 100, "minLength": 2, "maxLength": 80,
		"allOf": [{"minimum": 3, "maxLength": 20}, {"minimum": "bad"}]}`)
	assert.Equal(t, json.Number("3"), out["minimum"], "larger lower bound wins")
	assert.Equal(t, json.Number("20"), out["maxLength"], "smaller upper bound wins")
	assert.Equal(t, json.Number("2"), out["minLength"], "member without minLength keeps the node's")

	// An exact large-integer bound survives the merge without rounding.
	out = normalizedJSON(t,
		`{"minimum": 0, "allOf": [{"minimum": 9007199254740993}]}`)
	assert.Equal(t, json.Number("9007199254740993"), out["minimum"],
		"merged bound keeps the exact json.Number token")
}

func TestNormalizeSchema_AllOfPropertiesConflictBecomesAnyOf(t *testing.T) {
	out := normalizedJSON(t,
		`{"allOf": [
			{"properties": {"x": {"type": "string"}}},
			{"properties": {"x": {"type": "integer"}}},
			{"properties": {"y": {"type": "boolean"}}}
		]}`)
	props := out["properties"].(map[string]any)
	merged := props["x"].(map[string]any)
	branches := merged["anyOf"].([]any)
	require.Len(t, branches, 2)
	assert.Equal(t, map[string]any{"type": "string"}, branches[0])
	assert.Equal(t, map[string]any{"type": "integer"}, branches[1])
	assert.Equal(t, map[string]any{"type": "boolean"}, props["y"], "non-conflicting property is adopted")

	// Identical property schemas in multiple members merge without conflict.
	out = normalizedJSON(t,
		`{"allOf": [
			{"properties": {"same": {"type": "string"}}},
			{"properties": {"same": {"type": "string"}}}
		]}`)
	props = out["properties"].(map[string]any)
	assert.Equal(t, map[string]any{"type": "string"}, props["same"], "equal schemas merge in place")
}

func TestNormalizeSchema_AllOfRequiredUnionsSortedSkippingNonStrings(t *testing.T) {
	out := normalizedJSON(t,
		`{"required": ["b"], "allOf": [{"required": ["a", 3, "c"]}]}`)
	assert.Equal(t, []any{"a", "b", "c"}, out["required"])
}

func TestNormalizeSchema_AllOfKeywordConflictRecords(t *testing.T) {
	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(
		`{"pattern": "^a$", "allOf": [{"pattern": "^b$"}]}`), &schema))
	_, changes := NormalizeSchema(schema)
	found := false
	for _, ch := range changes {
		if ch.Kind == SchemaChangeAllOfConflict && ch.Keys[0] == "pattern" {
			found = true
		}
	}
	assert.True(t, found, "a conflicting keyword records an all_of_conflict")
}

func TestNormalizeSchema_AllOfEnumMergeShapes(t *testing.T) {
	// Both enums are lists: intersection.
	out := normalizedJSON(t, `{"enum": ["a", "b"], "allOf": [{"enum": ["b", "c"]}]}`)
	assert.Equal(t, []any{"b"}, out["enum"])

	// The node has no enum: the member's is adopted.
	out = normalizedJSON(t, `{"allOf": [{"enum": ["x"]}]}`)
	assert.Equal(t, []any{"x"}, out["enum"])

	// The member enum is malformed: the node's list is untouched.
	out = normalizedJSON(t, `{"enum": ["k"], "allOf": [{"enum": "invalid"}]}`)
	assert.Equal(t, []any{"k"}, out["enum"])
}

func TestNormalizeSchema_JSONTypes(t *testing.T) {
	// jsonTypeOf through const values of every JSON type, including exact
	// large integers and fractional numbers via json.Number.
	cases := []struct {
		input string
		typ   string
	}{
		{`{"const": "s"}`, "string"},
		{`{"const": true}`, "boolean"},
		{`{"const": 7}`, "integer"},
		{`{"const": 1.5}`, "number"},
		{`{"const": 9007199254740993}`, "integer"},
		{`{"const": [1]}`, "array"},
		{`{"const": {"a": 1}}`, "object"},
		{`{"const": null}`, "null"},
	}
	for _, tc := range cases {
		out := normalizedJSON(t, tc.input)
		assert.Equal(t, tc.typ, out["type"], "input %s", tc.input)
	}
}

func TestNormalizeSchema_AdditionalPropertiesForms(t *testing.T) {
	// Schema object form is normalized.
	out := normalizedJSON(t,
		`{"type": "object", "additionalProperties": {"type": "string", "minLength": 1}}`)
	ap := out["additionalProperties"].(map[string]any)
	assert.Equal(t, "string", ap["type"])

	// Boolean forms are kept as-is.
	out = normalizedJSON(t, `{"type": "object", "additionalProperties": false}`)
	assert.Equal(t, false, out["additionalProperties"])

	// Malformed values are dropped with a change record.
	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(
		`{"type": "object", "additionalProperties": 7}`), &schema))
	normalized, changes := NormalizeSchema(schema)
	assert.NotContains(t, normalized, "additionalProperties")
	assert.Contains(t, changesText(changes), "malformed")
}

func TestNormalizeSchema_ObjectMapForms(t *testing.T) {
	// properties and $defs entries are normalized recursively; a malformed
	// map value is dropped.
	out := normalizedJSON(t,
		`{"type": "object", "properties": {"a": {"const": 1}}, "$defs": {"D": {"oneOf": [{"type": "string"}]}}}`)
	props := out["properties"].(map[string]any)
	assert.Equal(t, []any{json.Number("1")}, props["a"].(map[string]any)["enum"])
	defs := out["$defs"].(map[string]any)
	assert.Equal(t, "anyOf", branchKey(defs["D"].(map[string]any)))

	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(
		`{"type": "object", "properties": {"bad": 7}}`), &schema))
	normalized, changes := NormalizeSchema(schema)
	props = normalized["properties"].(map[string]any)
	assert.NotContains(t, props, "bad", "non-object property is dropped")
	assert.Contains(t, changesText(changes), "malformed")
}

func TestNormalizeSchema_ItemsForms(t *testing.T) {
	// Map items normalize recursively.
	out := normalizedJSON(t, `{"type": "array", "items": {"const": "x"}}`)
	assert.Equal(t, []any{"x"}, out["items"].(map[string]any)["enum"])

	// Malformed items are dropped.
	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"type": "array", "items": "x"}`), &schema))
	normalized, changes := NormalizeSchema(schema)
	assert.NotContains(t, normalized, "items")
	assert.Contains(t, changesText(changes), "malformed")

	// Tuple items with only non-object positions are dropped.
	require.NoError(t, json.Unmarshal([]byte(`{"type": "array", "items": [7, 8]}`), &schema))
	normalized, _ = NormalizeSchema(schema)
	assert.NotContains(t, normalized, "items")
}

func TestNormalizeSchema_BranchListForms(t *testing.T) {
	// A malformed list value is dropped with a malformed record.
	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"anyOf": 7}`), &schema))
	normalized, changes := NormalizeSchema(schema)
	assert.NotContains(t, normalized, "anyOf")
	assert.Contains(t, changesText(changes), "malformed")

	// all empty entries drop the keyword entirely.
	require.NoError(t, json.Unmarshal([]byte(`{"oneOf": [false, 7]}`), &schema))
	normalized, changes = NormalizeSchema(schema)
	assert.NotContains(t, normalized, "oneOf")
	assert.Contains(t, changesText(changes), "boolean_schema")
	assert.Contains(t, changesText(changes), "malformed")
}

func TestNormalizeSchema_SiblingOneOfAnyOfBoundsIntersect(t *testing.T) {
	// intersectKeywordValues through paired branches: lower bound keeps the
	// larger, upper bound the smaller, and equal non-bound values merge.
	out := normalizedJSON(t,
		`{"anyOf": [{"type": "integer", "minimum": 0, "maximum": 100}],
		 "oneOf": [{"type": "integer", "minimum": 5, "maximum": 50}]}`)
	branches := out["anyOf"].([]any)
	require.Len(t, branches, 1)
	pair := branches[0].(map[string]any)
	assert.Equal(t, json.Number("5"), pair["minimum"])
	assert.Equal(t, json.Number("50"), pair["maximum"])
}

func TestNormalizeSchema_SanitizeValueShapes(t *testing.T) {
	// isNumberValue/isCountValue via malformed typed keywords.
	out := normalizedJSON(t,
		`{"type": "number", "minimum": "3", "maxLength": -1.5, "pattern": 7}`)
	assert.NotContains(t, out, "minimum")
	assert.NotContains(t, out, "maxLength")
	assert.NotContains(t, out, "pattern")
}

func TestNormalizeSchema_DraftRequiredForms(t *testing.T) {
	// A draft-3 required:false on a property leaves the parent's list alone.
	out := normalizedJSON(t,
		`{"type": "object", "required": ["keep"],
		 "properties": {"opt": {"type": "string", "required": false}}}`)
	assert.Equal(t, []any{"keep"}, out["required"])
}

func TestNormalizeSchema_RefPointerPathForms(t *testing.T) {
	// dottedPointerPath through a ref with array indices and escapes.
	requireNormalizedJSON(t,
		`{"anyOf": [{"type": "string"}],
		 "$defs": {"V": {"anyOf": [{"type": "null"}, {"type": "string"}]}},
		 "alias": {"$ref": "#/$defs/V/anyOf[0]"}}`,
		`{"anyOf": [{"type": "string"}],
		 "$defs": {"V": {"anyOf": [{"type": "null"}, {"type": "string"}]}},
		 "alias": {"$ref": "#/$defs/V/anyOf[0]"}}`,
		nil)
}

func changesText(changes []SchemaChange) string {
	out := ""
	for _, ch := range changes {
		out += string(ch.Kind) + ","
	}
	return out
}

func branchKey(node map[string]any) string {
	if _, ok := node["anyOf"]; ok {
		return "anyOf"
	}
	if _, ok := node["oneOf"]; ok {
		return "oneOf"
	}
	return ""
}

func TestNormalizeSchema_EdgeBranches(t *testing.T) {
	t.Run("malformed properties and defs map entries", func(t *testing.T) {
		// normalizeObjectMap drops a present-but-non-map value.
		var schema map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(`{"properties": 7}`)))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&schema))
		out, changes := NormalizeSchema(schema)
		assert.NotContains(t, out, "properties")
		assert.Contains(t, changesText(changes), "malformed")
	})

	t.Run("unencodable and undecodable inputs return unchanged", func(t *testing.T) {
		// A channel cannot be JSON-encoded: the input comes back as-is.
		schema := map[string]any{"type": make(chan int)}
		out, changes := NormalizeSchema(schema)
		assert.Equal(t, schema, out)
		assert.Empty(t, changes)
	})

	t.Run("items false records boolean rewrite", func(t *testing.T) {
		out := normalizedJSON(t, `{"type": "array", "items": false}`)
		assert.NotContains(t, out, "items")
	})

	t.Run("closed tuple with items false collapses to positions", func(t *testing.T) {
		out := normalizedJSON(t, `{"type": "array", "prefixItems": [{"type": "string"}], "items": false}`)
		items := out["items"].(map[string]any)
		branches := items["anyOf"].([]any)
		require.Len(t, branches, 1)
	})

	t.Run("allOf list with malformed member drops it", func(t *testing.T) {
		out := normalizedJSON(t, `{"allOf": [{"type": "string"}, 7]}`)
		assert.Equal(t, "string", out["type"])
	})

	t.Run("allOf with no object members is skipped", func(t *testing.T) {
		out := normalizedJSON(t, `{"allOf": []}`)
		assert.NotContains(t, out, "allOf")
	})

	t.Run("oneOf with non-object member falls back to union", func(t *testing.T) {
		// A non-object oneOf entry cannot pair, so the union keeps both lists.
		out := normalizedJSON(t, `{"anyOf": [{"type": "string"}], "oneOf": [7]}`)
		branches := out["anyOf"].([]any)
		assert.NotEmpty(t, branches)
	})

	t.Run("member properties value malformed is ignored", func(t *testing.T) {
		out := normalizedJSON(t, `{"allOf": [{"properties": 7}]}`)
		assert.NotContains(t, out, "properties")
	})

	t.Run("enum intersection keeps node order", func(t *testing.T) {
		out := normalizedJSON(t, `{"enum": ["c", "a", "b"], "allOf": [{"enum": ["b", "a", "d"]}]}`)
		assert.Equal(t, []any{"a", "b"}, out["enum"])
	})

	t.Run("sibling oneOf anyOf shared keyword equal values merge", func(t *testing.T) {
		out := normalizedJSON(t,
			`{"anyOf": [{"type": "string", "pattern": "^x$"}],
			 "oneOf": [{"type": "string", "pattern": "^x$"}]}`)
		branches := out["anyOf"].([]any)
		require.Len(t, branches, 1)
		assert.Equal(t, "^x$", branches[0].(map[string]any)["pattern"])
	})

	t.Run("const fractional number types as number", func(t *testing.T) {
		out := normalizedJSON(t, `{"const": 2.5}`)
		assert.Equal(t, "number", out["type"])
	})

	t.Run("const json.Number whole float types as integer", func(t *testing.T) {
		// A whole-valued float token like 3.0 types as integer.
		var schema map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(`{"const": 3.0}`)))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&schema))
		out, _ := NormalizeSchema(schema)
		assert.Equal(t, "integer", out["type"])
	})

	t.Run("const fractional json exponent types as number", func(t *testing.T) {
		var schema map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(`{"const": 1e400}`)))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&schema))
		out, _ := NormalizeSchema(schema)
		assert.Equal(t, "number", out["type"], "an unparsable-as-float exponent still types as number")
	})

	t.Run("draft-3 required true on first property", func(t *testing.T) {
		out := normalizedJSON(t,
			`{"type": "object", "properties": {"first": {"type": "string", "required": true}}}`)
		assert.Equal(t, []any{"first"}, out["required"])
	})

	t.Run("type list with non-string members records malformed", func(t *testing.T) {
		out := normalizedJSON(t, `{"type": [7, "string"]}`)
		branches := out["anyOf"].([]any)
		require.Len(t, branches, 1)
		assert.Equal(t, "string", branches[0].(map[string]any)["type"])
	})

	t.Run("negative and fractional counts are malformed", func(t *testing.T) {
		out := normalizedJSON(t, `{"type": "string", "minLength": -1}`)
		assert.NotContains(t, out, "minLength")
		out = normalizedJSON(t, `{"type": "string", "maxLength": 1.5}`)
		assert.NotContains(t, out, "maxLength")
		out = normalizedJSON(t, `{"type": "string", "minLength": "3"}`)
		assert.NotContains(t, out, "minLength")
	})

	t.Run("required non-list value is dropped as malformed", func(t *testing.T) {
		out := normalizedJSON(t, `{"type": "object", "required": "single"}`)
		assert.NotContains(t, out, "required")
	})

	t.Run("ref pointer with numeric segment", func(t *testing.T) {
		out := normalizedJSON(t,
			`{"$defs": {"V": {"anyOf": [{"type": "null"}, {"type": "string"}]}},
			 "alias": {"$ref": "#/$defs/V/anyOf/0"}}`)
		alias := out["alias"].(map[string]any)
		assert.Equal(t, "#/$defs/V/anyOf/0", alias["$ref"], "alias ref is preserved verbatim")
	})
}
