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
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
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
	schemaBytes, err := rawMCPSchemaBytes(mcpSchema)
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

func rawMCPSchemaBytes(mcpSchema any) ([]byte, error) {
	switch raw := mcpSchema.(type) {
	case json.RawMessage:
		return raw, nil
	case []byte:
		return raw, nil
	default:
		return json.Marshal(mcpSchema)
	}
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
		encoded, marshalErr := json.Marshal(f)
		if marshalErr == nil && sameDecimalValue(v.String(), string(encoded)) {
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

type canonicalDecimal struct {
	sign     int
	mantissa string
	scale    int
}

func sameDecimalValue(a, b string) bool {
	da, okA := parseCanonicalDecimal(a)
	db, okB := parseCanonicalDecimal(b)
	return okA && okB && da == db
}

func parseCanonicalDecimal(token string) (canonicalDecimal, bool) {
	s := strings.TrimSpace(token)
	if s == "" {
		return canonicalDecimal{}, false
	}
	sign := 1
	if s[0] == '-' {
		sign = -1
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	exp := 0
	if eIdx := strings.IndexAny(s, "eE"); eIdx >= 0 {
		parsedExp, err := strconv.Atoi(s[eIdx+1:])
		if err != nil || parsedExp < -308 || parsedExp > 308 {
			return canonicalDecimal{}, false
		}
		exp = parsedExp
		s = s[:eIdx]
	}
	dot := strings.IndexByte(s, '.')
	intPart, fracPart := s, ""
	if dot >= 0 {
		intPart = s[:dot]
		fracPart = s[dot+1:]
		if (intPart == "" && fracPart == "") || strings.IndexByte(fracPart, '.') >= 0 {
			return canonicalDecimal{}, false
		}
	}
	digits := intPart + fracPart
	if digits == "" {
		return canonicalDecimal{}, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return canonicalDecimal{}, false
		}
	}
	stripped := strings.TrimLeft(digits, "0")
	if stripped == "" {
		return canonicalDecimal{sign: 0}, true
	}
	trimmed := strings.TrimRight(stripped, "0")
	scale := exp - len(fracPart) + (len(stripped) - len(trimmed))
	return canonicalDecimal{sign: sign, mantissa: trimmed, scale: scale}, true
}

type rawToolSchemas struct {
	input  json.RawMessage
	output json.RawMessage
}

type rawToolSchemaCaptureKey struct{}

// rawToolSchemaCapture records exact JSON wire bytes of inputSchema and
// outputSchema from MCP tools/list HTTP responses before the MCP SDK decodes
// numbers into float64.
type rawToolSchemaCapture struct {
	mu     sync.Mutex
	byName map[string][]rawToolSchemas
}

func withRawToolSchemaCapture(ctx context.Context) (context.Context, *rawToolSchemaCapture) {
	c := &rawToolSchemaCapture{byName: map[string][]rawToolSchemas{}}
	return context.WithValue(ctx, rawToolSchemaCaptureKey{}, c), c
}

func (c *rawToolSchemaCapture) recordHTTPPayload(body []byte) {
	if c.recordJSONEnvelope(body) {
		return
	}
	for _, line := range bytes.Split(body, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if after, ok := bytes.CutPrefix(trimmed, []byte("data:")); ok {
			c.recordJSONEnvelope(bytes.TrimSpace(after))
		}
	}
}

func (c *rawToolSchemaCapture) recordJSONEnvelope(payload []byte) bool {
	var env struct {
		Result struct {
			Tools []struct {
				Name         string          `json:"name"`
				InputSchema  json.RawMessage `json:"inputSchema"`
				OutputSchema json.RawMessage `json:"outputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(payload, &env); err != nil || len(env.Result.Tools) == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range env.Result.Tools {
		if t.Name == "" {
			continue
		}
		c.byName[t.Name] = append(c.byName[t.Name], rawToolSchemas{
			input:  append(json.RawMessage(nil), t.InputSchema...),
			output: append(json.RawMessage(nil), t.OutputSchema...),
		})
	}
	return true
}

func (c *rawToolSchemaCapture) applyToTools(tools []mcp.Tool) {
	if c == nil || len(tools) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	offsets := map[string]int{}
	for i := range tools {
		name := tools[i].Name
		entries := c.byName[name]
		idx := offsets[name]
		if idx >= len(entries) {
			continue
		}
		offsets[name] = idx + 1
		if len(entries[idx].input) > 0 {
			tools[i].RawInputSchema = entries[idx].input
		}
		if len(entries[idx].output) > 0 {
			tools[i].RawOutputSchema = entries[idx].output
		}
	}
}

type schemaPreservingHTTPReqHandler struct{}

func (h *schemaPreservingHTTPReqHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := mcp.NewHTTPReqHandler("").Handle(ctx, client, req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	capture, _ := ctx.Value(rawToolSchemaCaptureKey{}).(*rawToolSchemaCapture)
	if capture == nil {
		return resp, nil
	}
	bodyBytes, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	if readErr != nil {
		return resp, fmt.Errorf("reading MCP tools/list response: %w", readErr)
	}
	capture.recordHTTPPayload(bodyBytes)
	return resp, nil
}
