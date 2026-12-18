//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

func TestConvertMCPSchema_TypeArrays(t *testing.T) {
	for _, types := range [][]any{
		{"null", "integer"},
		{"integer", "null"},
		{"null", "string"},
		{"string", "number"},
		{"null", "array", "object"},
		{"null"},
		{"boolean"},
		{"null", 1, "integer"},
	} {
		t.Run(typeArrayName(types), func(t *testing.T) {
			input := map[string]any{"type": types, "description": "value"}
			before, err := json.Marshal(input)
			require.NoError(t, err)
			encoded, err := json.Marshal(convertMCPSchemaToSchema(input))
			require.NoError(t, err)
			var wire map[string]any
			require.NoError(t, json.Unmarshal(encoded, &wire))
			require.NotContains(t, wire, "type")
			var branches []any
			for _, value := range types {
				name, ok := value.(string)
				if !ok {
					continue
				}
				branches = append(branches, map[string]any{"type": name})
			}
			require.Equal(t, branches, wire["anyOf"])
			require.Equal(t, "value", wire["description"])
			after, err := json.Marshal(input)
			require.NoError(t, err)
			require.Equal(t, before, after, "conversion must not mutate remote schemas")
		})
	}
}

func typeArrayName(types []any) string {
	name := ""
	for i, value := range types {
		if i > 0 {
			name += "_"
		}
		text, ok := value.(string)
		if !ok {
			name += "nonstring"
			continue
		}
		name += text
	}
	return name
}

func TestConvertMCPSchema_TypeArraysAtSupportedPositions(t *testing.T) {
	requireConvertedJSON(t, `{
		"type": "object",
		"additionalProperties": false,
		"default": 1,
		"enum": ["root"],
		"items": {"type": ["null", "string"]},
		"anyOf": [{"type": "integer", "pattern": "^[0-9]+$"}],
		"required": ["anchor"],
		"properties": {
			"anchor": {"type": "string"},
			"limit": {"type": ["null", "integer"], "default": 50, "enum": [null, 50, 100]},
			"title": {"type": ["integer", "null"]},
			"options": {
				"type": ["object", "null"],
				"required": ["name"],
				"properties": {"name": {"type": ["string", "null"], "pattern": "^[a-z]+$"}}
			},
			"rows": {
				"type": ["array", "null"],
				"items": {
					"type": ["object", "null"],
					"default": "kept-on-items",
					"properties": {"count": {"type": ["null", "integer"]}}
				}
			},
			"reference": {"$ref": "#/$defs/Value"}
		},
		"$defs": {
			"Value": {
				"type": ["null", "array"],
				"items": {"type": ["null", "string"]},
				"default": "kept",
				"additionalProperties": false
			}
		}
	}`, `{
		"type": "object",
		"anyOf": [{"type": "integer", "pattern": "^[0-9]+$"}],
		"required": ["anchor"],
		"properties": {
			"anchor": {"type": "string"},
			"limit": {
				"anyOf": [{"type": "null"}, {"type": "integer"}],
				"default": 50,
				"enum": [null, 50, 100]
			},
			"options": {
				"anyOf": [
					{
						"type": "object",
						"required": ["name"],
						"properties": {
							"name": {"anyOf": [{"type": "string", "pattern": "^[a-z]+$"}, {"type": "null"}]}
						}
					},
					{"type": "null"}
				]
			},
			"reference": {"$ref": "#/$defs/Value"},
			"rows": {
				"anyOf": [
					{
						"type": "array",
						"items": {
							"anyOf": [
								{
									"type": "object",
									"properties": {"count": {"anyOf": [{"type": "null"}, {"type": "integer"}]}}
								},
								{"type": "null"}
							],
							"default": "kept-on-items"
						}
					},
					{"type": "null"}
				]
			},
			"title": {"anyOf": [{"type": "integer"}, {"type": "null"}]}
		},
		"items": {"anyOf": [{"type": "null"}, {"type": "string"}]},
		"additionalProperties": false,
		"default": 1,
		"enum": ["root"],
		"$defs": {
			"Value": {
				"anyOf": [{"type": "null"}, {"type": "array", "items": {"anyOf": [{"type": "null"}, {"type": "string"}]}}],
				"default": "kept"
			}
		}
	}`)
}

func TestConvertMCPSchema_TypeListKeywordSplit(t *testing.T) {
	// Keywords that belong to one type move into that type's branch.
	requireConvertedJSON(t,
		`{"type": ["array", "string"], "items": {"type": "integer"}, "pattern": "^x$"}`,
		`{"anyOf": [{"type": "array", "items": {"type": "integer"}}, {"type": "string", "pattern": "^x$"}]}`)
	// The transplant set covers child schemas. Bounds and counts are preserved
	// by NormalizeSchema but only reach the model once tool.Schema grows the
	// corresponding fields (see open PR #2508); with the current Schema they
	// are dropped by the final decode.
	requireConvertedJSON(t,
		`{"type": ["string", "number"], "minLength": 2, "minimum": 0}`,
		`{"anyOf": [{"type": "string"}, {"type": "number"}]}`)
	// A single-type list keeps the node's keywords in place.
	requireConvertedJSON(t,
		`{"type": ["array"], "items": {"type": "integer"}}`,
		`{"anyOf": [{"type": "array"}], "items": {"type": "integer"}}`)
	// A keyword for a type the list does not contain can never apply, so it is
	// dropped instead of hanging beside the branches. minLength is preserved
	// by NormalizeSchema but only reaches the model once tool.Schema grows the
	// corresponding fields (see open PR #2508).
	requireConvertedJSON(t,
		`{"type": ["string", "array"], "properties": {"a": {"type": "integer"}}, "minLength": 2}`,
		`{"anyOf": [{"type": "string"}, {"type": "array"}]}`)
}

func TestConvertMCPSchema_MalformedValueShapesDropped(t *testing.T) {
	// Bounds and counts must decode into Schema's typed fields; a value of the
	// wrong shape is dropped so the rest of the schema still converts.
	requireConvertedJSON(t,
		`{"type": "string", "minLength": -1}`,
		`{"type": "string"}`)
	requireConvertedJSON(t,
		`{"type": "string", "maxLength": 1.5}`,
		`{"type": "string"}`)
	requireConvertedJSON(t,
		`{"type": "number", "minimum": "3"}`,
		`{"type": "number"}`)
	requireConvertedJSON(t,
		`{"type": "string", "format": ["email"]}`,
		`{"type": "string"}`)
	// Draft-4 boolean exclusives take their numeric draft-6+ form: true moves
	// the guarded bound across, false just disappears. The moved numeric bound
	// only reaches the model once tool.Schema grows the corresponding fields
	// (see open PR #2508).
	requireConvertedJSON(t,
		`{"type": "number", "minimum": 0, "exclusiveMinimum": true}`,
		`{"type": "number"}`)
	requireConvertedJSON(t,
		`{"type": "number", "maximum": 5, "exclusiveMaximum": false}`,
		`{"type": "number"}`)
	// A draft-3 "required": true on a property moves into the parent's
	// required list, keeping existing names and listing added ones in order.
	requireConvertedJSON(t,
		`{"type": "object", "required": ["z"], "properties": {"b": {"type": "string", "required": true}, "a": {"type": "integer", "required": true}, "o": {"type": "string", "required": false}}}`,
		`{"type": "object", "required": ["z", "a", "b"], "properties": {"a": {"type": "integer"}, "b": {"type": "string"}, "o": {"type": "string"}}}`)
}

func TestConvertMCPSchema_ConstantWholeNumberTypesAsInteger(t *testing.T) {
	// JSON has one number type; JSON Schema calls a whole number an integer.
	requireConvertedJSON(t,
		`{"const": 5}`,
		`{"type": "integer", "enum": [5]}`)
	requireConvertedJSON(t,
		`{"const": 5.5}`,
		`{"type": "number", "enum": [5.5]}`)

	// Integers above 2^53 keep their exact JSON token through MCP schema conversion.
	s := convertMCPSchemaToSchema(json.RawMessage(`{"const": 9007199254740993, "default": 9007199254740995}`))
	require.Equal(t, "integer", s.Type)
	require.Equal(t, []any{json.Number("9007199254740993")}, s.Enum)
	require.Equal(t, json.Number("9007199254740995"), s.Default)
	wire, err := json.Marshal(s)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"integer","default":9007199254740995,"enum":[9007199254740993]}`, string(wire))
	require.Contains(t, string(wire), "9007199254740993")
	require.Contains(t, string(wire), "9007199254740995")

	// Exercise raw []byte schema input, SSE data-frame capture, and canonical decimal edge cases.
	rawSliceSchema := convertMCPSchemaToSchema([]byte(`{"const": 0.0, "default": {"nested": [1.5, -2.5]}}`))
	require.Equal(t, "integer", rawSliceSchema.Type)
	require.True(t, sameDecimalValue("+1.20e1", "12"))
	require.True(t, sameDecimalValue("0.00", "-0"))
	require.False(t, sameDecimalValue("1e500", "1"))
	require.False(t, sameDecimalValue("1.2.3", "1.2"))
	require.False(t, sameDecimalValue("", "0"))

	_, capture := withRawToolSchemaCapture(context.Background())
	capture.recordHTTPPayload([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[{\"name\":\"sse_tool\",\"inputSchema\":{\"const\":9007199254740993}}]}}\n\n"))
	tools := []tmcp.Tool{{Name: "sse_tool"}}
	capture.applyToTools(tools)
	wrapped := newMCPTool(tools[0], nil)
	require.Equal(t, []any{json.Number("9007199254740993")}, wrapped.Declaration().InputSchema.Enum)
}

func TestNormalizeSchemaReportsChanges(t *testing.T) {
	input := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{"oneOf": []any{map[string]any{"type": "string"}}},
			"rows": map[string]any{"type": "array", "items": []any{map[string]any{"type": "string"}}},
			"bad":  map[string]any{"items": "x"},
			"free": true,
		},
	}
	out, changes := tool.NormalizeSchema(input)
	require.NotNil(t, out)
	require.ElementsMatch(t, []tool.SchemaChange{
		{Path: "properties.mode", Kind: tool.SchemaChangeOneOf, Keys: []string{"oneOf"}},
		{Path: "properties.rows.items", Kind: tool.SchemaChangeTuple, Keys: []string{"items"}},
		{Path: "properties.bad.items", Kind: tool.SchemaChangeMalformed, Keys: []string{"items"}},
		{Path: "properties.free", Kind: tool.SchemaChangeBoolean},
	}, changes)
	// The caller's map is unchanged.
	require.Contains(t, input["properties"].(map[string]any)["mode"].(map[string]any), "oneOf")
}

func TestNormalizeSchemaReportsDraftForms(t *testing.T) {
	input := map[string]any{
		"type":             "object",
		"properties":       map[string]any{"id": map[string]any{"type": "string", "required": true}},
		"minimum":          3.0,
		"exclusiveMinimum": true,
	}
	_, changes := tool.NormalizeSchema(input)
	require.ElementsMatch(t, []tool.SchemaChange{
		{Path: "properties.id", Kind: tool.SchemaChangeDraft, Keys: []string{"required", "type"}},
		{Path: "", Kind: tool.SchemaChangeDraft, Keys: []string{"exclusiveMinimum", "minimum", "properties", "required", "type"}},
	}, changes)
}

func TestConvertMCPSchema_BaselineSingleTypeJSON(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "integer", input: `{"type":"integer"}`, want: `{"type":"integer"}`},
		{name: "string", input: `{"type":"string"}`, want: `{"type":"string"}`},
		{name: "boolean", input: `{"type":"boolean"}`, want: `{"type":"boolean"}`},
		{name: "number", input: `{"type":"number"}`, want: `{"type":"number"}`},
		{name: "object", input: `{"type":"object"}`, want: `{"type":"object"}`},
		{name: "array", input: `{"type":"array"}`, want: `{"type":"array"}`},
		{
			name: "nested properties defaults enums required items refs defs",
			input: `{
				"type": "object",
				"description": "root",
				"pattern": "^root$",
				"default": 1,
				"enum": ["a"],
				"items": {"type": "string", "default": "kept"},
				"additionalProperties": false,
				"anyOf": [{"type": "string", "pattern": "^[a-z]+$"}, {"type": "null"}],
				"required": ["name", "count"],
				"$ref": "#/$defs/Root",
				"$defs": {
					"Item": {
						"type": "object",
						"description": "item def",
						"default": "nope",
						"enum": ["x"],
						"items": {"type": "integer"},
						"additionalProperties": false,
						"anyOf": [{"type": "null"}],
						"properties": {
							"label": {"type": "string", "default": "n", "enum": ["n", "y"]}
						},
						"required": ["label"]
					}
				},
				"properties": {
					"name": {
						"type": "string",
						"description": "name",
						"pattern": "^[a-z]+$",
						"default": "ada",
						"enum": ["ada", "grace"],
						"anyOf": [{"type": "null"}]
					},
					"count": {"type": "integer"},
					"ok": {"type": "boolean", "default": true},
					"ratio": {"type": "number"},
					"meta": {
						"type": "object",
						"additionalProperties": {"type": "string", "default": "x"},
						"required": ["id"],
						"properties": {"id": {"type": "integer", "default": 7}}
					},
					"tags": {
						"type": "array",
						"items": {
							"type": "string",
							"description": "tag",
							"default": "kept-on-items",
							"enum": ["a"],
							"items": {"type": "number"},
							"additionalProperties": false,
							"anyOf": [{"type": "null"}],
							"pattern": "^[a-z]$"
						}
					},
					"ref": {"$ref": "#/$defs/Item", "type": "object"}
				}
			}`,
			want: `{
				"type": "object",
				"description": "root",
				"anyOf": [{"type": "string", "pattern": "^[a-z]+$"}, {"type": "null"}],
				"pattern": "^root$",
				"required": ["name", "count"],
				"properties": {
					"count": {"type": "integer"},
					"meta": {
						"type": "object",
						"required": ["id"],
						"properties": {"id": {"type": "integer", "default": 7}},
						"additionalProperties": {"default": "x", "type": "string"}
					},
					"name": {
						"type": "string",
						"description": "name",
						"anyOf": [{"type": "null"}],
						"pattern": "^[a-z]+$",
						"default": "ada",
						"enum": ["ada", "grace"]
					},
					"ok": {"type": "boolean", "default": true},
					"ratio": {"type": "number"},
					"ref": {"type": "object", "$ref": "#/$defs/Item"},
					"tags": {
						"type": "array",
						"items": {
							"type": "string",
							"description": "tag",
							"anyOf": [{"type": "null"}],
							"pattern": "^[a-z]$",
							"items": {"type": "number"},
							"additionalProperties": false,
							"default": "kept-on-items",
							"enum": ["a"]
						}
					}
				},
				"items": {"type": "string", "default": "kept"},
				"additionalProperties": false,
				"default": 1,
				"enum": ["a"],
				"$ref": "#/$defs/Root",
				"$defs": {
					"Item": {
						"type": "object",
						"description": "item def",
						"anyOf": [{"type": "null"}],
						"required": ["label"],
						"properties": {
							"label": {"type": "string", "default": "n", "enum": ["n", "y"]}
						},
						"items": {"type": "integer"},
						"additionalProperties": false,
						"default": "nope",
						"enum": ["x"]
					}
				}
			}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireConvertedJSON(t, tc.input, tc.want)
		})
	}
}

func requireConvertedJSON(t *testing.T, input, want string) {
	t.Helper()
	var decoded any
	require.NoError(t, json.Unmarshal([]byte(input), &decoded))
	before, err := json.Marshal(decoded)
	require.NoError(t, err)

	got, err := json.Marshal(convertMCPSchemaToSchema(decoded))
	require.NoError(t, err)
	after, err := json.Marshal(decoded)
	require.NoError(t, err)
	require.Equal(t, before, after, "conversion must not mutate remote schemas")

	var compact bytes.Buffer
	require.NoError(t, json.Compact(&compact, []byte(want)))
	require.Equal(t, compact.String(), string(got))
}

func TestConvertMCPSchema_Basic(t *testing.T) {
	mcpSchema := map[string]any{
		"type":        "object",
		"description": "test schema",
		"required":    []any{"a", "b"},
		"properties": map[string]any{
			"a": map[string]any{"type": "string", "pattern": "^[a-z]+$"},
			"b": map[string]any{"type": "number", "description": "bbb"},
		},
	}

	s := convertMCPSchemaToSchema(mcpSchema)
	require.Equal(t, "object", s.Type)
	require.Equal(t, "test schema", s.Description)
	require.ElementsMatch(t, []string{"a", "b"}, s.Required)
	require.Equal(t, "string", s.Properties["a"].Type)
	require.Equal(t, "^[a-z]+$", s.Properties["a"].Pattern)
	require.Equal(t, "number", s.Properties["b"].Type)
	require.Equal(t, "bbb", s.Properties["b"].Description)
}

func TestConvertProperties_Nil(t *testing.T) {
	schema := convertMCPSchemaToSchema(map[string]any{"type": "object"})
	require.Nil(t, schema.Properties)
}

func TestConvertMCPSchema_OneOfMergedIntoAnyOf(t *testing.T) {
	requireConvertedJSON(t, `{
		"type": "object",
		"properties": {
			"mode": {"oneOf": [{"type": "string", "enum": ["a", "b"]}, {"type": "integer"}]}
		}
	}`, `{
		"type": "object",
		"properties": {
			"mode": {"anyOf": [{"type": "string", "enum": ["a", "b"]}, {"type": "integer"}]}
		}
	}`)

	// Keyword anyOf branches come first, oneOf branches append after.
	requireConvertedJSON(t, `{
		"description": "d",
		"oneOf": [{"type": "integer"}],
		"anyOf": [{"type": "string"}]
	}`, `{
		"description": "d",
		"anyOf": [{"type": "string"}, {"type": "integer"}]
	}`)
}

func TestConvertMCPSchema_ConstBecomesEnum(t *testing.T) {
	// const is a one-value enum; the type comes from the value when absent.
	requireConvertedJSON(t, `{"const": "US"}`, `{"type": "string", "enum": ["US"]}`)
	requireConvertedJSON(t,
		`{"type": "integer", "description": "d", "const": 5}`,
		`{"type": "integer", "description": "d", "enum": [5]}`)
	requireConvertedJSON(t, `{"const": true}`, `{"type": "boolean", "enum": [true]}`)
	requireConvertedJSON(t, `{"const": null}`, `{"type": "null", "enum": [null]}`)
	// A sibling enum is intersected with the const singleton: the source
	// accepts only the value both allow.
	requireConvertedJSON(t,
		`{"const": "US", "enum": ["US", "CA"]}`,
		`{"type": "string", "enum": ["US"]}`)
}

func TestConvertMCPSchema_TupleAndPrefixItems(t *testing.T) {
	requireConvertedJSON(t, `{
		"type": "array",
		"items": [{"type": "string"}, {"type": "integer"}]
	}`, `{
		"type": "array",
		"items": {"anyOf": [{"type": "string"}, {"type": "integer"}, {}]}
	}`)

	requireConvertedJSON(t, `{
		"type": "array",
		"items": [{"type": "string"}, {"type": "integer"}],
		"additionalItems": false
	}`, `{
		"type": "array",
		"items": {"anyOf": [{"type": "string"}, {"type": "integer"}]}
	}`)

	requireConvertedJSON(t, `{
		"type": "array",
		"prefixItems": [{"type": "string"}],
		"items": {"type": "number"}
	}`, `{
		"type": "array",
		"items": {"anyOf": [{"type": "string"}, {"type": "number"}]}
	}`)
}

func TestConvertMCPSchema_NestedArrayItemsKept(t *testing.T) {
	requireConvertedJSON(t, `{
		"type": "array",
		"items": {"type": "array", "items": {"type": "string", "enum": ["x", "y"], "default": "x"}}
	}`, `{
		"type": "array",
		"items": {"type": "array", "items": {"type": "string", "default": "x", "enum": ["x", "y"]}}
	}`)
}

func TestConvertMCPSchema_AllOfMerged(t *testing.T) {
	// Members merge: properties union, required union, absent keywords fill in.
	requireConvertedJSON(t, `{
		"description": "own",
		"allOf": [
			{"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"]},
			{"properties": {"b": {"type": "integer"}}}
		]
	}`, `{
		"type": "object",
		"description": "own",
		"required": ["a"],
		"properties": {"a": {"type": "string"}, "b": {"type": "integer"}}
	}`)

	// Two schemas for the same property become a choice.
	requireConvertedJSON(t, `{
		"allOf": [
			{"properties": {"x": {"type": "string"}}},
			{"properties": {"x": {"type": "integer"}}}
		]
	}`, `{
		"properties": {"x": {"anyOf": [{"type": "string"}, {"type": "integer"}]}}
	}`)

	// Enums intersect.
	requireConvertedJSON(t,
		`{"enum": ["a", "b", "c"], "allOf": [{"enum": ["b", "c", "d"]}]}`,
		`{"enum": ["b", "c"]}`)

	// Bounds keep the stricter of two values; both must hold, so that is exact.
	// The numeric bounds are preserved by NormalizeSchema but only reach the
	// model once tool.Schema grows the corresponding fields (see open PR #2508).
	requireConvertedJSON(t,
		`{"minLength": 1, "maxLength": 30, "allOf": [{"minLength": 5, "maxLength": 20}]}`,
		`{}`)
	requireConvertedJSON(t,
		`{"minimum": 0, "allOf": [{"minimum": 3, "exclusiveMaximum": 10}]}`,
		`{}`)

	// The required union is sorted, so the merge is stable no matter which
	// member listed a name.
	requireConvertedJSON(t,
		`{"required": ["b"], "allOf": [{"required": ["a", "c"]}]}`,
		`{"required": ["a", "b", "c"]}`)

	// Annotations never conflict; the node's own text wins.
	requireConvertedJSON(t,
		`{"description": "own", "allOf": [{"description": "member", "type": "string"}]}`,
		`{"type": "string", "description": "own"}`)
}

func TestConvertMCPSchema_MalformedKeywordsDropped(t *testing.T) {
	// A malformed keyword must never fail the whole schema. Booleans: true is
	// the empty schema (any value); false and non-schema shapes are dropped.
	requireConvertedJSON(t, `{
		"type": "object",
		"properties": {"good": {"type": "string"}, "gone": false, "anything": true},
		"required": ["good", 5, "also-good"],
		"items": "not a schema"
	}`, `{
		"type": "object",
		"required": ["good", "also-good"],
		"properties": {"anything": {}, "good": {"type": "string"}}
	}`)

	// A boolean true anyOf member means any value and is kept as the empty
	// schema; false has no representable form and is dropped.
	requireConvertedJSON(t,
		`{"anyOf": [{"type": "string"}, true, false]}`,
		`{"anyOf": [{"type": "string"}, {}]}`)

	// items: false means "only the empty array"; tool.Schema cannot say that,
	// so the keyword is dropped rather than failing conversion.
	requireConvertedJSON(t, `{"type": "array", "items": false}`, `{"type": "array"}`)
}

func TestConvertMCPSchema_InvalidJSON(t *testing.T) {
	// Channel cannot marshal, expect fallback schema.
	schema := convertMCPSchemaToSchema(make(chan int))
	require.Equal(t, &tool.Schema{Type: "object"}, schema)
}

func TestConvertMCPSchema_RootPattern(t *testing.T) {
	mcpSchema := map[string]any{
		"type":    "string",
		"pattern": "^[a-z]+$",
	}

	schema := convertMCPSchemaToSchema(mcpSchema)
	require.Equal(t, "string", schema.Type)
	require.Equal(t, "^[a-z]+$", schema.Pattern)
}

func TestConvertMCPSchema_NestedObjects(t *testing.T) {
	// Test nested object mapping issue
	mcpSchema := map[string]any{
		"type":        "object",
		"description": "schema with nested objects",
		"required":    []any{"user", "config"},
		"properties": map[string]any{
			"user": map[string]any{
				"type":        "object",
				"description": "user information",
				"required":    []any{"name", "email"},
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "user name",
					},
					"email": map[string]any{
						"type":        "string",
						"description": "user email",
					},
					"profile": map[string]any{
						"type":        "object",
						"description": "user profile",
						"properties": map[string]any{
							"age": map[string]any{
								"type":        "integer",
								"description": "user age",
							},
							"address": map[string]any{
								"type":        "object",
								"description": "user address",
								"properties": map[string]any{
									"city": map[string]any{
										"type":        "string",
										"description": "city name",
									},
									"country": map[string]any{
										"type":        "string",
										"description": "country name",
									},
								},
							},
						},
					},
				},
			},
			"config": map[string]any{
				"type":        "object",
				"description": "configuration settings",
				"properties": map[string]any{
					"theme": map[string]any{
						"type":        "string",
						"description": "UI theme",
						"enum":        []any{"light", "dark"},
					},
					"notifications": map[string]any{
						"type":        "object",
						"description": "notification settings",
						"properties": map[string]any{
							"email": map[string]any{
								"type":        "boolean",
								"description": "email notifications enabled",
								"default":     true,
							},
							"push": map[string]any{
								"type":        "boolean",
								"description": "push notifications enabled",
								"default":     false,
							},
						},
					},
				},
			},
		},
	}

	schema := convertMCPSchemaToSchema(mcpSchema)

	// Verify top-level properties
	require.Equal(t, "object", schema.Type)
	require.Equal(t, "schema with nested objects", schema.Description)
	require.ElementsMatch(t, []string{"user", "config"}, schema.Required)

	// Verify user object
	userSchema := schema.Properties["user"]
	require.NotNil(t, userSchema)
	require.Equal(t, "object", userSchema.Type)
	require.Equal(t, "user information", userSchema.Description)

	// Verify nested properties are correctly parsed
	require.NotNil(t, userSchema.Properties, "nested object properties should be parsed")
	require.Len(t, userSchema.Properties, 3, "user object should have 3 properties")

	if userSchema.Properties != nil {
		nameSchema := userSchema.Properties["name"]
		require.NotNil(t, nameSchema, "user.name property should be parsed")
		require.Equal(t, "string", nameSchema.Type)
		require.Equal(t, "user name", nameSchema.Description)

		emailSchema := userSchema.Properties["email"]
		require.NotNil(t, emailSchema, "user.email property should be parsed")
		require.Equal(t, "string", emailSchema.Type)
		require.Equal(t, "user email", emailSchema.Description)

		// Verify deeply nested profile object
		profileSchema := userSchema.Properties["profile"]
		require.NotNil(t, profileSchema, "user.profile property should be parsed")
		require.Equal(t, "object", profileSchema.Type)
		require.Equal(t, "user profile", profileSchema.Description)

		if profileSchema.Properties != nil {
			ageSchema := profileSchema.Properties["age"]
			require.NotNil(t, ageSchema, "user.profile.age property should be parsed")
			require.Equal(t, "integer", ageSchema.Type)

			// Verify even deeper nested address object
			addressSchema := profileSchema.Properties["address"]
			require.NotNil(t, addressSchema, "user.profile.address property should be parsed")
			require.Equal(t, "object", addressSchema.Type)

			if addressSchema.Properties != nil {
				citySchema := addressSchema.Properties["city"]
				require.NotNil(t, citySchema, "user.profile.address.city property should be parsed")
				require.Equal(t, "string", citySchema.Type)
				require.Equal(t, "city name", citySchema.Description)
			}
		}
	}

	// Verify config object
	configSchema := schema.Properties["config"]
	require.NotNil(t, configSchema)
	require.Equal(t, "object", configSchema.Type)
	require.Equal(t, "configuration settings", configSchema.Description)

	if configSchema.Properties != nil {
		themeSchema := configSchema.Properties["theme"]
		require.NotNil(t, themeSchema, "config.theme property should be parsed")
		require.Equal(t, "string", themeSchema.Type)
		require.Equal(t, "UI theme", themeSchema.Description)
		require.ElementsMatch(t, []any{"light", "dark"}, themeSchema.Enum)

		// Verify nested notifications object
		notificationsSchema := configSchema.Properties["notifications"]
		require.NotNil(t, notificationsSchema, "config.notifications property should be parsed")
		require.Equal(t, "object", notificationsSchema.Type)

		if notificationsSchema.Properties != nil {
			emailNotifSchema := notificationsSchema.Properties["email"]
			require.NotNil(t, emailNotifSchema, "config.notifications.email property should be parsed")
			require.Equal(t, "boolean", emailNotifSchema.Type)
			require.Equal(t, true, emailNotifSchema.Default)

			pushNotifSchema := notificationsSchema.Properties["push"]
			require.NotNil(t, pushNotifSchema, "config.notifications.push property should be parsed")
			require.Equal(t, "boolean", pushNotifSchema.Type)
			require.Equal(t, false, pushNotifSchema.Default)
		}
	}
}

func TestConvertMCPSchema_ArrayWithNestedObjects(t *testing.T) {
	// Test array with nested objects mapping
	mcpSchema := map[string]any{
		"type":        "object",
		"description": "schema with array of nested objects",
		"properties": map[string]any{
			"users": map[string]any{
				"type":        "array",
				"description": "list of users",
				"items": map[string]any{
					"type":        "object",
					"description": "user object",
					"properties": map[string]any{
						"id": map[string]any{
							"type":        "integer",
							"description": "user id",
						},
						"name": map[string]any{
							"type":        "string",
							"description": "user name",
						},
					},
					"required": []any{"id", "name"},
				},
			},
		},
	}

	schema := convertMCPSchemaToSchema(mcpSchema)

	// Verify top-level schema
	require.Equal(t, "object", schema.Type)
	require.NotNil(t, schema.Properties)

	// Verify users array
	usersSchema := schema.Properties["users"]
	require.NotNil(t, usersSchema)
	require.Equal(t, "array", usersSchema.Type)
	require.Equal(t, "list of users", usersSchema.Description)

	// Verify array items nested object
	require.NotNil(t, usersSchema.Items, "array items should be parsed")
	require.Equal(t, "object", usersSchema.Items.Type)
	require.Equal(t, "user object", usersSchema.Items.Description)

	// Verify array item object properties
	require.NotNil(t, usersSchema.Items.Properties, "array item object properties should be parsed")
	require.Len(t, usersSchema.Items.Properties, 2, "array item object should have 2 properties")

	idSchema := usersSchema.Items.Properties["id"]
	require.NotNil(t, idSchema)
	require.Equal(t, "integer", idSchema.Type)
	require.Equal(t, "user id", idSchema.Description)

	nameSchema := usersSchema.Items.Properties["name"]
	require.NotNil(t, nameSchema)
	require.Equal(t, "string", nameSchema.Type)
	require.Equal(t, "user name", nameSchema.Description)

	// Verify required fields
	require.ElementsMatch(t, []string{"id", "name"}, usersSchema.Items.Required)
}

func TestNewMCPTool_WithOutputSchema(t *testing.T) {
	// Test OutputSchema conversion using the same approach as existing schema tests
	outputSchema := map[string]any{
		"type":        "object",
		"description": "Output schema for test tool",
		"required":    []any{"result", "success"},
		"properties": map[string]any{
			"result": map[string]any{
				"type":        "string",
				"description": "Operation result",
			},
			"success": map[string]any{
				"type":        "boolean",
				"description": "Success flag",
			},
		},
	}

	// Test the schema conversion function directly
	convertedSchema := convertMCPSchemaToSchema(outputSchema)

	// Verify the converted schema
	require.NotNil(t, convertedSchema)
	require.Equal(t, "object", convertedSchema.Type)
	require.Equal(t, "Output schema for test tool", convertedSchema.Description)
	require.Contains(t, convertedSchema.Properties, "result")
	require.Contains(t, convertedSchema.Properties, "success")
	require.Equal(t, "string", convertedSchema.Properties["result"].Type)
	require.Equal(t, "Operation result", convertedSchema.Properties["result"].Description)
	require.Equal(t, "boolean", convertedSchema.Properties["success"].Type)
	require.Equal(t, "Success flag", convertedSchema.Properties["success"].Description)
	require.ElementsMatch(t, []string{"result", "success"}, convertedSchema.Required)
}

func TestConvertMCPSchema_RefAndDefs(t *testing.T) {
	mcpSchema := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"Address": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"street": map[string]any{"type": "string"},
					"city":   map[string]any{"type": "string"},
				},
				"required": []any{"street", "city"},
			},
		},
		"properties": map[string]any{
			"home_address": map[string]any{
				"$ref": "#/$defs/Address",
			},
			"work_address": map[string]any{
				"$ref": "#/$defs/Address",
			},
			"name": map[string]any{
				"type": "string",
			},
		},
		"required": []any{"name"},
	}

	schema := convertMCPSchemaToSchema(mcpSchema)

	require.Equal(t, "object", schema.Type)
	require.ElementsMatch(t, []string{"name"}, schema.Required)

	// Verify $defs are preserved.
	require.NotNil(t, schema.Defs)
	require.Contains(t, schema.Defs, "Address")
	addrDef := schema.Defs["Address"]
	require.Equal(t, "object", addrDef.Type)
	require.Contains(t, addrDef.Properties, "street")
	require.Contains(t, addrDef.Properties, "city")
	require.ElementsMatch(t, []string{"street", "city"}, addrDef.Required)

	// Verify $ref in properties are preserved.
	require.NotNil(t, schema.Properties["home_address"])
	require.Equal(t, "#/$defs/Address", schema.Properties["home_address"].Ref)
	require.NotNil(t, schema.Properties["work_address"])
	require.Equal(t, "#/$defs/Address", schema.Properties["work_address"].Ref)

	// Verify non-ref property still works.
	require.Equal(t, "string", schema.Properties["name"].Type)
}

func TestConvertMCPSchema_TopLevelRef(t *testing.T) {
	mcpSchema := map[string]any{
		"$ref": "#/$defs/MyType",
	}

	schema := convertMCPSchemaToSchema(mcpSchema)
	require.Equal(t, "#/$defs/MyType", schema.Ref)
}

func TestConvertDefs_InvalidEntriesIgnored(t *testing.T) {
	mcpSchema := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"Address": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"street": map[string]any{"type": "string"},
					"city":   map[string]any{"type": "string"},
				},
				"required": []any{"street", "city"},
			},
			"Invalid": "not an object",
		},
	}

	schema := convertMCPSchemaToSchema(mcpSchema)

	require.NotNil(t, schema.Defs)
	require.Contains(t, schema.Defs, "Address")
	require.NotContains(t, schema.Defs, "Invalid")
	require.Equal(t, "object", schema.Defs["Address"].Type)
}
