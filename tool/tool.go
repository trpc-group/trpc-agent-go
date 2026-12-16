//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package tool provides tool interfaces and implementations for the agent system.
package tool

import (
	"bytes"
	"context"
	"encoding/json"
)

// Tool defines the interface for tools that can be used by agents.
// It provides a common contract for all tool implementations.
type Tool interface {
	// Declaration returns the metadata describing the tool.
	Declaration() *Declaration
}

// CallableTool defines the interface for tools that support calling operations.
type CallableTool interface {
	// Call calls the tool with the provided context and arguments.
	// Returns the result of execution or an error if the operation fails.
	Call(ctx context.Context, jsonArgs []byte) (any, error)

	Tool
}

// StreamableTool defines the interface for tools that support streaming operations.
// This interface extends the basic CallableTool interface to provide streaming capabilities,
// allowing tools to return data progressively rather than all at once.
type StreamableTool interface {
	// StreamableCall initiates a call to the tool that supports streaming.
	// It takes a context for cancellation and timeout control, and JSON-encoded
	// arguments for the tool. Returns a StreamReader for consuming the streaming
	// results or an error if the call fails to initialize.
	StreamableCall(ctx context.Context, jsonArgs []byte) (*StreamReader, error)
	Tool
}

// Declaration describes the metadata of a tool, such as its name, description, and expected arguments.
type Declaration struct {
	// Name is the unique identifier of the tool
	Name string `json:"name"`

	// Description explains the tool's purpose and functionality
	Description string `json:"description"`

	// InputSchema defines the expected input for the tool in JSON schema format.
	InputSchema *Schema `json:"inputSchema"`

	// OutputSchema defines the expected output for the tool in JSON schema format.
	OutputSchema *Schema `json:"outputSchema,omitempty"`
}

// Schema represents the structure of JSON Schema used for defining arguments and responses.
// It follows the JSON Schema standard, supporting various types, properties, and validation rules.
// This structure is typically used to define the expected format of arguments for tools or functions
// and to validate that incoming data conforms to the expected structure.
type Schema struct {
	//  Type Specifies the data type (e.g., "object", "array", "string", "number")
	Type        string `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	// AnyOf requires a value to match at least one branch. Other fields on
	// this schema still apply; leave Type empty to allow different types.
	// A nil or empty slice omits the anyOf constraint.
	AnyOf []*Schema `json:"anyOf,omitempty"`
	// Pattern restricts string values to a regular expression.
	Pattern string `json:"pattern,omitempty"`
	// Minimum and Maximum are inclusive numeric bounds. json.Number preserves
	// the exact JSON representation without forcing constraints through float64.
	Minimum json.Number `json:"minimum,omitempty"`
	Maximum json.Number `json:"maximum,omitempty"`
	// ExclusiveMinimum and ExclusiveMaximum are the independent numeric bounds
	// defined by JSON Schema draft 6 and later, including 2020-12.
	ExclusiveMinimum json.Number `json:"exclusiveMinimum,omitempty"`
	ExclusiveMaximum json.Number `json:"exclusiveMaximum,omitempty"`
	Required         []string    `json:"required,omitempty"`
	// Properties of the arguments, each with its own schema
	Properties map[string]*Schema `json:"properties,omitempty"`
	// For array types, defines the schema of items in the array
	Items *Schema `json:"items,omitempty"`
	// AdditionalProperties: Controls whether properties not defined in Properties are allowed
	AdditionalProperties any `json:"additionalProperties,omitempty"`
	// Default value for the parameter
	Default any `json:"default,omitempty"`
	// Enum contains the list of allowed values for the parameter
	Enum []any `json:"enum,omitempty"`
	// Ref is used for JSON Schema references to avoid infinite recursion
	Ref string `json:"$ref,omitempty"`
	// Defs contains reusable schema definitions
	Defs map[string]*Schema `json:"$defs,omitempty"`
}

// UnmarshalJSON decodes a Schema while tolerating Draft-4 boolean exclusive
// bounds. Numeric exclusiveMinimum/exclusiveMaximum become json.Number;
// boolean, quoted string, or other non-numeric forms are ignored instead of
// failing the whole schema, matching the MCP conversion path.
func (s *Schema) UnmarshalJSON(data []byte) error {
	type schemaAlias Schema
	aux := &struct {
		*schemaAlias
		Minimum          json.RawMessage `json:"minimum"`
		Maximum          json.RawMessage `json:"maximum"`
		ExclusiveMinimum json.RawMessage `json:"exclusiveMinimum"`
		ExclusiveMaximum json.RawMessage `json:"exclusiveMaximum"`
	}{
		schemaAlias: (*schemaAlias)(s),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	s.Minimum = decodeSchemaNumber(aux.Minimum)
	s.Maximum = decodeSchemaNumber(aux.Maximum)
	s.ExclusiveMinimum = decodeSchemaNumber(aux.ExclusiveMinimum)
	s.ExclusiveMaximum = decodeSchemaNumber(aux.ExclusiveMaximum)
	return nil
}

// decodeSchemaNumber converts a raw JSON token to json.Number.
// Non-numeric tokens, including quoted strings and Draft-4 boolean exclusive
// bounds, become empty.
func decodeSchemaNumber(raw json.RawMessage) json.Number {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '"' {
		return ""
	}
	var number json.Number
	if err := json.Unmarshal(trimmed, &number); err != nil {
		return ""
	}
	return number
}
