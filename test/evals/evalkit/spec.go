//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/evaluation"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Tier separates cases that are expected to work from aspirational and
// capability-gated integration cases.
type Tier string

const (
	TierBaseline    Tier = "baseline"
	TierHillclimb   Tier = "hillclimb"
	TierIntegration Tier = "integration"
)

// Layer separates deterministic contract cases from live behavior cases.
//
// Contract cases drive the framework with a scripted model and assert only
// framework invariants. They must not require model credentials and must be
// deterministic. Behavior cases run a live model and grade the end-to-end
// outcome.
type Layer string

const (
	// LayerContract is the deterministic framework-invariant layer.
	LayerContract Layer = "contract"
	// LayerBehavior is the live-model end-to-end layer.
	LayerBehavior Layer = "behavior"
)

// IsValidLayer reports whether layer is a known case layer.
func IsValidLayer(layer string) bool {
	switch Layer(layer) {
	case "", LayerContract, LayerBehavior:
		return true
	default:
		return false
	}
}

// Mainline is the run behavior a case protects. The eight core runtime
// mainlines are expected to stay stable while individual features come and go.
type Mainline string

const (
	MainlineRuntime     Mainline = "runtime"
	MainlineContext     Mainline = "context"
	MainlineModel       Mainline = "model"
	MainlineTool        Mainline = "tool"
	MainlineMultiAgent  Mainline = "multi_agent"
	MainlineGraph       Mainline = "graph"
	MainlinePersistence Mainline = "persistence"
	MainlineDelivery    Mainline = "delivery"
)

var mainlineTitles = map[Mainline]string{
	MainlineRuntime:     "1 运行身份、会话隔离与控制",
	MainlineContext:     "2 上下文构造、压缩与恢复",
	MainlineModel:       "3 模型交互与推理循环",
	MainlineTool:        "4 工具调用、授权与结果回填",
	MainlineMultiAgent:  "5 多 Agent 委派与协作",
	MainlineGraph:       "6 Graph 路由、状态与断点续跑",
	MainlinePersistence: "7 会话状态、长期记忆与产物持久化",
	MainlineDelivery:    "8 事件交付、终态与收尾",
}

var mainlineOrder = map[Mainline]int{
	MainlineRuntime:     1,
	MainlineContext:     2,
	MainlineModel:       3,
	MainlineTool:        4,
	MainlineMultiAgent:  5,
	MainlineGraph:       6,
	MainlinePersistence: 7,
	MainlineDelivery:    8,
}

// MainlineTitle returns the human readable title for a mainline.
func MainlineTitle(m Mainline) string {
	if title, ok := mainlineTitles[m]; ok {
		return title
	}
	if m == "" {
		return "未分类"
	}
	return string(m)
}

// MainlineOrder returns the stable ordering rank for a mainline.
func MainlineOrder(m Mainline) int {
	if rank, ok := mainlineOrder[m]; ok {
		return rank
	}
	return 99
}

// Terminal is the expected end state of one runner.Run.
type Terminal string

const (
	// TerminalCompleted means the run emitted a normal completion.
	TerminalCompleted Terminal = "completed"
	// TerminalCanceled means the run was explicitly cancelled.
	TerminalCanceled Terminal = "canceled"
	// TerminalTimedOut means the run exceeded its deadline.
	TerminalTimedOut Terminal = "timed_out"
	// TerminalError means the run ended with a terminal error.
	TerminalError Terminal = "error"
	// TerminalIncomplete means no runner completion was observed. It is an
	// observation value, not a valid expectation.
	TerminalIncomplete Terminal = "incomplete"
	// TerminalNone expects that the run never started, so no completion is
	// emitted. It is only valid for synchronous start failures.
	TerminalNone Terminal = "none"
)

// Status is the terminal state of one case trial.
type Status string

const (
	StatusPassed            Status = "passed"
	StatusFailed            Status = "failed"
	StatusInfraError        Status = "infra_error"
	StatusTimeout           Status = "timeout"
	StatusSkippedCapability Status = "skipped_capability"
	StatusMissing           Status = "missing"
)

// CaseSpec is declared next to the test function. It is the single source of
// truth for the case catalog; --list exports these values without calling a
// model.
type CaseSpec struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Scenario string   `json:"scenario,omitempty"`
	Mainline Mainline `json:"mainline"`
	Layer    Layer    `json:"layer"`
	Tier     Tier     `json:"tier"`
	Protocol string   `json:"protocol"`
	Tags     []string `json:"tags,omitempty"`
	Coverage []string `json:"coverage,omitempty"`
	Scope    string   `json:"scope,omitempty"` // "root" (default) or "tree" for multi-agent orchestrators
	// ExpectTerminal is the expected end state of the run. Empty means
	// TerminalCompleted.
	ExpectTerminal Terminal `json:"expectTerminal,omitempty"`
	// ExpectTrajectoryComplete overrides the trajectory-complete check. Nil
	// means "true when the expected terminal is completed".
	ExpectTrajectoryComplete *bool `json:"expectTrajectoryComplete,omitempty"`
	// ExpectedRuns declares how many runner.Run calls the case must observe.
	// Nil means "unknown"; RunExpectations length also implies an exact count.
	ExpectedRuns *int `json:"expectedRuns,omitempty"`
	// RunExpectations declares per-run terminal/trajectory expectations by run
	// index. Runs not listed use the case-level defaults.
	RunExpectations    []RunExpectation `json:"runExpectations,omitempty"`
	RequiredCapability string           `json:"requiredCapability,omitempty"`
	ExpectedSteps      *int             `json:"expectedSteps,omitempty"`
	ExpectedTools      *int             `json:"expectedTools,omitempty"`
	SourceExample      string           `json:"sourceExample,omitempty"`
	Timeout            string           `json:"timeout,omitempty"`
	Notes              string           `json:"notes,omitempty"`
	Temperature        *float64         `json:"temperature,omitempty"`
	MaxTokens          *int             `json:"maxTokens,omitempty"`
}

// RunExpectation overrides the terminal and trajectory expectation for one run.
type RunExpectation struct {
	Terminal           Terminal `json:"terminal,omitempty"`
	TrajectoryComplete *bool    `json:"trajectoryComplete,omitempty"`
}

// EffectiveLayer returns the declared layer, defaulting to behavior.
func (s CaseSpec) EffectiveLayer() Layer {
	if s.Layer == "" {
		return LayerBehavior
	}
	return s.Layer
}

// EffectiveTerminal returns the declared terminal state, defaulting to a
// normal completion.
func (s CaseSpec) EffectiveTerminal() Terminal {
	if s.ExpectTerminal == "" {
		return TerminalCompleted
	}
	return s.ExpectTerminal
}

// ExpectedRunCount returns the declared run count, if any.
func (s CaseSpec) ExpectedRunCount() (int, bool) {
	if s.ExpectedRuns != nil {
		return *s.ExpectedRuns, true
	}
	if len(s.RunExpectations) > 0 {
		return len(s.RunExpectations), true
	}
	return 0, false
}

// RequiresTrajectory returns whether the case expects a complete execution
// trace with every tool call closed.
func (s CaseSpec) RequiresTrajectory() bool {
	if s.ExpectTrajectoryComplete != nil {
		return *s.ExpectTrajectoryComplete
	}
	return s.EffectiveTerminal() == TerminalCompleted
}

// IsContract reports whether the case belongs to the deterministic layer.
func (s CaseSpec) IsContract() bool { return s.EffectiveLayer() == LayerContract }

// ModelParams records the sampling configuration used for a trial. Stream is
// nil when no request was observed or when a trial mixed streaming and
// non-streaming requests, so the report never invents a single transport mode.
type ModelParams struct {
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"maxTokens"`
	Stream      *bool   `json:"stream,omitempty"`
}

// AssertionResult records one deterministic hard assertion.
type AssertionResult struct {
	Name     string `json:"name"`
	Passed   bool   `json:"passed"`
	Expected any    `json:"expected,omitempty"`
	Actual   any    `json:"actual,omitempty"`
	Message  string `json:"message,omitempty"`
}

// AssertionError signals that a runtime process check inside CaseFunc failed
// due to framework or agent behavior rather than infrastructure failure.
type AssertionError struct {
	Assertion AssertionResult
}

func (e *AssertionError) Error() string {
	if e == nil {
		return ""
	}
	if e.Assertion.Message != "" {
		return fmt.Sprintf("%s: %s", e.Assertion.Name, e.Assertion.Message)
	}
	return e.Assertion.Name
}

// Failf returns an AssertionError so RunCase classifies the trial as
// StatusFailed instead of StatusInfraError.
func Failf(name, format string, args ...any) error {
	return &AssertionError{
		Assertion: AssertionResult{
			Name:    name,
			Passed:  false,
			Message: fmt.Sprintf(format, args...),
		},
	}
}

// ToolCallRecord is one model-requested tool call.
type ToolCallRecord struct {
	CallID    string `json:"callId"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
	Result    string `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`
	// ResultObserved is true only when a tool result event carrying the result
	// or error was actually seen. Trace presence alone is not evidence that the
	// result came back to the caller.
	ResultObserved bool `json:"resultObserved,omitempty"`
	// ResultObservedFromTrace is true when the execution trace carried a result
	// that no tool result event matched. For outer-stream calls this is
	// diagnostic evidence only; for nested TraceOnly calls inside
	// StreamInner=false sub-agents it satisfies TrajectoryComplete.
	ResultObservedFromTrace bool `json:"resultObservedFromTrace,omitempty"`
	// TraceOnly is true when the call was discovered only from a nested
	// ExecutionTrace step (for example a Team member or AgentTool child running
	// with StreamInner=false) and never appeared in the outer event stream.
	TraceOnly bool `json:"traceOnly,omitempty"`
	// ResultInRequest reports whether a later request in this invocation
	// carries the tool result for this occurrence of the call.
	ResultInRequest bool `json:"resultInRequest,omitempty"`
	// RequestID scopes the call to the runner request that produced it.
	RequestID string `json:"requestId,omitempty"`
	// CallRequest is the number of captured requests at call time. Only a
	// request at or after this ordinal can prove the result was fed back.
	CallRequest int `json:"callRequest,omitempty"`
	// CallOccurrence counts this CallID from 1 within a run and invocation.
	// It lets a result close the correct call when the model reuses the ID.
	CallOccurrence int `json:"callOccurrence,omitempty"`
	// RunIndex scopes the call to one runner.Run inside a multi-run case.
	RunIndex     int    `json:"runIndex,omitempty"`
	StepIndex    int    `json:"stepIndex"`
	TurnIndex    int    `json:"turnIndex,omitempty"`
	Seq          int    `json:"seq,omitempty"`
	BatchSize    int    `json:"batchSize"`
	InvocationID string `json:"invocationId,omitempty"`
	Author       string `json:"author,omitempty"`
	DurationMs   int64  `json:"durationMs,omitempty"`
}

// TurnSnapshot captures per-turn isolation so multi-turn tests cannot mask an
// empty final turn with an earlier turn's answer.
type TurnSnapshot struct {
	Index        int     `json:"index"`
	Label        string  `json:"label,omitempty"`
	FinalAuthor  string  `json:"finalAuthor,omitempty"`
	FinalAnswer  string  `json:"finalAnswer,omitempty"`
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	TotalTokens  int     `json:"totalTokens"`
	TTFTMs       int64   `json:"ttftMs,omitempty"`
	TTFTObserved bool    `json:"ttftObserved,omitempty"`
	RequestCount int     `json:"requestCount"`
	TraceStatus  string  `json:"traceStatus,omitempty"`
	DurationS    float64 `json:"durationS,omitempty"`
}

// RequestRecord is one structured model request captured in BeforeModel.
// Unlike ProjectedRequests it is never silently truncated: Truncated marks
// cases whose request evidence cannot be trusted for negative assertions.
type RequestRecord struct {
	InvocationID     string                       `json:"invocationId,omitempty"`
	Run              string                       `json:"run,omitempty"`
	RunIndex         int                          `json:"runIndex,omitempty"`
	Turn             int                          `json:"turn"`
	Index            int                          `json:"index"`
	Stream           bool                         `json:"stream,omitempty"`
	Messages         []model.Message              `json:"messages"`
	ToolDeclarations map[string]*tool.Declaration `json:"toolDeclarations,omitempty"`
	StructuredOutput *model.StructuredOutput      `json:"structuredOutput,omitempty"`
	Truncated        bool                         `json:"truncated,omitempty"`
}

// RunSnapshot records one runner.Run observed by a single collector.
type RunSnapshot struct {
	Label                string         `json:"label,omitempty"`
	RequestID            string         `json:"requestId,omitempty"`
	Terminal             Terminal       `json:"terminal"`
	RunOutcome           string         `json:"runOutcome,omitempty"`
	CompletionCount      int            `json:"completionCount"`
	CompletionsWithError int            `json:"completionsWithError,omitempty"`
	ErrorMessages        []string       `json:"errorMessages,omitempty"`
	Steps                int            `json:"steps"`
	ToolCalls            int            `json:"toolCalls"`
	Requests             int            `json:"requests"`
	FinalAnswer          string         `json:"finalAnswer,omitempty"`
	FinalAuthor          string         `json:"finalAuthor,omitempty"`
	DurationS            float64        `json:"durationS,omitempty"`
	TrajectoryComplete   bool           `json:"trajectoryComplete"`
	Caller               *CallerSummary `json:"caller,omitempty"`
}

// CallerSummary records what the caller of Runner.Run actually observed for one
// run. It is attached with Collector.AttachStream.
type CallerSummary struct {
	EventCount      int      `json:"eventCount"`
	CompletionCount int      `json:"completionCount"`
	Terminal        Terminal `json:"terminal"`
	ErrorCount      int      `json:"errorCount,omitempty"`
	LastObject      string   `json:"lastObject,omitempty"`
	// DrainErr records that consuming the caller channel stopped before the
	// channel closed, so a missing completion is not mistaken for success.
	DrainErr string `json:"drainErr,omitempty"`
}

// TraceSnapshot is the normalized, redactable view consumed by assertions and
// reports.
type TraceSnapshot struct {
	RootSteps                  int              `json:"rootSteps"`
	TreeSteps                  int              `json:"treeSteps"`
	RootToolCalls              int              `json:"rootToolCalls"`
	TreeToolCalls              int              `json:"treeToolCalls"`
	ToolCalls                  []ToolCallRecord `json:"toolCalls,omitempty"`
	Turns                      []TurnSnapshot   `json:"turns,omitempty"`
	AuthorsSeen                []string         `json:"authorsSeen,omitempty"`
	FinalAuthor                string           `json:"finalAuthor,omitempty"`
	FinalAnswer                string           `json:"finalAnswer,omitempty"`
	StructuredOutputSeen       bool             `json:"structuredOutputSeen,omitempty"`
	StructuredOutput           any              `json:"structuredOutput,omitempty"`
	ResponseFormatSeen         bool             `json:"responseFormatSeen,omitempty"`
	RequestTools               [][]string       `json:"requestTools,omitempty"`
	GraphNodesExecuted         []string         `json:"graphNodesExecuted,omitempty"`
	SkillsLoaded               []string         `json:"skillsLoaded,omitempty"`
	ToolSearchCalls            []string         `json:"toolSearchCalls,omitempty"`
	ProjectedRequests          []string         `json:"projectedRequests,omitempty"`
	ProjectedRequestsTruncated bool             `json:"projectedRequestsTruncated,omitempty"`
	Requests                   []RequestRecord  `json:"requests,omitempty"`
	Terminal                   Terminal         `json:"terminal,omitempty"`
	RunOutcome                 string           `json:"runOutcome,omitempty"`
	Stream                     bool             `json:"stream,omitempty"`
	StreamObserved             bool             `json:"streamObserved,omitempty"`
	CallerDrainErr             string           `json:"callerDrainErr,omitempty"`
	CompletionCount            int              `json:"completionCount,omitempty"`
	CompletionsWithError       int              `json:"completionsWithError,omitempty"`
	ErrorMessages              []string         `json:"errorMessages,omitempty"`
	Runs                       []RunSnapshot    `json:"runs,omitempty"`
	CallerEvents               []EventRecord    `json:"callerEvents,omitempty"`
	TrajectoryComplete         bool             `json:"trajectoryComplete"`
	InputTokens                int              `json:"inputTokens"`
	OutputTokens               int              `json:"outputTokens"`
	CachedTokens               int              `json:"cachedTokens,omitempty"`
	ReasoningTokens            int              `json:"reasoningTokens,omitempty"`
	TotalTokens                int              `json:"totalTokens"`
	TTFTMs                     int64            `json:"ttftMs,omitempty"`
	TTFTObserved               bool             `json:"ttftObserved,omitempty"`
	InferenceDurationS         float64          `json:"inferenceDurationS,omitempty"`
	CaseDurationS              float64          `json:"caseDurationS,omitempty"`
}

// TrialResult is the atomic artifact written for one case trial.
type TrialResult struct {
	SchemaVersion int `json:"schemaVersion"`
	// RunID identifies the quickeval execution that produced this trial.
	// Reconcile requires it to match the plan's RunID. An empty RunID
	// matches only a plan whose RunID is also empty.
	RunID           string            `json:"runID,omitempty"`
	Case            CaseSpec          `json:"case"`
	Model           string            `json:"model"`
	ModelParams     ModelParams       `json:"modelParams"`
	FrameworkCommit string            `json:"frameworkCommit,omitempty"`
	Trial           int               `json:"trial"`
	Status          Status            `json:"status"`
	ErrorMessage    string            `json:"errorMessage,omitempty"`
	Assertions      []AssertionResult `json:"assertions"`
	Trace           TraceSnapshot     `json:"trace"`
	StartedAt       time.Time         `json:"startedAt"`
	EndedAt         time.Time         `json:"endedAt"`
}

// Check turns a trace into hard assertions.
type Check func(*TraceSnapshot) []AssertionResult

// CaseFunc runs a procedural scenario. It must use run.RunOptions() on
// runner.Run so the collector observes the actual agent path.
//
// The *testing.T is the per-trial subtest, so fixtures created inside the case
// (runners, sessions, temp dirs) are released as soon as that trial ends instead
// of accumulating until every trial of the case has finished.
type CaseFunc func(*testing.T, context.Context, *CaseContext) error

// CaseContext is passed to a case function.
type CaseContext struct {
	Collector  *Collector
	Trial      int
	Spec       CaseSpec
	Ctx        context.Context
	assertions []AssertionResult
	merged     *TraceSnapshot
}

// UseSnapshot registers merged evidence for the case-level assertions and the
// trial artifact. Multi-run cases must call it after combining their per-run
// collectors; otherwise only the default collector is recorded.
func (c *CaseContext) UseSnapshot(snap TraceSnapshot) {
	c.merged = &snap
}

// RunOptions returns the run options for the case's default collector.
func (c *CaseContext) RunOptions() []agent.RunOption {
	return c.Collector.RunOptions()
}

// Consume reads the caller event stream and attaches it to the default
// collector.
func (c *CaseContext) Consume(events <-chan *event.Event) *Stream {
	return c.Collector.ConsumeContext(c.Ctx, events)
}

// NewRun creates an isolated collector for one runner.Run and returns the run
// options that attach it. Multi-run cases (concurrent isolation, per-run
// terminal states) must use one collector per run so concurrent runs cannot
// mix their evidence.
func (c *CaseContext) NewRun(label string) (*Collector, []agent.RunOption, error) {
	collector, err := NewCollectorWithLabel(c.Spec.ID, label)
	if err != nil {
		return nil, nil, fmt.Errorf("create collector for run %q: %w", label, err)
	}
	return collector, collector.RunOptions(), nil
}

// Assert records a runtime process assertion during CaseFunc execution so
// intermediate invariants appear in the trial artifact and fail with
// StatusFailed rather than StatusInfraError.
func (c *CaseContext) Assert(a AssertionResult) {
	if c == nil {
		return
	}
	c.assertions = append(c.assertions, a)
}

// EvalCasePlan describes one trial executed through the repository's official
// evaluation.New + evaluator.Evaluate API with Collector attached via
// BeforeInferenceCase. Setup runs before the Solve Rate timer starts.
type EvalCasePlan struct {
	AppName         string
	UserID          string
	Runner          runner.Runner
	Prompts         []string
	InitialState    map[string]any
	RunOptions      []agent.RunOption
	CaptureRequests bool
	// OnBeforeCase is invoked inside BeforeInferenceCase with the generated
	// sessionID right before inference starts (e.g. to seed session state).
	OnBeforeCase func(ctx context.Context, sessionID string) error
	// PostCheck runs after evaluation.Evaluate completes and receives both the
	// Collector snapshot and the evaluation result (including SessionID).
	PostCheck func(ctx context.Context, snap *TraceSnapshot, outcome *EvalOutcome) []AssertionResult
	// Cleanup runs after each trial completes.
	Cleanup func()
}

// EvalOutcome carries the repository evaluation output for one RunEvalCase trial.
type EvalOutcome struct {
	AppName    string
	UserID     string
	SessionID  string
	EvalResult *evaluation.EvaluationResult
}

// EvalCaseSetup builds an EvalCasePlan for one trial before the Solve Rate
// timer begins. Use it for fixture setup such as knowledge base indexing.
// The *testing.T is the per-trial subtest so fixture cleanup is trial-scoped.
type EvalCaseSetup func(*testing.T, context.Context, int) (*EvalCasePlan, error)
