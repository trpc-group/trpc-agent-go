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
	"encoding/json"
	"math/big"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// convertMCPSchemaToSchema converts MCP's JSON schema to our Schema format.
// tool.NormalizeSchema first rewrites the decoded schema into the keyword
// subset tool.Schema can hold, so every keyword the type has a field for
// survives at every nesting level: properties, items, $defs,
// additionalProperties and the root all get the same treatment, oneOf becomes
// anyOf, const becomes a one-value enum, tuple items become a single items
// choice, and allOf members merge. Keywords whose value has the wrong JSON
// shape are dropped rather than failing the whole schema. The source schema
// is never mutated.
func convertMCPSchemaToSchema(mcpSchema any) *tool.Schema {
	schemaBytes, err := json.Marshal(mcpSchema)
	if err != nil {
		return &tool.Schema{
			Type: "object",
		}
	}

	mapDecoder := json.NewDecoder(bytes.NewReader(schemaBytes))
	mapDecoder.UseNumber()
	var schemaMap map[string]any
	if err := mapDecoder.Decode(&schemaMap); err != nil {
		return &tool.Schema{
			Type: "object",
		}
	}

	normalized, _ := tool.NormalizeSchema(schemaMap)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return &tool.Schema{
			Type: "object",
		}
	}
	schemaDecoder := json.NewDecoder(bytes.NewReader(encoded))
	schemaDecoder.UseNumber()
	schema := &tool.Schema{}
	if err := schemaDecoder.Decode(schema); err != nil {
		return &tool.Schema{
			Type: "object",
		}
	}
	normalizeConvertedSchemaNumbers(schema)
	return schema
}

// normalizeConvertedSchemaNumbers converts json.Number values in untyped
// Schema fields (Default, Enum, AdditionalProperties) back to float64 when
// float64 preserves the exact mathematical value, while keeping json.Number
// for values (such as integers above 2^53) that float64 would round.
func normalizeConvertedSchemaNumbers(s *tool.Schema) {
	if s == nil {
		return
	}
	s.Default = coerceLosslessFloat64(s.Default)
	s.AdditionalProperties = coerceLosslessFloat64(s.AdditionalProperties)
	for i := range s.Enum {
		s.Enum[i] = coerceLosslessFloat64(s.Enum[i])
	}
	for _, prop := range s.Properties {
		normalizeConvertedSchemaNumbers(prop)
	}
	normalizeConvertedSchemaNumbers(s.Items)
	for _, branch := range s.AnyOf {
		normalizeConvertedSchemaNumbers(branch)
	}
	for _, def := range s.Defs {
		normalizeConvertedSchemaNumbers(def)
	}
}

func coerceLosslessFloat64(val any) any {
	switch v := val.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return v
		}
		orig, okOrig := new(big.Rat).SetString(v.String())
		encoded, marshalErr := json.Marshal(f)
		round, okRound := new(big.Rat).SetString(string(encoded))
		if marshalErr == nil && okOrig && okRound && orig.Cmp(round) == 0 {
			return f
		}
		return v
	case []any:
		for i := range v {
			v[i] = coerceLosslessFloat64(v[i])
		}
		return v
	case map[string]any:
		for k, elem := range v {
			v[k] = coerceLosslessFloat64(elem)
		}
		return v
	default:
		return val
	}
}
