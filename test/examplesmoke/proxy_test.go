//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package examplesmoke

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedMessage struct {
	Role       string             `json:"role"`
	Content    string             `json:"content"`
	ToolCallID string             `json:"tool_call_id,omitempty"`
	ToolCalls  []recordedToolCall `json:"tool_calls,omitempty"`
}

type recordedToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type recordedExchange struct {
	Seq                int
	Kind               string // "chat", "responses", "embeddings", "other"
	Path               string
	StartedAt          time.Time
	StatusCode         int
	Err                string
	Stream             bool
	RequestModel       string // model sent by the example before any proxy rewrite
	ForwardedModel     string // model actually forwarded to upstream
	Messages           []recordedMessage
	ToolNames          []string
	ResponseFormatType string
	SchemaRaw          json.RawMessage
	HasSchema          bool
	EmbeddingCount     int
	AssistantText      string
	ToolCalls          []recordedToolCall
	FinishReason       string
	Duration           time.Duration
	RawReq             []byte // original request bytes from the example
	ForwardedReq       []byte // request bytes forwarded to upstream (differs on embedding model rewrite)
	RawResp            []byte
}

// HasJSONSchemaFields reports whether the recorded json_schema response format
// defines all requested top-level property names.
func (ex recordedExchange) HasJSONSchemaFields(fields ...string) bool {
	if !ex.HasSchema || len(ex.SchemaRaw) == 0 {
		return false
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(ex.SchemaRaw, &schema) != nil || len(schema.Properties) == 0 {
		return false
	}
	for _, field := range fields {
		if _, ok := schema.Properties[field]; !ok {
			return false
		}
	}
	return true
}

// recordingProxy is a transparent dual-upstream HTTP reverse proxy that routes
// /embeddings to the embedding upstream (rewriting model when needed) and all
// other OpenAI-compatible traffic to the chat upstream, while recording every
// request and response (including streaming SSE) in memory for test assertions.
type recordingProxy struct {
	srv        *httptest.Server
	chatBase   string
	chatKey    string
	embedBase  string
	embedKey   string
	embedModel string

	mu                sync.Mutex
	inFlight          sync.WaitGroup
	exchanges         []recordedExchange
	nextSeq           int
	notify            chan struct{}
	activeChat        int
	maxConcurrentChat int
	holdMinConcurrent int
	holdMaxWait       time.Duration
	holdUsed          bool
	concNotify        chan struct{}
}

func startRecordingProxy(t *testing.T, chatCfg, embCfg map[string]string) *recordingProxy {
	t.Helper()
	chatBase := chatCfg["OPENAI_BASE_URL"]
	if chatBase == "" {
		chatBase = "https://api.openai.com/v1"
	}
	embBase := embCfg["OPENAI_BASE_URL"]
	if embBase == "" {
		embBase = chatBase
	}
	embedModel := strings.TrimSpace(embCfg["EMBEDDING_MODEL_NAME"])
	if embedModel == "" {
		embedModel = "text-embedding-3-small"
	}

	p := &recordingProxy{
		chatBase:   chatBase,
		chatKey:    chatCfg["OPENAI_API_KEY"],
		embedBase:  embBase,
		embedKey:   embCfg["OPENAI_API_KEY"],
		embedModel: embedModel,
		notify:     make(chan struct{}),
		concNotify: make(chan struct{}),
	}
	client := &http.Client{Timeout: 3 * time.Minute}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.handle(client, w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *recordingProxy) URL() string {
	if p == nil || p.srv == nil {
		return ""
	}
	return p.srv.URL
}

// HoldFirstChatUntilConcurrent pauses forwarding the first arriving chat
// request until at least minConcurrent chat requests are concurrently in flight
// (or maxWait elapses). All requests still forward unmodified to the real
// upstream; this deterministically exposes parallel fan-out vs serial fallback.
func (p *recordingProxy) HoldFirstChatUntilConcurrent(minConcurrent int, maxWait time.Duration) {
	if p == nil || minConcurrent < 2 {
		return
	}
	p.mu.Lock()
	p.holdMinConcurrent = minConcurrent
	p.holdMaxWait = maxWait
	p.mu.Unlock()
}

func (p *recordingProxy) MaxConcurrentChat() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxConcurrentChat
}

func (p *recordingProxy) enterChat(ctx context.Context) func() {
	p.mu.Lock()
	p.activeChat++
	if p.activeChat > p.maxConcurrentChat {
		p.maxConcurrentChat = p.activeChat
	}
	ch := p.concNotify
	p.concNotify = make(chan struct{})
	shouldHold := p.holdMinConcurrent >= 2 && !p.holdUsed && p.maxConcurrentChat < p.holdMinConcurrent
	if shouldHold {
		p.holdUsed = true
	}
	minConc := p.holdMinConcurrent
	maxWait := p.holdMaxWait
	p.mu.Unlock()
	close(ch)

	if shouldHold && maxWait > 0 {
		timer := time.NewTimer(maxWait)
		defer timer.Stop()
		for {
			p.mu.Lock()
			reached := p.maxConcurrentChat >= minConc
			waitCh := p.concNotify
			p.mu.Unlock()
			if reached {
				break
			}
			select {
			case <-ctx.Done():
				goto done
			case <-timer.C:
				goto done
			case <-waitCh:
			}
		}
	}
done:
	return func() {
		p.mu.Lock()
		p.activeChat--
		p.mu.Unlock()
	}
}

// Env returns child-process environment overrides routing both chat and
// embedding traffic through the proxy and keeping real credentials out of the
// child process even when inherited from the parent shell environment.
func (p *recordingProxy) Env(chatModel string) map[string]string {
	return map[string]string{
		"OPENAI_BASE_URL":           p.URL(),
		"OPENAI_API_KEY":            "smoke-proxy-key",
		"OPENAI_EMBEDDING_BASE_URL": p.URL(),
		"OPENAI_EMBEDDING_API_KEY":  "smoke-proxy-key",
		"OPENAI_EMBEDDING_MODEL":    p.embedModel,
		"MODEL_NAME":                chatModel,
		"EMBEDDING_MODEL_NAME":      p.embedModel,
		"EMBEDDING_MODEL":           p.embedModel,
	}
}

func (p *recordingProxy) handle(client *http.Client, w http.ResponseWriter, r *http.Request) {
	p.inFlight.Add(1)
	defer p.inFlight.Done()
	started := time.Now()
	p.mu.Lock()
	p.nextSeq++
	seq := p.nextSeq
	p.mu.Unlock()
	ex := recordedExchange{
		Seq:       seq,
		Path:      r.URL.Path,
		Kind:      classifyOpenAIPath(r.URL.Path),
		StartedAt: started,
	}
	if ex.Kind == "chat" || ex.Kind == "responses" {
		leave := p.enterChat(r.Context())
		defer leave()
	}

	incomingBytes, err := io.ReadAll(r.Body)
	if err != nil {
		ex.StatusCode = http.StatusBadRequest
		ex.Err = "read request body: " + err.Error()
		ex.Duration = time.Since(started)
		p.appendExchange(ex)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Always record what the example actually sent before any proxy rewrite.
	ex.RawReq = append([]byte(nil), incomingBytes...)
	parseRecordedRequest(ex.Kind, incomingBytes, &ex)
	ex.ForwardedModel = ex.RequestModel

	forwardBytes := incomingBytes
	targetBase := p.chatBase
	apiKey := p.chatKey
	if ex.Kind == "embeddings" {
		targetBase = p.embedBase
		apiKey = p.embedKey
		// Several official demos construct the default embedder without an explicit model option.
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(incomingBytes, &payload); err != nil || payload == nil {
			ex.StatusCode = http.StatusBadRequest
			ex.Err = "invalid embedding request"
			ex.Duration = time.Since(started)
			p.appendExchange(ex)
			http.Error(w, ex.Err, http.StatusBadRequest)
			return
		}
		if p.embedModel != "" {
			payload["model"], _ = json.Marshal(p.embedModel)
			forwardBytes, err = json.Marshal(payload)
			if err != nil {
				ex.StatusCode = http.StatusBadRequest
				ex.Err = "rewrite embedding request: " + err.Error()
				ex.Duration = time.Since(started)
				p.appendExchange(ex)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			ex.ForwardedModel = p.embedModel
		}
	}
	ex.ForwardedReq = append([]byte(nil), forwardBytes...)

	targetURL, err := url.Parse(targetBase)
	if err != nil {
		ex.StatusCode = http.StatusBadGateway
		ex.Err = "parse target URL: " + err.Error()
		ex.Duration = time.Since(started)
		p.appendExchange(ex)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	basePath := strings.TrimRight(targetURL.EscapedPath(), "/")
	reqPath := r.URL.EscapedPath()
	if strings.HasSuffix(basePath, "/v1") && strings.HasPrefix(reqPath, "/v1/") {
		reqPath = strings.TrimPrefix(reqPath, "/v1")
	}
	// Join paths instead of concatenating strings so gateway base URLs that
	// carry a query string (e.g. ?api-version=...) stay intact.
	targetURL.RawPath = basePath + reqPath
	// Both parts came from EscapedPath and contain valid URL escapes.
	targetURL.Path, _ = url.PathUnescape(targetURL.RawPath)
	if targetURL.RawQuery == "" {
		targetURL.RawQuery = r.URL.RawQuery
	} else if r.URL.RawQuery != "" {
		targetURL.RawQuery += "&" + r.URL.RawQuery
	}

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), bytes.NewReader(forwardBytes))
	if err != nil {
		ex.StatusCode = http.StatusBadGateway
		ex.Err = "create upstream request: " + err.Error()
		ex.Duration = time.Since(started)
		p.appendExchange(ex)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	for k, vals := range r.Header {
		if strings.EqualFold(k, "Host") ||
			strings.EqualFold(k, "Authorization") ||
			strings.EqualFold(k, "Content-Length") ||
			strings.EqualFold(k, "Accept-Encoding") {
			continue
		}
		for _, v := range vals {
			outReq.Header.Add(k, v)
		}
	}
	if apiKey != "" {
		outReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := client.Do(outReq)
	if err != nil {
		ex.StatusCode = http.StatusBadGateway
		ex.Err = err.Error()
		ex.Duration = time.Since(started)
		p.appendExchange(ex)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		if resp.Uncompressed && (strings.EqualFold(k, "Content-Encoding") || strings.EqualFold(k, "Content-Length")) {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	ex.StatusCode = resp.StatusCode
	w.WriteHeader(resp.StatusCode)

	var rawResp bytes.Buffer
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = rawResp.Write(chunk)
			_, _ = w.Write(chunk)
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				ex.Err = readErr.Error()
			}
			break
		}
	}

	ex.RawResp = rawResp.Bytes()
	ex.Duration = time.Since(started)
	if ex.StatusCode >= 200 && ex.StatusCode < 300 {
		parseRecordedResponse(ex.Kind, resp.Header.Get("Content-Type"), ex.RawResp, &ex)
	}
	p.appendExchange(ex)
}

func (p *recordingProxy) appendExchange(ex recordedExchange) {
	p.mu.Lock()
	p.exchanges = append(p.exchanges, ex)
	ch := p.notify
	p.notify = make(chan struct{})
	p.mu.Unlock()
	close(ch)
}

func (p *recordingProxy) WaitIdle() {
	if p == nil {
		return
	}
	p.inFlight.Wait()
}

func (p *recordingProxy) Exchanges() []recordedExchange {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	out := append([]recordedExchange(nil), p.exchanges...)
	p.mu.Unlock()
	// Exchanges are appended on completion; restore request order so callers can
	// rely on Seq to identify the call that preceded a tool result.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

func (p *recordingProxy) ChatExchanges() []recordedExchange {
	var out []recordedExchange
	for _, ex := range p.Exchanges() {
		if ex.Kind == "chat" || ex.Kind == "responses" {
			out = append(out, ex)
		}
	}
	return out
}

func (p *recordingProxy) ResponsesExchanges() []recordedExchange {
	var out []recordedExchange
	for _, ex := range p.Exchanges() {
		if ex.Kind == "responses" {
			out = append(out, ex)
		}
	}
	return out
}

func (p *recordingProxy) EmbeddingExchanges() []recordedExchange {
	var out []recordedExchange
	for _, ex := range p.Exchanges() {
		if ex.Kind == "embeddings" {
			out = append(out, ex)
		}
	}
	return out
}

func (p *recordingProxy) AllHTTP2xx() bool {
	exs := p.Exchanges()
	if len(exs) == 0 {
		return false
	}
	for _, ex := range exs {
		if ex.Err != "" || ex.StatusCode < 200 || ex.StatusCode >= 300 {
			return false
		}
	}
	return true
}

func (p *recordingProxy) WaitFor(ctx context.Context, pred func([]recordedExchange) bool) error {
	for {
		p.mu.Lock()
		snap := append([]recordedExchange(nil), p.exchanges...)
		ch := p.notify
		p.mu.Unlock()
		if pred(snap) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// HasToolCall reports whether any 2xx model response emitted a tool call matching pred.
func (p *recordingProxy) HasToolCall(pred func(recordedToolCall) bool) (recordedToolCall, bool) {
	return exchangesHaveToolCall(p.ChatExchanges(), pred)
}

// HasToolRoundtrip reports whether a 2xx model response emitted a matching tool call
// AND a subsequent model request delivered a non-empty tool result with the exact same ID.
func (p *recordingProxy) HasToolRoundtrip(pred func(recordedToolCall) bool) (recordedToolCall, recordedMessage, bool) {
	return exchangesHaveToolRoundtrip(p.ChatExchanges(), pred)
}

func exchangesHaveToolCall(exs []recordedExchange, pred func(recordedToolCall) bool) (recordedToolCall, bool) {
	for _, ex := range exs {
		if ex.Err != "" || ex.StatusCode < 200 || ex.StatusCode >= 300 {
			continue
		}
		for _, tc := range ex.ToolCalls {
			if tc.Name != "" && pred(tc) {
				return tc, true
			}
		}
	}
	return recordedToolCall{}, false
}

// exchangesHaveToolRoundtrip strictly pairs each emitted tool call with a
// subsequent role="tool" message carrying the exact same tool_call_id so
// historical results from earlier calls of the same tool cannot mask a missing result.
func exchangesHaveToolRoundtrip(exs []recordedExchange, pred func(recordedToolCall) bool) (recordedToolCall, recordedMessage, bool) {
	for i, ex := range exs {
		if ex.Err != "" || ex.StatusCode < 200 || ex.StatusCode >= 300 {
			continue
		}
		for _, tc := range ex.ToolCalls {
			if tc.Name == "" || tc.ID == "" || !pred(tc) {
				continue
			}
			for j := i + 1; j < len(exs); j++ {
				if msg, ok := findExactToolResultMessage(exs[j].Messages, tc.ID); ok {
					return tc, msg, true
				}
			}
		}
	}
	return recordedToolCall{}, recordedMessage{}, false
}

func findExactToolResultMessage(msgs []recordedMessage, callID string) (recordedMessage, bool) {
	if callID == "" {
		return recordedMessage{}, false
	}
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == callID && strings.TrimSpace(m.Content) != "" {
			return m, true
		}
	}
	return recordedMessage{}, false
}

func messagesContainText(msgs []recordedMessage, needle string) bool {
	for _, m := range msgs {
		if strings.Contains(m.Content, needle) {
			return true
		}
	}
	return false
}

// exchangesHaveCanonicalizedToolRoundtrip verifies the toolcallid plugin's
// ID-rewriting roundtrip: an upstream response emits a matching call (raw ID),
// and a subsequent request sends BOTH the rewritten assistant tool_call with
// canonicalID AND a matching role="tool" result carrying canonicalID.
func exchangesHaveCanonicalizedToolRoundtrip(exs []recordedExchange, pred func(recordedToolCall) bool, canonicalID string) (recordedToolCall, recordedMessage, bool) {
	if canonicalID == "" {
		return recordedToolCall{}, recordedMessage{}, false
	}
	for i, ex := range exs {
		if ex.Err != "" || ex.StatusCode < 200 || ex.StatusCode >= 300 {
			continue
		}
		for _, tc := range ex.ToolCalls {
			if tc.Name == "" || tc.ID == "" || !pred(tc) {
				continue
			}
			for j := i + 1; j < len(exs); j++ {
				hasRewrittenCall := false
				for _, m := range exs[j].Messages {
					if m.Role != "assistant" {
						continue
					}
					for _, prev := range m.ToolCalls {
						if prev.ID == canonicalID && prev.Name == tc.Name {
							hasRewrittenCall = true
						}
					}
				}
				if !hasRewrittenCall || canonicalID == tc.ID {
					continue
				}
				if msg, ok := findExactToolResultMessage(exs[j].Messages, canonicalID); ok {
					return tc, msg, true
				}
			}
		}
	}
	return recordedToolCall{}, recordedMessage{}, false
}

func (p *recordingProxy) Summary() string {
	exs := p.Exchanges()
	if len(exs) == 0 {
		return "proxy_exchanges=0"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "proxy_exchanges=%d\n", len(exs))
	for _, ex := range exs {
		var callNames []string
		for _, tc := range ex.ToolCalls {
			callNames = append(callNames, tc.Name+"("+tc.ID+")")
		}
		// Redact before truncating so a key crossing the 120-rune boundary
		// cannot leave a recognizable prefix in the log.
		snippet := strings.ReplaceAll(strings.TrimSpace(redactSensitive(ex.AssistantText, p.chatKey, p.embedKey)), "\n", " ")
		if r := []rune(snippet); len(r) > 120 {
			snippet = string(r[:120]) + "..."
		}
		modelDesc := ex.RequestModel
		if ex.ForwardedModel != "" && ex.ForwardedModel != ex.RequestModel {
			modelDesc = ex.RequestModel + "->" + ex.ForwardedModel
		}
		fmt.Fprintf(&b, "  #%d kind=%s path=%s status=%d dur=%s stream=%t model=%s msgs=%d emb=%d schema=%t(%s) tools=%v tool_calls=%v err=%q text=%q\n",
			ex.Seq, ex.Kind, ex.Path, ex.StatusCode, ex.Duration.Round(time.Millisecond), ex.Stream, modelDesc,
			len(ex.Messages), ex.EmbeddingCount, ex.HasSchema, ex.ResponseFormatType, ex.ToolNames, callNames,
			redactSensitive(ex.Err, p.chatKey, p.embedKey), snippet)
	}
	return redactSensitive(b.String(), p.chatKey, p.embedKey)
}

func classifyOpenAIPath(path string) string {
	switch {
	case strings.HasSuffix(path, "/embeddings"):
		return "embeddings"
	case strings.HasSuffix(path, "/responses"):
		return "responses"
	case strings.HasSuffix(path, "/chat/completions"):
		return "chat"
	default:
		return "other"
	}
}

func parseRecordedRequest(kind string, body []byte, ex *recordedExchange) {
	switch kind {
	case "chat":
		parseChatRequest(body, ex)
	case "responses":
		parseResponsesRequest(body, ex)
	case "embeddings":
		parseEmbeddingsRequest(body, ex)
	}
}

func parseEmbeddingsRequest(body []byte, ex *recordedExchange) {
	var req struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	ex.RequestModel = req.Model
	var list []json.RawMessage
	if json.Unmarshal(req.Input, &list) == nil {
		ex.EmbeddingCount = len(list)
		return
	}
	var single string
	if json.Unmarshal(req.Input, &single) == nil && single != "" {
		ex.EmbeddingCount = 1
	}
}

func parseChatRequest(body []byte, ex *recordedExchange) {
	var req struct {
		Model          string          `json:"model"`
		Stream         bool            `json:"stream"`
		ResponseFormat json.RawMessage `json:"response_format"`
		Tools          []struct {
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	ex.RequestModel = req.Model
	ex.Stream = req.Stream
	parseChatResponseFormat(req.ResponseFormat, ex)
	for _, t := range req.Tools {
		name := t.Function.Name
		if name == "" {
			name = t.Name
		}
		if name != "" && !slices.Contains(ex.ToolNames, name) {
			ex.ToolNames = append(ex.ToolNames, name)
		}
	}
	for _, m := range req.Messages {
		rm := recordedMessage{
			Role:       m.Role,
			Content:    extractContentText(m.Content),
			ToolCallID: m.ToolCallID,
		}
		for _, tc := range m.ToolCalls {
			rm.ToolCalls = append(rm.ToolCalls, recordedToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			})
		}
		ex.Messages = append(ex.Messages, rm)
	}
}

func parseChatResponseFormat(raw json.RawMessage, ex *recordedExchange) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if json.Unmarshal(trimmed, &rf) != nil {
		return
	}
	ex.ResponseFormatType = rf.Type
	schema := bytes.TrimSpace(rf.JSONSchema.Schema)
	if rf.Type == "json_schema" && len(schema) > 0 && !bytes.Equal(schema, []byte("null")) {
		ex.SchemaRaw = append(json.RawMessage(nil), schema...)
		ex.HasSchema = true
	}
}

func parseResponsesRequest(body []byte, ex *recordedExchange) {
	var req struct {
		Model        string          `json:"model"`
		Stream       bool            `json:"stream"`
		Instructions string          `json:"instructions"`
		Input        json.RawMessage `json:"input"`
		Text         struct {
			Format json.RawMessage `json:"format"`
		} `json:"text"`
		Tools []struct {
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	ex.RequestModel = req.Model
	ex.Stream = req.Stream
	parseResponsesTextFormat(req.Text.Format, ex)
	for _, t := range req.Tools {
		name := t.Name
		if name == "" {
			name = t.Function.Name
		}
		if name != "" && !slices.Contains(ex.ToolNames, name) {
			ex.ToolNames = append(ex.ToolNames, name)
		}
	}
	if req.Instructions != "" {
		ex.Messages = append(ex.Messages, recordedMessage{Role: "system", Content: req.Instructions})
	}
	var inputText string
	if json.Unmarshal(req.Input, &inputText) == nil {
		ex.Messages = append(ex.Messages, recordedMessage{Role: "user", Content: inputText})
		return
	}
	var items []struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		Content   json.RawMessage `json:"content"`
		CallID    string          `json:"call_id"`
		Name      string          `json:"name"`
		Arguments string          `json:"arguments"`
		Output    json.RawMessage `json:"output"`
	}
	if json.Unmarshal(req.Input, &items) != nil {
		return
	}
	for _, item := range items {
		switch item.Type {
		case "function_call_output":
			ex.Messages = append(ex.Messages, recordedMessage{
				Role:       "tool",
				ToolCallID: item.CallID,
				Content:    extractContentText(item.Output),
			})
		case "function_call":
			ex.Messages = append(ex.Messages, recordedMessage{
				Role: "assistant",
				ToolCalls: []recordedToolCall{{
					ID:        item.CallID,
					Name:      item.Name,
					Arguments: item.Arguments,
				}},
			})
		default:
			role := item.Role
			if role == "" {
				role = "user"
			}
			ex.Messages = append(ex.Messages, recordedMessage{
				Role:    role,
				Content: extractContentText(item.Content),
			})
		}
	}
}

func parseResponsesTextFormat(raw json.RawMessage, ex *recordedExchange) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return
	}
	var tf struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"schema"`
	}
	if json.Unmarshal(trimmed, &tf) != nil {
		return
	}
	ex.ResponseFormatType = tf.Type
	schema := bytes.TrimSpace(tf.Schema)
	if tf.Type == "json_schema" && len(schema) > 0 && !bytes.Equal(schema, []byte("null")) {
		ex.SchemaRaw = append(json.RawMessage(nil), schema...)
		ex.HasSchema = true
	}
}

func extractContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &parts) == nil {
		var out []string
		for _, p := range parts {
			if p.Text != "" {
				out = append(out, p.Text)
			}
		}
		return strings.Join(out, "\n")
	}
	return string(trimmed)
}

func parseRecordedResponse(kind, contentType string, raw []byte, ex *recordedExchange) {
	switch kind {
	case "chat":
		parseChatResponse(contentType, raw, ex)
	case "responses":
		parseResponsesResponse(contentType, raw, ex)
	}
}

func isSSEPayload(contentType string, raw []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true
	}
	trimmed := bytes.TrimSpace(raw)
	return bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))
}

// scanSSEData aggregates the data: lines of each SSE event (events are
// separated by a blank line) and invokes handle with the joined payload.
// Multi-line data fields are joined with "\n" as required by the SSE spec.
func scanSSEData(raw []byte, handle func(payload string)) error {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var data []string
	flush := func() {
		if len(data) == 0 {
			return
		}
		payload := strings.Join(data, "\n")
		data = data[:0]
		handle(payload)
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		value := strings.TrimPrefix(line, "data:")
		value = strings.TrimPrefix(value, " ")
		data = append(data, value)
	}
	flush()
	return sc.Err()
}

// recordSSEDecodeError records the first malformed JSON SSE payload. Plain
// non-JSON payloads (e.g. keepalive text) are ignored.
func recordSSEDecodeError(ex *recordedExchange, payload string, err error) {
	if ex.Err != "" {
		return
	}
	trimmed := strings.TrimSpace(payload)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return
	}
	ex.Err = "decode SSE event: " + err.Error()
}

func parseChatResponse(contentType string, raw []byte, ex *recordedExchange) {
	if !isSSEPayload(contentType, raw) {
		var resp struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Content   json.RawMessage `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(raw, &resp) != nil || len(resp.Choices) == 0 {
			return
		}
		c := resp.Choices[0]
		ex.FinishReason = c.FinishReason
		ex.AssistantText = extractContentText(c.Message.Content)
		for _, tc := range c.Message.ToolCalls {
			ex.ToolCalls = append(ex.ToolCalls, recordedToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			})
		}
		return
	}

	type accCall struct {
		id, name string
		args     strings.Builder
	}
	callsByIdx := map[int]*accCall{}
	var text strings.Builder

	err := scanSSEData(raw, func(payload string) {
		payload = strings.TrimSpace(payload)
		if payload == "" || payload == "[DONE]" {
			return
		}
		var chunk struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    *int   `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				Message struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			recordSSEDecodeError(ex, payload, err)
			return
		}
		if len(chunk.Choices) == 0 {
			return
		}
		c := chunk.Choices[0]
		if c.FinishReason != "" {
			ex.FinishReason = c.FinishReason
		}
		if c.Delta.Content != "" {
			text.WriteString(c.Delta.Content)
		} else if c.Message.Content != "" && text.Len() == 0 {
			text.WriteString(c.Message.Content)
		}
		for slot, tc := range c.Delta.ToolCalls {
			idx := slot
			if tc.Index != nil {
				idx = *tc.Index
			}
			acc := callsByIdx[idx]
			if acc == nil {
				acc = &accCall{}
				callsByIdx[idx] = acc
			}
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Function.Name != "" {
				acc.name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				acc.args.WriteString(tc.Function.Arguments)
			}
		}
		if len(callsByIdx) == 0 && len(c.Message.ToolCalls) > 0 {
			for idx, tc := range c.Message.ToolCalls {
				acc := &accCall{id: tc.ID, name: tc.Function.Name}
				acc.args.WriteString(tc.Function.Arguments)
				callsByIdx[idx] = acc
			}
		}
	})
	if err != nil && ex.Err == "" {
		ex.Err = "scan SSE: " + err.Error()
	}
	ex.AssistantText = text.String()
	indices := make([]int, 0, len(callsByIdx))
	for idx := range callsByIdx {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		acc := callsByIdx[idx]
		ex.ToolCalls = append(ex.ToolCalls, recordedToolCall{
			ID:        acc.id,
			Name:      acc.name,
			Arguments: acc.args.String(),
		})
	}
}

func parseResponsesResponse(contentType string, raw []byte, ex *recordedExchange) {
	parseOutputItems := func(items []struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Content   []struct {
			Text string `json:"text"`
		} `json:"content"`
	}) {
		knownIDs := map[string]bool{}
		for _, tc := range ex.ToolCalls {
			knownIDs[tc.ID] = true
		}
		var textParts []string
		for _, item := range items {
			switch item.Type {
			case "function_call":
				id := item.CallID
				if id == "" {
					id = item.ID
				}
				if knownIDs[id] {
					continue
				}
				knownIDs[id] = true
				ex.ToolCalls = append(ex.ToolCalls, recordedToolCall{
					ID:        id,
					Name:      item.Name,
					Arguments: item.Arguments,
				})
			case "message":
				for _, c := range item.Content {
					if c.Text != "" {
						textParts = append(textParts, c.Text)
					}
				}
			}
		}
		if ex.AssistantText == "" && len(textParts) > 0 {
			ex.AssistantText = strings.Join(textParts, "")
		}
	}

	if !isSSEPayload(contentType, raw) {
		var resp struct {
			Status string `json:"status"`
			Output []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Content   []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if json.Unmarshal(raw, &resp) != nil {
			return
		}
		ex.FinishReason = resp.Status
		parseOutputItems(resp.Output)
		return
	}

	var deltaText strings.Builder
	var doneText strings.Builder
	seenCallIDs := map[string]bool{}
	err := scanSSEData(raw, func(payload string) {
		payload = strings.TrimSpace(payload)
		if payload == "" || payload == "[DONE]" {
			return
		}
		var evt struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
			Item  *struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Content   []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"item"`
			Response *struct {
				Status string `json:"status"`
				Output []struct {
					Type      string `json:"type"`
					ID        string `json:"id"`
					CallID    string `json:"call_id"`
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
					Content   []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(payload), &evt); err != nil {
			recordSSEDecodeError(ex, payload, err)
			return
		}
		switch evt.Type {
		case "response.output_text.delta":
			deltaText.WriteString(evt.Delta)
		case "response.output_item.done":
			if evt.Item == nil {
				return
			}
			switch evt.Item.Type {
			case "function_call":
				id := evt.Item.CallID
				if id == "" {
					id = evt.Item.ID
				}
				if !seenCallIDs[id] {
					seenCallIDs[id] = true
					ex.ToolCalls = append(ex.ToolCalls, recordedToolCall{
						ID:        id,
						Name:      evt.Item.Name,
						Arguments: evt.Item.Arguments,
					})
				}
			case "message":
				// Text can arrive without output_text.delta events; keep the
				// completed item text as a fallback.
				for _, c := range evt.Item.Content {
					doneText.WriteString(c.Text)
				}
			}
		case "response.completed":
			if evt.Response != nil {
				ex.FinishReason = evt.Response.Status
				parseOutputItems(evt.Response.Output)
			}
		}
	})
	if err != nil && ex.Err == "" {
		ex.Err = "scan SSE: " + err.Error()
	}
	switch {
	case deltaText.Len() > 0:
		ex.AssistantText = deltaText.String()
	case ex.AssistantText == "" && doneText.Len() > 0:
		ex.AssistantText = doneText.String()
	}
}
