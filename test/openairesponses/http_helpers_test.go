//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openairesponses_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const responsesProviderProtocol = "openai.responses"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func collect(t *testing.T, ch <-chan *model.Response) []*model.Response {
	t.Helper()
	var out []*model.Response
	for resp := range ch {
		out = append(out, resp)
	}
	return out
}

func mustReadJSONBody(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	defer r.Body.Close()
	var body map[string]json.RawMessage
	require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
	return body
}

func writeSSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for _, event := range events {
		_, _ = io.WriteString(w, "data: "+event+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// completedStream emits a normal stream for fixtures that also serve the
// same response without streaming. Use writeSSE for custom event sequences.
func completedStream(response []byte) ([]byte, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, response); err != nil {
		return nil, err
	}
	var resp struct{ Output []json.RawMessage }
	if err := json.Unmarshal(compact.Bytes(), &resp); err != nil {
		return nil, err
	}
	var stream bytes.Buffer
	for i, item := range resp.Output {
		fmt.Fprintf(&stream, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, item)
	}
	fmt.Fprintf(&stream, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", compact.Bytes())
	return stream.Bytes(), nil
}

func writeCompletedStream(w http.ResponseWriter, response string) {
	body, err := completedStream([]byte(response))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write(body)
}

func requireTerminalError(t *testing.T, got []*model.Response) *model.ResponseError {
	t.Helper()
	require.NotEmpty(t, got)
	for _, resp := range got {
		for _, choice := range resp.Choices {
			require.Nil(t, choice.Message.ProviderData, "a failed response must not publish native output")
			require.Empty(t, choice.Message.ToolCalls)
		}
	}
	final := got[len(got)-1]
	require.True(t, final.Done)
	require.NotNil(t, final.Error)
	require.Equal(t, model.ObjectTypeError, final.Object)
	return final.Error
}
