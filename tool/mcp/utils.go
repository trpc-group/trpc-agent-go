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

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// convertMCPSchemaToSchema converts MCP's JSON schema to our Schema format.
func convertMCPSchemaToSchema(mcpSchema any) *tool.Schema {
	schemaBytes, err := schemaJSONBytes(mcpSchema)
	if err != nil {
		return &tool.Schema{
			Type: "object",
		}
	}

	var schemaMap map[string]any
	decoder := json.NewDecoder(bytes.NewReader(schemaBytes))
	decoder.UseNumber()
	if err := decoder.Decode(&schemaMap); err != nil {
		return &tool.Schema{
			Type: "object",
		}
	}

	schema := &tool.Schema{}
	applyJSONSchemaType(schema, schemaMap["type"])
	if descVal, ok := schemaMap["description"].(string); ok {
		schema.Description = descVal
	}
	if patternVal, ok := schemaMap["pattern"].(string); ok {
		schema.Pattern = patternVal
	}
	schema.Minimum = schemaNumber(schemaMap, "minimum")
	schema.Maximum = schemaNumber(schemaMap, "maximum")
	schema.ExclusiveMinimum = schemaNumber(schemaMap, "exclusiveMinimum")
	schema.ExclusiveMaximum = schemaNumber(schemaMap, "exclusiveMaximum")
	if propsVal, ok := schemaMap["properties"].(map[string]any); ok {
		schema.Properties = convertProperties(propsVal)
	}
	if reqVal, ok := schemaMap["required"].([]any); ok {
		required := make([]string, len(reqVal))
		for i, req := range reqVal {
			if reqStr, ok := req.(string); ok {
				required[i] = reqStr
			}
		}
		schema.Required = required
	}
	if refVal, ok := schemaMap["$ref"].(string); ok {
		schema.Ref = refVal
	}
	if defsVal, ok := schemaMap["$defs"].(map[string]any); ok {
		schema.Defs = convertDefs(defsVal)
	}

	return schema
}

// applyJSONSchemaType copies a JSON Schema type keyword onto schema.
// A string is stored in Type. A type array becomes one anyOf branch per
// string member, preserving order and null alternatives. Non-string array
// members and other representations of type are ignored.
func applyJSONSchemaType(schema *tool.Schema, typeValue any) {
	switch typed := typeValue.(type) {
	case string:
		schema.Type = typed
	case []any:
		for _, value := range typed {
			name, ok := value.(string)
			if !ok {
				continue
			}
			schema.AnyOf = append(schema.AnyOf, &tool.Schema{Type: name})
		}
	}
}

// convertDefs converts JSON Schema $defs definitions from map[string]any to map[string]*Schema.
func convertDefs(defs map[string]any) map[string]*tool.Schema {
	result := make(map[string]*tool.Schema, len(defs))
	for name, def := range defs {
		if defMap, ok := def.(map[string]any); ok {
			result[name] = convertMCPSchemaToSchema(defMap)
		}
	}
	return result
}

// convertProperties converts property definitions from map[string]any to map[string]*Schema.
func convertProperties(props map[string]any) map[string]*tool.Schema {
	if props == nil {
		return nil
	}

	result := make(map[string]*tool.Schema)
	for name, prop := range props {
		if propMap, ok := prop.(map[string]any); ok {
			propSchema := &tool.Schema{}
			applyJSONSchemaType(propSchema, propMap["type"])
			if descVal, ok := propMap["description"].(string); ok {
				propSchema.Description = descVal
			}
			if patternVal, ok := propMap["pattern"].(string); ok {
				propSchema.Pattern = patternVal
			}
			propSchema.Minimum = schemaNumber(propMap, "minimum")
			propSchema.Maximum = schemaNumber(propMap, "maximum")
			propSchema.ExclusiveMinimum = schemaNumber(propMap, "exclusiveMinimum")
			propSchema.ExclusiveMaximum = schemaNumber(propMap, "exclusiveMaximum")
			if defaultVal, exists := propMap["default"]; exists {
				propSchema.Default = legacyJSONValue(defaultVal)
			}
			if enumVal, exists := propMap["enum"]; exists {
				if enumArr, ok := enumVal.([]any); ok {
					propSchema.Enum = legacyJSONValues(enumArr)
				}
			}
			// Recursively process nested properties.
			if nestedPropsVal, ok := propMap["properties"].(map[string]any); ok {
				propSchema.Properties = convertProperties(nestedPropsVal)
			}
			// Handle required field.
			if reqVal, ok := propMap["required"].([]any); ok {
				required := make([]string, len(reqVal))
				for i, req := range reqVal {
					if reqStr, ok := req.(string); ok {
						required[i] = reqStr
					}
				}
				propSchema.Required = required
			}
			// Handle items field (for array types).
			if itemsVal, exists := propMap["items"]; exists {
				if itemsMap, ok := itemsVal.(map[string]any); ok {
					propSchema.Items = convertMCPSchemaToSchema(itemsMap)
				}
			}
			// Handle additionalProperties field.
			if additionalPropsVal, exists := propMap["additionalProperties"]; exists {
				propSchema.AdditionalProperties = legacyJSONValue(additionalPropsVal)
			}
			if refVal, ok := propMap["$ref"].(string); ok {
				propSchema.Ref = refVal
			}
			if defsVal, ok := propMap["$defs"].(map[string]any); ok {
				propSchema.Defs = convertDefs(defsVal)
			}
			result[name] = propSchema
		}
	}
	return result
}

// schemaJSONBytes returns the JSON encoding of mcpSchema.
// json.RawMessage is returned as-is so MCP RawInputSchema/RawOutputSchema
// keep exact number tokens without a re-marshal through float64.
func schemaJSONBytes(mcpSchema any) ([]byte, error) {
	if raw, ok := mcpSchema.(json.RawMessage); ok {
		return raw, nil
	}
	return json.Marshal(mcpSchema)
}

// schemaNumber converts a generic numeric JSON Schema keyword to json.Number.
// The surrounding MCP schema is decoded into map[string]any, so a JSON round
// trip avoids lossy type assertions while preserving integer and decimal forms.
func schemaNumber(schema map[string]any, keyword string) json.Number {
	value, ok := schema[keyword]
	if !ok {
		return ""
	}
	return anyToSchemaNumber(value)
}

// anyToSchemaNumber converts a decoded JSON value to json.Number.
// Non-numeric values, including quoted strings and Draft-4 boolean exclusive
// bounds, become empty.
func anyToSchemaNumber(value any) json.Number {
	if _, ok := value.(string); ok {
		return ""
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	var number json.Number
	if err := json.Unmarshal(encoded, &number); err != nil {
		return ""
	}
	return number
}

// legacyJSONValue restores pre-UseNumber map semantics for public any fields.
// Numeric values that UseNumber decoded as json.Number become float64 so
// Default, Enum, and AdditionalProperties keep their historical dynamic types.
func legacyJSONValue(value any) any {
	switch typed := value.(type) {
	case json.Number:
		f, err := typed.Float64()
		if err != nil {
			return typed
		}
		return f
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, nested := range typed {
			out[key] = legacyJSONValue(nested)
		}
		return out
	case []any:
		return legacyJSONValues(typed)
	default:
		return value
	}
}

// legacyJSONValues restores pre-UseNumber slice semantics for enum values.
func legacyJSONValues(values []any) []any {
	if values == nil {
		return nil
	}
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = legacyJSONValue(value)
	}
	return out
}
