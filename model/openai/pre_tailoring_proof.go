//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

	openai "github.com/openai/openai-go"
	openaiopt "github.com/openai/openai-go/option"
	imodelrequest "trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func (m *Model) preTailoringRejection(ctx context.Context, req *model.Request, changed bool) string {
	if !imodelrequest.HasPreTailoringSummary(ctx) {
		return preTailoringNotRequested
	}
	if overridesChatMessages(m.extraFields) || overridesChatMessages(req.ExtraFields) {
		return imodelrequest.PreTailoringMessagesOverridden
	}
	// Opaque callbacks could conditionally rewrite only the missing old
	// messages, which a survivor comparison cannot see.
	if m.hasCustomChatTransport || m.chatRequestCallback != nil || m.chatRequestJSONCallback != nil {
		return imodelrequest.PreTailoringTransportUnconfirmed
	}
	if changed || !imodelrequest.MatchesPreTailoringSummary(ctx, req) {
		return imodelrequest.PreTailoringMessagesMismatch
	}
	return ""
}

// This private sentinel never enters diagnostics.
const preTailoringNotRequested = "not_requested"

func overridesChatMessages(extra map[string]any) bool {
	for path := range extra {
		path = strings.TrimPrefix(path, ":")
		if path == "messages" || strings.HasPrefix(path, "messages.") {
			return true
		}
	}
	return false
}

// chatTailoringProof delays positive evidence until the last SDK middleware
// sees the actual request, after all SDK JSON options and user middleware.
type chatTailoringProof struct {
	ctx    context.Context
	record *imodelrequest.TokenTailoringRecord
	once   sync.Once
}

func newChatTailoringProof(ctx context.Context) *chatTailoringProof {
	if !imodelrequest.HasPreTailoringSummary(ctx) {
		return nil
	}
	return &chatTailoringProof{ctx: ctx}
}

func (p *chatTailoringProof) finish(rejection string) {
	if p == nil || p.record == nil {
		return
	}
	p.once.Do(func() {
		record := *p.record
		record.PureBudgetCrop = rejection == ""
		record.PreTailoringRejection = rejection
		imodelrequest.RecordTokenTailoring(p.ctx, record)
	})
}

func (p *chatTailoringProof) checkOutbound(params *openai.ChatCompletionNewParams, opts []openaiopt.RequestOption) []openaiopt.RequestOption {
	if p == nil || p.record == nil {
		return opts
	}
	raw, err := json.Marshal(params.Messages)
	if err != nil {
		p.finish(imodelrequest.PreTailoringTransportUnconfirmed)
		return opts
	}
	expected, ok := decodeProofJSON(raw)
	if !ok {
		p.finish(imodelrequest.PreTailoringTransportUnconfirmed)
		return opts
	}
	expectedModel := string(params.Model)
	return append(opts, openaiopt.WithMiddleware(func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
		if rejection := compareActualChatMessages(req, expectedModel, expected); rejection != "" {
			p.finish(rejection)
		}
		response, err := next(req)
		if err == nil && response != nil && response.StatusCode >= 200 && response.StatusCode < 300 {
			p.finish("")
		}
		return response, err
	}))
}

func compareActualChatMessages(req *http.Request, expectedModel string, expected any) string {
	// Read the actual Body, not a GetBody closure that may describe stale
	// bytes after earlier middleware. Restore the exact consumed prefix
	// before handing it to transport, even when verification is unavailable.
	const maxProofBytes = 4 << 20
	if req.Method != http.MethodPost || req.Body == nil {
		return imodelrequest.PreTailoringTransportUnconfirmed
	}
	original := req.Body
	prefix, err := io.ReadAll(io.LimitReader(original, maxProofBytes+1))
	var remainder io.Reader = original
	if err != nil {
		// Surface the same read failure to the HTTP transport.
		remainder = proofReadError{err}
	}
	req.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(prefix), remainder), original}
	if err != nil || len(prefix) > maxProofBytes || !utf8.Valid(prefix) {
		return imodelrequest.PreTailoringTransportUnconfirmed
	}
	actual, ok := decodeProofJSON(prefix)
	if !ok {
		return imodelrequest.PreTailoringTransportUnconfirmed
	}
	root, ok := actual.(map[string]any)
	if !ok {
		return imodelrequest.PreTailoringTransportUnconfirmed
	}
	if root["model"] != expectedModel || !reflect.DeepEqual(root["messages"], expected) {
		return imodelrequest.PreTailoringMessagesMismatch
	}
	return ""
}

type proofReadError struct{ err error }

func (r proofReadError) Read([]byte) (int, error) { return 0, r.err }

func decodeProofJSON(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	result, ok := proofJSONValue(dec, 0)
	if !ok {
		return nil, false
	}
	_, err := dec.Token()
	return result, err == io.EOF
}

// The SDK's normal JSON has no duplicate fields. Treat ambiguous duplicate
// keys as unverifiable rather than taking whichever key Go's map keeps.
func proofJSONValue(dec *json.Decoder, depth int) (any, bool) {
	const maxProofDepth = 80
	tok, err := dec.Token()
	if err != nil || depth > maxProofDepth {
		return nil, false
	}
	switch tok {
	case json.Delim('{'):
		result := map[string]any{}
		for dec.More() {
			entry, err := dec.Token()
			key, ok := entry.(string)
			if err != nil || !ok {
				return nil, false
			}
			if _, duplicate := result[key]; duplicate {
				return nil, false
			}
			value, ok := proofJSONValue(dec, depth+1)
			if !ok {
				return nil, false
			}
			result[key] = value
		}
		end, err := dec.Token()
		return result, err == nil && end == json.Delim('}')
	case json.Delim('['):
		result := []any{}
		for dec.More() {
			value, ok := proofJSONValue(dec, depth+1)
			if !ok {
				return nil, false
			}
			result = append(result, value)
		}
		end, err := dec.Token()
		return result, err == nil && end == json.Delim(']')
	default:
		return tok, true
	}
}
