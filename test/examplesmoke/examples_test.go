//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package examplesmoke

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	live          = flag.Bool("smoke-live", false, "also run examples that call a live chat model")
	depsEnabled   = flag.Bool("smoke-deps", false, "also run examples that require external DB/vectorstore services (see each example README)")
	groupFilter   = flag.String("smoke-group", "", "run only scenarios matching this comma-separated group list")
	envFile       = flag.String("smoke-env", "", "read chat and embedding settings from this file instead of the environment")
	modelOverride = flag.String("smoke-model", "", "override MODEL_NAME for live examples")
	inventory     = flag.Bool("smoke-inventory", false, "print every discovered Go example and its registered scenarios")
	smokeTrace    = flag.Bool("smoke-trace", false, "log recorded proxy exchange summaries even when live scenarios pass")
	reportOut     = flag.String("smoke-out", "", "directory to write summary report artifacts (report.txt, job-summary.md, summary.json; default: EXAMPLESMOKE_OUT)")
)

type scenario struct {
	name    string
	group   string
	entries []string
	live    bool
	deps    bool
	run     func(*testing.T, fixture)
}

var scenarios = []scenario{
	// Pure non-LLM scenarios (examples themselves do not call any model; always run).
	{"graph_join", "graph", []string{"graph/join_edge"}, false, false, graphJoin},
	{"graph_dot_file", "graph", []string{"graph/visualization"}, false, false, graphDOT},
	{"tool_result_format", "tool", []string{"toolresultformat"}, false, false, toolResultFormat},
	{"plugin_tool_loop_warning", "plugin", []string{"plugin/toolloopwarning"}, false, false, pluginToolLoopWarning},
	{"managed_runner", "control", []string{"managedrunner"}, false, false, managedRunner},
	{"graph_checkpoint", "graph", []string{"graph/checkpoint"}, false, false, graphCheckpoint},
	{"graph_dag_engine", "graph", []string{"graph/dag_engine"}, false, false, graphDAGEngine},
	{"graph_nodecache", "graph", []string{"graph/nodecache"}, false, false, graphNodeCache},
	{"graph_static_interrupt", "graph", []string{"graph/static_interrupt"}, false, false, graphStaticInterrupt},
	{"graph_time_travel", "graph", []string{"graph/time_travel_edit_state"}, false, false, graphTimeTravel},
	{"graph_stream_mode", "graph", []string{"graph/stream_mode"}, false, false, graphStreamMode},
	{"graph_multiends", "graph", []string{"graph/multiends"}, false, false, graphMultiEnds},
	{"graph_agent_state_handoff", "graph", []string{"graph/agent_state_handoff"}, false, false, graphAgentStateHandoff},
	{"graph_execution_trace", "graph", []string{"graph/execution_trace"}, false, false, graphExecutionTrace},
	{"graph_call_options_gen_cfg", "graph", []string{"graph/call_options_generation_config"}, false, false, graphCallOptionsGenCfg},
	{"plugin_error_message", "plugin", []string{"plugin/errormessage"}, false, false, pluginErrorMessage},
	{"plugin_identity", "plugin", []string{"plugin/identity"}, false, false, pluginIdentity},
	{"session_externalization", "session", []string{"session/externalization"}, false, false, sessionExternalization},
	{"task_run", "control", []string{"taskrun"}, false, false, taskRunExample},
	{"skill_load_mode", "skill", []string{"skillloadmode"}, false, false, skillLoadMode},
	{"skill_tool_profile", "skill", []string{"skilltoolprofile"}, false, false, skillToolProfile},
	{"knowledge_chunking", "knowledge", []string{"knowledge/chunking/cmd"}, false, false, knowledgeChunking},
	{"a2a_error_handling", "protocol", []string{"a2aagent/error_handling"}, false, false, a2aErrorHandling},

	// Live Batch 1: core oneshot/interactive/protocol examples (all via recording proxy -> real LLM).
	{"tool_retry", "tool", []string{"llmagent_tool_call_retry"}, true, false, toolRetry},
	{"tool_filter", "tool", []string{"toolfilter"}, true, false, toolFilter},
	{"artifact_save_load", "artifact", []string{"artifact/savetext"}, true, false, artifactSaveLoad},
	{"compaction_recovery", "session", []string{"context_compaction_recovery"}, true, false, compactionRecovery},
	{"steer", "control", []string{"steer"}, true, false, steerExample},
	{"evaluation_local", "evaluation", []string{"evaluation/local"}, true, false, evaluationLocal},
	{"knowledge_batch_embedding", "knowledge", []string{"knowledge/features/batch-embedding"}, true, false, knowledgeBatchEmbedding},
	{"todo", "control", []string{"todo"}, true, false, todoExample},
	{"a2a_roundtrip", "protocol", []string{"a2aagent/v1/server", "a2aagent/v1/client"}, true, false, a2aRoundtrip},

	// Live Batch 2: independent sub-modules and multi-process protocols.
	{"responses_tools", "model", []string{"openairesponses/tools"}, true, false, responsesTools},
	{"session_simple", "session", []string{"session/simple"}, true, false, sessionSimple},
	{"memory_simple", "memory", []string{"memory/simple"}, true, false, memorySimple},
	{"skill_run", "skill", []string{"skillrun"}, true, false, skillRunExample},
	{"graph_mcptool", "protocol", []string{"graph/mcptool", "graph/mcptool/stdioserver"}, true, false, graphMCPTool},
	{"agui_roundtrip", "protocol", []string{"agui/server/default", "agui/client/raw"}, true, false, aguiRoundtrip},

	// Live Batch 3: core interactive, safety, failover, summary, and multi-agent examples.
	{"runner_quickstart", "core", []string{"runner"}, true, false, runnerQuickstart},
	{"structured_output", "model", []string{"structuredoutput"}, true, false, structuredOutput},
	{"model_failover", "model", []string{"model/failover"}, true, false, modelFailover},
	{"tool_policy", "safety", []string{"toolpolicy"}, true, false, toolPolicy},
	{"tool_interrupt", "tool", []string{"toolinterrupt"}, true, false, toolInterrupt},
	{"summary", "session", []string{"summary"}, true, false, summaryExample},
	{"transfer", "multiagent", []string{"transfer"}, true, false, transferExample},
	{"team_coord", "multiagent", []string{"team/coord"}, true, false, teamCoord},
	{"guardrail_approval", "safety", []string{"guardrail/approval"}, true, false, guardrailApproval},

	// Live Batch 4: curated oneshot live examples (evaluation, knowledge, plugins, skills, session).
	{"eval_inmemory", "evaluation", []string{"evaluation/inmemory"}, true, false, evalInMemory},
	{"eval_tool_trajectory", "evaluation", []string{"evaluation/tooltrajectory"}, true, false, evalToolTrajectory},
	{"eval_tool_mock", "evaluation", []string{"evaluation/toolmock"}, true, false, evalToolMock},
	{"eval_metric_extension", "evaluation", []string{"evaluation/metricextension"}, true, false, evalMetricExtension},
	{"eval_rouge", "evaluation", []string{"evaluation/rouge"}, true, false, evalRouge},
	{"knowledge_file_source", "knowledge", []string{"knowledge/sources/file-source"}, true, false, knowledgeFileSource},
	{"knowledge_agentic_filter", "knowledge", []string{"knowledge/features/agentic-filter"}, true, false, knowledgeAgenticFilter},
	{"plugin_message_merger", "plugin", []string{"plugin/messagemerger"}, true, false, pluginMessageMerger},
	{"prompt_late_context", "control", []string{"prompt/late_context_messages"}, true, false, promptLateContext},
	{"skill_isolation", "skill", []string{"skillisolation"}, true, false, skillIsolation},
	{"tool_call_id", "tool", []string{"toolcallid"}, true, false, toolCallIDExample},
	{"session_hook", "session", []string{"session/hook"}, true, false, sessionHook},
	{"session_event_limit", "session", []string{"session/eventlimit"}, true, false, sessionEventLimit},

	// Live Batch 5: curated interactive live examples.
	{"agent_tool", "multiagent", []string{"agenttool"}, true, false, agentToolExample},
	{"multiagent_chain", "multiagent", []string{"multiagent/chain"}, true, false, multiAgentChain},
	{"multiagent_parallel", "multiagent", []string{"multiagent/parallel"}, true, false, multiAgentParallel},
	{"multiagent_cycle", "multiagent", []string{"multiagent/cycle"}, true, false, multiAgentCycle},
	{"team_swarm", "multiagent", []string{"team/swarm"}, true, false, teamSwarm},
	{"dynamic_workflow_basic", "multiagent", []string{"dynamicworkflow/basic"}, true, false, dynamicWorkflowBasic},
	{"output_key", "control", []string{"outputkey"}, true, false, outputKeyExample},
	{"output_schema", "model", []string{"outputschema"}, true, false, outputSchemaExample},
	{"placeholder", "control", []string{"placeholder"}, true, false, placeholderExample},
	{"time_aware", "control", []string{"timeaware"}, true, false, timeAwareExample},
	{"user_message_rewriter", "control", []string{"usermessagerewriter"}, true, false, userMessageRewriterExample},
	{"goal_extension", "control", []string{"goal"}, true, false, goalExtensionExample},
	{"todo_enforcer", "control", []string{"todoenforcer"}, true, false, todoEnforcerExample},
	{"memory_auto", "memory", []string{"memory/auto"}, true, false, memoryAutoExample},
	{"guardrail_prompt_injection", "safety", []string{"guardrail/promptinjection"}, true, false, guardrailPromptInjection},

	// External DB / VectorStore scenarios (require -smoke-live -smoke-deps + matching services).
	{"eval_mysql", "deps", []string{"evaluation/mysql"}, true, true, evalMySQL},
	{"session_mysql", "deps", []string{"session/simple"}, true, true, sessionMySQL},
	{"session_redis", "deps", []string{"session/simple"}, true, true, sessionRedis},
	{"memory_redis", "deps", []string{"memory/simple"}, true, true, memoryRedis},
	{"knowledge_chroma", "deps", []string{"knowledge/vectorstores/chroma"}, true, true, knowledgeChroma},
	{"knowledge_pgvector", "deps", []string{"knowledge/sources/file-source"}, true, true, knowledgePGVector},
	{"knowledge_elasticsearch", "deps", []string{"knowledge/vectorstores/elasticsearch"}, true, true, knowledgeElasticsearch},
	{"knowledge_clickhouse", "deps", []string{"knowledge/vectorstores/clickhouse"}, false, true, knowledgeClickHouse},

	// Protocol / server gap-fill scenarios.
	{"openai_server_roundtrip", "protocol", []string{"openaiserver"}, true, false, openaiServerRoundtrip},
	{"openapi_tool_roundtrip", "protocol", []string{"openapitool/mockserver", "openapitool"}, true, false, openapiToolRoundtrip},
	{"trpc_agent_roundtrip", "protocol", []string{"trpcagent/server", "trpcagent/client"}, true, false, trpcAgentRoundtrip},
	{"acp_server_clientfiles", "protocol", []string{"acpserver/clientfiles/server", "acpserver/clientfiles/client"}, true, false, acpServerClientFiles},

	// Standalone capability gap-fill scenarios.
	{"callbacks", "plugin", []string{"callbacks"}, true, false, callbacksExample},
	{"mcp_broker_basic", "protocol", []string{"mcpbroker/basic", "mcpbroker/basic/stdioserver"}, true, false, mcpBrokerBasic},
	{"tool_pipe_interactive", "tool", []string{"toolpipe/interactive"}, true, false, toolPipeInteractive},
	{"human_in_loop", "control", []string{"humaninloop"}, true, false, humanInLoopExample},
	{"dynamic_agent_tool", "multiagent", []string{"dynamicagenttool"}, true, false, dynamicAgentToolExample},
	{"custom_agent", "control", []string{"customagent"}, true, false, customAgentExample},
	{"run_with_messages", "control", []string{"runwithmessages"}, true, false, runWithMessagesExample},
	{"react", "control", []string{"react"}, true, false, reactExample},
	{"ralph_loop", "control", []string{"ralphloop"}, true, false, ralphLoopExample},
	{"workspace_io", "skill", []string{"workspace_io"}, true, false, workspaceIOExample},
	{"guardrail_unsafe_intent", "safety", []string{"guardrail/unsafeintent"}, true, false, guardrailUnsafeIntent},
	{"session_append_event", "session", []string{"session/appendevent"}, true, false, sessionAppendEvent},
}

type fixture struct {
	binaries          map[string]string
	dir               string
	chat              map[string]string
	embedding         map[string]string
	upstreamChat      map[string]string
	upstreamEmbedding map[string]string
	proxy             *recordingProxy
	capture           *scenarioCapture
}

type cachedBuild struct {
	once sync.Once
	bin  string
	out  []byte
	err  error
}

var (
	buildCacheDir string
	buildCacheMu  sync.Mutex
	buildCacheMap = map[string]*cachedBuild{}
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "examplesmoke-bins-*")
	if err == nil {
		buildCacheDir = dir
	}
	code := m.Run()
	if buildCacheDir != "" {
		_ = os.RemoveAll(buildCacheDir)
	}
	os.Exit(code)
}

func buildExampleBinary(t *testing.T, entry string, capture *scenarioCapture) string {
	t.Helper()
	buildCacheMu.Lock()
	cb := buildCacheMap[entry]
	if cb == nil {
		cb = &cachedBuild{}
		buildCacheMap[entry] = cb
	}
	buildCacheMu.Unlock()

	cb.once.Do(func() {
		if buildCacheDir == "" {
			cb.err = fmt.Errorf("temporary build directory is unavailable")
			return
		}
		safe := strings.ReplaceAll(entry, "/", "_")
		bin := filepath.Join(buildCacheDir, safe)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", bin, ".")
		cmd.Dir = filepath.Join("..", "..", "examples", entry)
		cb.out, cb.err = cmd.CombinedOutput()
		cb.bin = bin
	})
	if cb.err != nil {
		capture.recordError(fmt.Sprintf("build %s: %v", entry, cb.err), false)
		capture.recordOutput(redactSensitive(string(cb.out)))
		t.Fatalf("build %s: %v\n%s", entry, cb.err, string(cb.out))
	}
	return cb.bin
}

func parseGroupFilter(raw string) (map[string]bool, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	known := make(map[string]bool)
	for _, s := range scenarios {
		known[s.group] = true
	}
	selected := make(map[string]bool)
	for _, item := range strings.Split(raw, ",") {
		group := strings.TrimSpace(item)
		if !known[group] {
			return nil, fmt.Errorf("unknown -smoke-group %q (valid groups: %s)", group, strings.Join(slices.Sorted(maps.Keys(known)), ", "))
		}
		selected[group] = true
	}
	return selected, nil
}

func TestExamples(t *testing.T) {
	groups, err := parseGroupFilter(*groupFilter)
	if err != nil {
		t.Fatal(err)
	}
	var reportCollector smokeReportCollector
	t.Cleanup(func() {
		report := reportCollector.build(time.Now().UTC())
		if report.Total == 0 {
			return
		}
		text := renderSmokeText(report)
		outDir := resolveSmokeOutDir(*reportOut)
		if outDir != "" {
			if err := writeSmokeReports(outDir, report, text); err != nil {
				t.Errorf("write examplesmoke reports to %s: %v", outDir, err)
			}
		}
		fmt.Print(text)
		if outDir != "" {
			fmt.Printf("\nArtifacts: %s\n", outDir)
			fmt.Printf("Reports: %s, %s, %s\n", smokeReportTextName, smokeJobSummaryName, smokeSummaryJSONName)
		}
	})

	for _, s := range scenarios {
		s := s
		passed := t.Run(s.name, func(t *testing.T) {
			if groups != nil && !groups[s.group] {
				t.Skipf("group %q filtered out by -smoke-group=%q", s.group, *groupFilter)
			}
			startedAt := time.Now()
			f := fixture{
				binaries: map[string]string{},
				dir:      t.TempDir(),
				capture:  &scenarioCapture{},
			}
			// Register report recording first so it runs last in LIFO cleanup
			// order, after proxy shutdown and any scenario failure/skip hooks.
			t.Cleanup(func() {
				endedAt := time.Now()
				timedOut, errMsg, lastOut, skipReason := f.capture.snapshot()
				status := smokeStatusPassed
				switch {
				case t.Skipped():
					status = smokeStatusSkipped
				case t.Failed() && timedOut:
					status = smokeStatusTimeout
				case t.Failed():
					status = smokeStatusFailed
				}
				modelName, proxyCalls, toolSteps, finalAnswer, proxySummary := extractProxyEvidence(f.proxy)
				if modelName == "" {
					if !s.live {
						modelName = string(smokeModeOffline)
					} else if m := strings.TrimSpace(f.upstreamChat["MODEL_NAME"]); m != "" {
						modelName = m
					}
				}
				if (status == smokeStatusFailed || status == smokeStatusTimeout) && errMsg == "" {
					errMsg = "scenario assertion failed (see go test -v output for details)"
				}
				dur := endedAt.Sub(startedAt).Seconds()
				if status == smokeStatusSkipped {
					dur = 0
				}
				reportCollector.record(smokeScenarioResult{
					Name:         s.name,
					Group:        s.group,
					Mode:         scenarioMode(s),
					Entries:      append([]string(nil), s.entries...),
					Status:       status,
					SkipReason:   skipReason,
					Model:        modelName,
					DurationS:    dur,
					ProxyCalls:   proxyCalls,
					ToolCalls:    toolSteps,
					FinalAnswer:  finalAnswer,
					ErrorMessage: errMsg,
					ProxySummary: proxySummary,
					OutputTail:   lastOut,
					StartedAt:    startedAt,
					EndedAt:      endedAt,
				})
			})
			if s.deps && !*depsEnabled {
				f.capture.recordSkip("deps_disabled")
				t.Skip("external dependency services disabled; enable -smoke-deps")
			}
			if s.live {
				if !*live {
					f.capture.recordSkip("live_disabled")
					t.Skip("live model disabled; enable -smoke-live")
				}
				var err error
				f.upstreamChat, err = chatSettings(*envFile, *modelOverride)
				if err != nil {
					f.capture.recordError(err.Error(), false)
					t.Fatal(err)
				}
				f.upstreamEmbedding, err = embeddingSettings(*envFile, f.upstreamChat)
				if err != nil {
					f.capture.recordError(err.Error(), false)
					t.Fatal(err)
				}
				// Route every live scenario transparently through the recording proxy
				// to the real upstream model/embedding gateways.
				f.proxy = startRecordingProxy(t, f.upstreamChat, f.upstreamEmbedding)
				proxyEnv := f.proxy.Env(f.upstreamChat["MODEL_NAME"])
				f.chat = proxyEnv
				f.embedding = proxyEnv
				t.Cleanup(func() {
					if f.proxy != nil && (t.Failed() || *smokeTrace) {
						f.proxy.WaitIdle()
						t.Log(f.proxy.Summary())
					}
				})
			}
			for _, entry := range s.entries {
				f.binaries[entry] = buildExampleBinary(t, entry, f.capture)
			}
			s.run(t, f)
		})
		reportCollector.downgradeIfSubtestFailed(s.name, passed)
	}
}

func (f fixture) command(ctx context.Context, entry string, args ...string) *exec.Cmd {
	return f.commandWith(ctx, entry, f.dir, nil, args...)
}

func (f fixture) commandWith(ctx context.Context, entry, workDir string, envOverrides map[string]string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, f.binaries[entry], args...)
	cmd.Dir = workDir
	merged := make(map[string]string, len(f.chat)+len(envOverrides))
	for k, v := range f.chat {
		merged[k] = v
	}
	for k, v := range envOverrides {
		merged[k] = v
	}
	base := cmd.Environ()
	outEnv := make([]string, 0, len(base)+len(merged))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, overridden := merged[k]; overridden {
			continue
		}
		outEnv = append(outEnv, kv)
	}
	for k, v := range merged {
		if v != "" {
			outEnv = append(outEnv, k+"="+v)
		}
	}
	cmd.Env = outEnv
	return cmd
}

func (f fixture) execute(t *testing.T, entry, stdin string, args ...string) string {
	t.Helper()
	return f.executeWith(t, entry, f.dir, nil, stdin, args...)
}

func (f fixture) executeWith(t *testing.T, entry, workDir string, envOverrides map[string]string, stdin string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := f.commandWith(ctx, entry, workDir, envOverrides, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	diag := f.diagnostic(out)
	f.capture.recordOutput(diag)
	if ctx.Err() != nil {
		f.capture.recordError(fmt.Sprintf("run %s: %v", entry, ctx.Err()), true)
		t.Fatalf("run %s: %v\n%s", entry, ctx.Err(), diag)
	}
	if err != nil {
		f.capture.recordError(fmt.Sprintf("run %s: %v", entry, err), false)
		t.Fatalf("run %s: %v\n%s", entry, err, diag)
	}
	return string(out)
}

// lockedBuffer is an io.Writer that can be read concurrently while a child
// process is still writing to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// waitForOutput polls the live child output until pred is satisfied or the
// timeout elapses.
func waitForOutput(ctx context.Context, timeout time.Duration, output func() string, pred func(string) bool) error {
	deadline := time.Now().Add(timeout)
	for {
		if pred(output()) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// executeInteractive runs an example with a live stdin pipe so the test can
// synchronize follow-up CLI commands with recorded proxy exchanges and the
// child's live stdout (e.g. waiting for async memory extraction to complete or
// for a checkpoint ID to be printed).
func (f fixture) executeInteractive(t *testing.T, entry, workDir string, envOverrides map[string]string, driver func(ctx context.Context, stdin io.Writer, output func() string) error, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := f.commandWith(ctx, entry, workDir, envOverrides, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("open stdin for %s: %v", entry, err)
	}
	var out lockedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		t.Fatalf("start %s: %v", entry, err)
	}

	driverCtx, stopDriver := context.WithCancel(ctx)
	defer stopDriver()
	driverErrCh := make(chan error, 1)
	go func() {
		err := driver(driverCtx, stdin, out.String)
		_ = stdin.Close()
		driverErrCh <- err
	}()

	waitErr := cmd.Wait()
	// Unblock the driver if the child exited before it finished waiting.
	stopDriver()
	driverErr := <-driverErrCh
	if ctx.Err() != nil {
		t.Fatalf("run %s: %v\n%s", entry, ctx.Err(), f.diagnostic(out.Bytes()))
	}
	if driverErr != nil {
		t.Fatalf("drive %s: %v\n%s", entry, driverErr, f.diagnostic(out.Bytes()))
	}
	if waitErr != nil {
		t.Fatalf("run %s: %v\n%s", entry, waitErr, f.diagnostic(out.Bytes()))
	}
	return out.String()
}

func (f fixture) exampleDir(t *testing.T, entry string) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "examples", entry))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func (f fixture) requireProxyOK(t *testing.T) {
	t.Helper()
	if f.proxy == nil {
		return
	}
	f.proxy.WaitIdle()
	if !f.proxy.AllHTTP2xx() {
		f.capture.recordError("upstream model HTTP request returned non-2xx status", false)
		t.Fatalf("expected all upstream model HTTP requests to succeed (2xx):\n%s", f.proxy.Summary())
	}
}

func requireTCPService(t *testing.T, name, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("required external service %s (%s) is unreachable (%v); start it as described in the corresponding example README first", name, addr, err)
	}
	_ = conn.Close()
}

func randomSmokeToken(t *testing.T, prefix string) string {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	return prefix + "-" + strings.ToUpper(hex.EncodeToString(buf[:]))
}

func reserveLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// requireFreeAddr fails fast when a fixed example port is already taken, so a
// readiness probe cannot be satisfied by an unrelated local service.
func requireFreeAddr(t *testing.T, addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("required address %s is already in use: %v", addr, err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("release required address %s: %v", addr, err)
	}
}

func (f fixture) startTCPServer(t *testing.T, entry, addr string, args ...string) (stop func()) {
	t.Helper()
	requireFreeAddr(t, addr)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	cmd := f.command(ctx, entry, args...)
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	var serverErr error
	go func() {
		serverErr = cmd.Wait()
		close(done)
	}()
	stopped := false
	cleanup := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		<-done
		if t.Failed() {
			t.Log(f.diagnostic(logBuf.Bytes()))
		}
	}
	t.Cleanup(cleanup)

	readyCtx, stopReady := context.WithTimeout(ctx, 20*time.Second)
	defer stopReady()
	for {
		select {
		case <-done:
			diag := f.diagnostic(logBuf.Bytes())
			f.capture.recordOutput(diag)
			f.capture.recordError(fmt.Sprintf("%s exited during startup: %v", entry, serverErr), false)
			t.Fatalf("%s exited during startup: %v\n%s", entry, serverErr, diag)
		case <-readyCtx.Done():
			cleanup()
			diag := f.diagnostic(logBuf.Bytes())
			f.capture.recordOutput(diag)
			f.capture.recordError(fmt.Sprintf("%s readiness on %s: %v", entry, addr, readyCtx.Err()), true)
			t.Fatalf("%s readiness on %s: %v\n%s", entry, addr, readyCtx.Err(), diag)
		case <-time.After(50 * time.Millisecond):
		}
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return cleanup
		}
	}
}

func (f fixture) diagnostic(out []byte) string {
	s := redactSensitive(string(out),
		f.chat["OPENAI_API_KEY"],
		f.embedding["OPENAI_API_KEY"],
		f.upstreamChat["OPENAI_API_KEY"],
		f.upstreamEmbedding["OPENAI_API_KEY"],
	)
	r := []rune(s)
	if len(r) > 3000 {
		r = r[len(r)-3000:]
	}
	return string(r)
}

// redactSensitive masks model credentials and database DSNs that examples may
// echo back in diagnostics.
func redactSensitive(s string, extra ...string) string {
	secrets := append([]string{}, extra...)
	secrets = append(secrets,
		os.Getenv("OPENAI_API_KEY"),
		os.Getenv("OPENAI_EMBEDDING_API_KEY"),
		os.Getenv("CHROMA_API_KEY"),
		os.Getenv("ELASTICSEARCH_API_KEY"),
		os.Getenv("MYSQL_PASSWORD"),
		os.Getenv("MYSQL_PWD"),
		mysqlDSN(),
		os.Getenv("CLICKHOUSE_DSN"),
	)
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}

func parseEnvFile(path string, keys []string, allowDuplicate map[string]bool) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		k = strings.TrimSpace(k)
		if !ok || !slices.Contains(keys, k) {
			continue
		}
		if _, seen := values[k]; seen && !allowDuplicate[k] {
			return nil, fmt.Errorf("%s:%d: duplicate %s (use -smoke-model to select a chat model for duplicate MODEL_NAME)", path, i+1, k)
		}
		v = strings.TrimSpace(v)
		if len(v) > 0 && (v[0] == '\'' || v[0] == '"') {
			if len(v) < 2 || v[len(v)-1] != v[0] {
				return nil, fmt.Errorf("%s:%d: unmatched quote for %s", path, i+1, k)
			}
			v = v[1 : len(v)-1]
		}
		values[k] = v
	}
	return values, nil
}

// File mode uses the endpoint and credential from the same configuration.
func chatSettings(path, override string) (map[string]string, error) {
	keys := []string{"MODEL_NAME", "OPENAI_API_KEY", "OPENAI_BASE_URL"}
	values := map[string]string{}
	if path == "" {
		for _, k := range keys {
			values[k] = os.Getenv(k)
		}
	} else {
		allowDup := map[string]bool{}
		if override != "" {
			allowDup["MODEL_NAME"] = true
		}
		var err error
		values, err = parseEnvFile(path, keys, allowDup)
		if err != nil {
			return nil, err
		}
	}
	if values["OPENAI_BASE_URL"] == "" {
		values["OPENAI_BASE_URL"] = "https://api.openai.com/v1"
	}
	if override != "" {
		values["MODEL_NAME"] = override
	}
	var missing []string
	for _, k := range keys[:2] {
		if strings.TrimSpace(values[k]) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("live examples require %s", strings.Join(missing, ", "))
	}
	return values, nil
}

func embeddingSettings(path string, chat map[string]string) (map[string]string, error) {
	keys := []string{"OPENAI_EMBEDDING_API_KEY", "OPENAI_EMBEDDING_BASE_URL", "OPENAI_EMBEDDING_MODEL"}
	raw := map[string]string{}
	if path == "" {
		for _, k := range keys {
			raw[k] = os.Getenv(k)
		}
	} else {
		var err error
		raw, err = parseEnvFile(path, keys, map[string]bool{})
		if err != nil {
			return nil, err
		}
	}
	out := map[string]string{
		"OPENAI_BASE_URL":      chat["OPENAI_BASE_URL"],
		"EMBEDDING_MODEL_NAME": "text-embedding-3-small",
	}
	if v := strings.TrimSpace(raw["OPENAI_EMBEDDING_BASE_URL"]); v != "" {
		out["OPENAI_BASE_URL"] = v
		out["OPENAI_EMBEDDING_BASE_URL"] = v
	}
	if v := strings.TrimSpace(raw["OPENAI_EMBEDDING_API_KEY"]); v != "" {
		out["OPENAI_API_KEY"] = v
		out["OPENAI_EMBEDDING_API_KEY"] = v
	} else if out["OPENAI_BASE_URL"] == chat["OPENAI_BASE_URL"] {
		// Only the same gateway may inherit the chat credential.
		out["OPENAI_API_KEY"] = chat["OPENAI_API_KEY"]
	}
	if v := strings.TrimSpace(raw["OPENAI_EMBEDDING_MODEL"]); v != "" {
		out["EMBEDDING_MODEL_NAME"] = v
		out["OPENAI_EMBEDDING_MODEL"] = v
	}
	return out, nil
}
