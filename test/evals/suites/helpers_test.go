//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package suites

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	openaiembedder "trpc.group/trpc-go/trpc-agent-go/knowledge/embedder/openai"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

var tokenCounter atomic.Uint64

func config(t *testing.T) *evalkit.Config {
	t.Helper()
	cfg, err := evalkit.LoadConfig()
	if err != nil {
		t.Fatalf("load quick eval config: %v", err)
	}
	if err := cfg.ValidateLive(); err != nil {
		t.Fatalf("load quick eval config: %v", err)
	}
	return cfg
}

func newModel(cfg *evalkit.Config) model.Model {
	var opts []openai.Option
	if cfg.BaseURL != "" {
		opts = append(opts, openai.WithBaseURL(cfg.BaseURL))
	}
	return openai.New(cfg.Model, opts...)
}

func newOpenAIEmbedder(cfg *evalkit.Config) (*openaiembedder.Embedder, error) {
	if strings.TrimSpace(cfg.EmbeddingAPIKey) == "" {
		return nil, fmt.Errorf("OPENAI_EMBEDDING_API_KEY is required for real OpenAI embedder RAG tests")
	}
	opts := []openaiembedder.Option{
		openaiembedder.WithAPIKey(cfg.EmbeddingAPIKey),
		openaiembedder.WithModel(cfg.EmbeddingModel),
	}
	if cfg.EmbeddingBaseURL != "" {
		opts = append(opts, openaiembedder.WithBaseURL(cfg.EmbeddingBaseURL))
	}
	return openaiembedder.New(opts...), nil
}

func generationConfig(cfg *evalkit.Config) model.GenerationConfig {
	temperature := cfg.Temperature
	maxTokens := cfg.MaxTokens
	return model.GenerationConfig{
		Stream:      true,
		Temperature: &temperature,
		MaxTokens:   &maxTokens,
	}
}

func newRunner(t *testing.T, appName string, ag agent.Agent, opts ...runner.Option) runner.Runner {
	t.Helper()
	r, _ := newRunnerWithSessions(t, appName, ag, opts...)
	return r
}

func newRunnerWithSessions(
	t *testing.T,
	appName string,
	ag agent.Agent,
	extraOpts ...runner.Option,
) (runner.Runner, *sessioninmemory.SessionService) {
	t.Helper()
	sessions := sessioninmemory.NewSessionService()
	t.Cleanup(func() { _ = sessions.Close() })
	opts := append([]runner.Option{runner.WithSessionService(sessions)}, extraOpts...)
	r := runner.NewRunner(appName, ag, opts...)
	t.Cleanup(func() { _ = r.Close() })
	return r, sessions
}

func drain(ctx context.Context, events <-chan *event.Event) error {
	return checkStream(evalkit.ConsumeContext(ctx, events))
}

func runOnce(
	t *testing.T,
	ctx context.Context,
	run *evalkit.CaseContext,
	r runner.Runner,
	userID, sessionID, prompt string,
	opts ...agent.RunOption,
) error {
	t.Helper()
	events, err := r.Run(ctx, userID, sessionID, model.NewUserMessage(prompt), opts...)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	return checkStream(run.Consume(events))
}

// checkStream treats a stream that closed without delivering a runner
// completion as a failed run. Recovered error events are still allowed.
func checkStream(stream *evalkit.Stream) error {
	if stream == nil {
		return fmt.Errorf("run returned no caller stream")
	}
	if stream.DrainErr != nil {
		return stream.DrainErr
	}
	if stream.Terminal() == evalkit.TerminalError {
		errs := stream.Errors()
		if len(errs) > 0 {
			return fmt.Errorf("model response error: %s", errs[len(errs)-1].ErrorMessage)
		}
		return fmt.Errorf("run ended with a terminal error")
	}
	if len(stream.Completions()) == 0 {
		return fmt.Errorf("event stream closed without a runner completion")
	}
	return nil
}

func sessionID(prefix string) string {
	seq := tokenCounter.Add(1)
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), seq)
}

func uniqueToken(prefix string) string {
	seq := tokenCounter.Add(1)
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano()%1000000, seq)
}

func intPtr(v int) *int { return &v }

func boolPtr(v bool) *bool { return &v }

func floatPtr(v float64) *float64 { return &v }

// Match the whole amount, excluding numeric fragments of IDs such as INV-19400-1.
// A trailing comma or period is punctuation only when no digit follows.
var amountPattern = regexp.MustCompile(`(?i)(?:^|[^\w.,$+-])(?:USD|\$)?` +
	`((?:\d{1,3}(?:,\d{3})+|\d+)(?:\.\d+)?)(?:USD)?`)

// Check the suffix without consuming the separator needed by the next amount.
var amountEnd = regexp.MustCompile(`^(?:$|[^\w.,-]|[.,](?:\D|$))`)

func containsAmount(text, want string) bool {
	for _, match := range amountPattern.FindAllStringSubmatchIndex(text, -1) {
		if !amountEnd.MatchString(text[match[1]:]) {
			continue
		}
		value := strings.ReplaceAll(text[match[2]:match[3]], ",", "")
		if strings.Contains(value, ".") {
			value = strings.TrimSuffix(strings.TrimRight(value, "0"), ".")
		}
		if value == want {
			return true
		}
	}
	return false
}

func assertAmount(answer, want string) evalkit.AssertionResult {
	return evalkit.AssertionResult{
		Name:     "exact_amount",
		Passed:   containsAmount(answer, want),
		Expected: want,
		Actual:   answer,
		Message:  "the answer must include the exact amount",
	}
}

// snapshotRequests returns one complete JSON message list per captured request.
// Structured Requests are never truncated, unlike the display-oriented
// ProjectedRequests view; the fallback is only for legacy artifacts.
func snapshotRequests(s *evalkit.TraceSnapshot) []string {
	if s == nil {
		return nil
	}
	if len(s.Requests) > 0 {
		out := make([]string, 0, len(s.Requests))
		for _, req := range s.Requests {
			data, err := json.Marshal(req.Messages)
			if err != nil {
				continue
			}
			out = append(out, string(data))
		}
		return out
	}
	return s.ProjectedRequests
}

// requestHasToolMessage verifies that a captured BeforeModel request contains a
// role=tool message matching toolID (when non-empty) and expected content.
func requestHasToolMessage(requests []string, toolID, substr string) bool {
	for _, raw := range requests {
		var msgs []model.Message
		if err := json.Unmarshal([]byte(raw), &msgs); err != nil {
			continue
		}
		for _, m := range msgs {
			if m.Role != model.RoleTool {
				continue
			}
			if toolID != "" && m.ToolID != toolID {
				continue
			}
			if substr == "" || strings.Contains(m.Content, substr) {
				return true
			}
		}
	}
	return false
}

// getSessionOrNil safely retrieves a session for post-run state assertions.
func getSessionOrNil(ctx context.Context, svc session.Service, appName, userID, sid string) *session.Session {
	if svc == nil || sid == "" {
		return nil
	}
	sess, err := svc.GetSession(ctx, session.Key{
		AppName:   appName,
		UserID:    userID,
		SessionID: sid,
	})
	if err != nil {
		return nil
	}
	return sess
}

// skipHelperUnitTest skips suite-internal unit tests during quickeval catalog
// discovery (QUICKEVAL_LIST=1 / -eval.list) or filtered quickeval runs so
// unrelated helper checks cannot start runners or block other mainlines.
func skipHelperUnitTest(t *testing.T) {
	t.Helper()
	cfg, err := evalkit.LoadConfig()
	if err != nil {
		return
	}
	if cfg.List || cfg.Mainline != "" || cfg.Layer != "" || cfg.Tier != "" || cfg.Filter != "" {
		t.Skip("skip suite helper unit test during quickeval discovery or filtered run")
	}
}

func TestDrainIgnoresRecoveredError(t *testing.T) {
	skipHelperUnitTest(t)
	events := make(chan *event.Event, 3)
	events <- &event.Event{
		Response: &model.Response{
			Object: model.ObjectTypeError,
			Error:  &model.ResponseError{Message: "transient"},
		},
	}
	events <- &event.Event{Response: &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("recovered")}},
	}}
	events <- &event.Event{Response: &model.Response{
		Object:  model.ObjectTypeRunnerCompletion,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("recovered")}},
	}}
	close(events)
	if err := drain(context.Background(), events); err != nil {
		t.Fatalf("a recovered error must not fail the run: %v", err)
	}
}

func TestDrainRejectsEmptyClosedStream(t *testing.T) {
	skipHelperUnitTest(t)
	events := make(chan *event.Event)
	close(events)
	if err := drain(context.Background(), events); err == nil {
		t.Fatal("a stream that closes without a runner completion must fail")
	}
}

func TestDrainStopsAtContextDeadline(t *testing.T) {
	skipHelperUnitTest(t)
	events := make(chan *event.Event)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := drain(ctx, events)
	if err == nil {
		t.Fatal("a channel that never closes must report the trial deadline")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("drain blocked for %v after the deadline", elapsed)
	}
}
