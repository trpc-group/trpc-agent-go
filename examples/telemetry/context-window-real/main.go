//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package main demonstrates context window observability end to end with a
// real model provider. Unlike the offline context-window example, it exercises
// the whole feature set of the context window usage branch:
//
//   - tools coming from functions, MCP-like tools, plugin tools, knowledge
//     tools and a real sub-agent (tool origin classification)
//   - skills (overview + loaded) with the full skill tool profile
//   - global rules, instruction, identity, current time, planning, post-tool
//     prompt and on-demand session prompts
//   - plugin and model-callback injected context
//   - context compaction (historical + oversized tool results)
//   - provider-side token tailoring
//   - provider usage alignment (input token delta, window ratio)
//   - LLM call limit finalization
//
// It records OpenTelemetry spans and metrics in memory, exports the raw data
// as JSON and prints a summary. Run it with:
//
//	DEMO_API_KEY=... go run ./telemetry/context-window-real \
//	  -out ../context-window-real-data.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	localexec "trpc.group/trpc-go/trpc-agent-go/codeexecutor/local"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/planner/react"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	ametric "trpc.group/trpc-go/trpc-agent-go/telemetry/metric"
	atrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	appName      = "context-window-real-demo"
	agentName    = "support-coordinator"
	subAgentName = "ticket-specialist"
	userID       = "demo-user"
	sessionID    = "cw-real-session"

	limitAppName = "context-window-call-limit-demo"
	limitAgent   = "call-limit-agent"
	limitSession = "cw-limit-session"

	defaultModelName      = "deepseek-v4-flash"
	defaultContextWindow  = 32000
	defaultMaxInputTokens = 12000
	compactionHistMax     = 512
	compactionOversizeMax = 2200
	maxOutputTokens       = 1500
	fillerPairs           = 48
	seedInvocationID      = "seed-invocation"
	seedPayloadRepeat     = 30
	logPayloadTargetChars = 16000
)

const (
	policyReminder  = "【合规插件】不得泄露客户手机号、邮箱与完整地址；回答必须包含“风险等级”与“下一步”。"
	callbackNote    = "【回调注入】当前环境为 staging，请在回答中标注环境。"
	postToolPrompt  = "【工具后提示】工具结果已返回。请基于结果继续，不要重复调用只读工具；信息足够时直接给出结论。"
	limitFinalize   = "【调用上限】已达到 LLM 调用上限，请基于已有工具结果直接给出最终回答，不要再调用工具。"
	globalRule      = "【全局规则】禁止编造客户信息；回答必须引用工具返回的证据；涉及个人敏感信息时只保留脱敏内容。"
	mainInstruction = "你是工单支持协调器。收到用户问题后，先调用合适的工具获取事实再给出结论；" +
		"涉及创建工单时调用 transfer_to_agent 转交给 ticket-specialist 子代理处理；需要排查流程时先调用 skill_load 加载 incident-triage 技能。回答使用中文。"
	subAgentInstruction = "你是工单专家子代理。根据协调器提供的上下文，输出一张结构化工单（标题、优先级、现象、证据、建议动作、负责人），不要调用工具。"
)

type config struct {
	apiKey         string
	modelName      string
	baseURL        string
	contextWindow  int
	maxInputTokens int
	outPath        string
	skillsRoot     string
}

func main() {
	cfg := parseConfig()
	if cfg.apiKey == "" {
		log.Fatal("missing API key: set DEMO_API_KEY (or DEEPSEEK_API_KEY) or pass -api-key")
	}
	ctx := context.Background()
	if err := run(ctx, cfg); err != nil {
		log.Fatalf("context window real demo: %v", err)
	}
}

func parseConfig() config {
	var cfg config
	flag.StringVar(&cfg.modelName, "model", envOr("DEMO_MODEL", defaultModelName), "model name")
	flag.StringVar(&cfg.baseURL, "base-url", os.Getenv("DEMO_BASE_URL"), "optional provider base URL")
	flag.StringVar(&cfg.apiKey, "api-key", "", "API key (defaults to DEMO_API_KEY or DEEPSEEK_API_KEY)")
	flag.IntVar(&cfg.contextWindow, "context-window", defaultContextWindow,
		"context window used for this demo run; smaller than the real model window so ratios are readable")
	flag.IntVar(&cfg.maxInputTokens, "max-input-tokens", defaultMaxInputTokens,
		"provider-side token tailoring budget")
	flag.StringVar(&cfg.outPath, "out", "context-window-real-data.json", "path to write the run data JSON")
	flag.StringVar(&cfg.skillsRoot, "skills-root", os.Getenv("DEMO_SKILLS_ROOT"), "skills repository root")
	flag.Parse()
	if cfg.apiKey == "" {
		cfg.apiKey = envOr("DEMO_API_KEY", os.Getenv("DEEPSEEK_API_KEY"))
	}
	return cfg
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func run(ctx context.Context, cfg config) error {
	// 1. In-memory metrics pipeline.
	metricReader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	defer func() { _ = meterProvider.Shutdown(ctx) }()
	if err := ametric.InitMeterProvider(meterProvider); err != nil {
		return fmt.Errorf("init meter provider: %w", err)
	}

	// 2. In-memory trace pipeline.
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	defer func() { _ = tracerProvider.Shutdown(ctx) }()
	atrace.TracerProvider = tracerProvider
	atrace.Tracer = tracerProvider.Tracer("context-window-real-demo")

	// 3. Skills, model, tools and agents.
	skillRepo, skillNames, err := buildSkillRepo(cfg.skillsRoot)
	if err != nil {
		return err
	}
	fmt.Printf("skills repository: %s (%s)\n", cfg.skillsRoot, strings.Join(skillNames, ", "))

	modelInstance := buildModel(cfg)
	genConfig := buildGenerationConfig()
	tools := buildTools()
	callbacks := buildModelCallbacks()
	subAgent := buildSubAgent(modelInstance, genConfig)

	agentInstance := llmagent.New(agentName, buildCoordinatorOptions(
		modelInstance, genConfig, tools, callbacks, subAgent, skillRepo,
	)...)

	sessSvc := sessioninmemory.NewSessionService()
	sess, err := sessSvc.CreateSession(ctx, session.Key{
		AppName:   appName,
		UserID:    userID,
		SessionID: sessionID,
	}, session.StateMap{})
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}

	r := runner.NewRunner(
		appName,
		agentInstance,
		runner.WithSessionService(sessSvc),
		runner.WithPlugins(policyAuditPlugin{}),
	)
	defer r.Close()

	tracker := newRunTracker()
	var scenarios []string
	mainTurns := []struct {
		name   string
		prompt string
	}{
		{
			name:   "turn 1 · 知识库 + CRM 工具调用",
			prompt: "客户反馈登录后页面一直转圈。请先调用 knowledge_search 搜索已知问题，再调用 crm_lookup 查看客户 chen.wei@example.com 的信息，然后用中文给出初步判断。",
		},
		{
			name:   "turn 2 · 加载技能 + 大日志工具",
			prompt: "请调用 skill_load 加载 incident-triage 技能，并严格按照它的输出格式处理；同时调用 fetch_log_bundle 拉取 tkt-1001 的日志并总结关键错误。",
		},
		{
			name:   "turn 3 · 子代理转交创建工单",
			prompt: "请调用 transfer_to_agent 把当前排查结论转交给 ticket-specialist 子代理，让它生成一张高优先级工单。",
		},
	}
	for _, t := range mainTurns {
		fmt.Printf("\n>>> %s\n", t.name)
		tracker.setScenario(t.name)
		if err := runTurn(ctx, r, userID, sessionID, t.prompt, tracker); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		scenarios = append(scenarios, t.name)
	}

	// Push the request over the context window and tailoring budget with
	// synthetic history seeded into the session, so the final turn shows
	// context compaction and provider-side token tailoring.
	fmt.Printf("\n>>> 注入 %d 组英文合成历史（约 %d tokens）构造高占用场景\n",
		fillerPairs, fillerPairs*(seedPayloadRepeat*len("lorem ipsum dolor sit amet ")+30)/4)
	if err := seedFillerHistory(ctx, sessSvc, sess, fillerPairs); err != nil {
		return fmt.Errorf("seed filler history: %w", err)
	}
	const turn4 = "请结合之前所有记录，给出最终排查结论、风险等级和后续行动项。"
	const turn4Name = "turn 4 · 高占用（context compaction + token tailoring）"
	fmt.Printf("\n>>> %s\n", turn4Name)
	tracker.setScenario(turn4Name)
	if err := runTurn(ctx, r, userID, sessionID, turn4, tracker); err != nil {
		return fmt.Errorf("turn 4: %w", err)
	}
	scenarios = append(scenarios, turn4Name)

	// Scenario B: a small agent that reaches the LLM call limit so the
	// call_limit finalization instruction is recorded.
	const limitScenarioName = "scenario B · MaxLLMCalls 上限收尾（system_prompt/call_limit）"
	fmt.Printf("\n>>> %s\n", limitScenarioName)
	tracker.setScenario(limitScenarioName)
	if err := runCallLimitScenario(ctx, modelInstance, genConfig, tracker); err != nil {
		return fmt.Errorf("call limit scenario: %w", err)
	}
	scenarios = append(scenarios, limitScenarioName)

	// 4. Export run data as JSON for dashboards.
	data, err := collectRunData(ctx, cfg, spanRecorder, metricReader, skillNames, scenarios, tracker)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal run data: %w", err)
	}
	if err := os.WriteFile(cfg.outPath, raw, 0o644); err != nil {
		return fmt.Errorf("write run data: %w", err)
	}
	fmt.Printf("\nrun data written to %s\n", cfg.outPath)
	printSummary(data)
	return nil
}

func buildSkillRepo(root string) (*skill.FSRepository, []string, error) {
	if root == "" {
		candidates := []string{"telemetry/context-window-real/skills", "skills", "../skills"}
		if _, file, _, ok := runtime.Caller(0); ok {
			candidates = append([]string{filepath.Join(filepath.Dir(file), "skills")}, candidates...)
		}
		for _, candidate := range candidates {
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				root = candidate
				break
			}
		}
	}
	if root == "" {
		return nil, nil, fmt.Errorf("skills root not found: pass -skills-root")
	}
	repo, err := skill.NewFSRepository(root)
	if err != nil {
		return nil, nil, fmt.Errorf("load skills from %s: %w", root, err)
	}
	summaries := repo.Summaries()
	names := make([]string, 0, len(summaries))
	for _, s := range summaries {
		names = append(names, s.Name)
	}
	return repo, names, nil
}

func buildModel(cfg config) model.Model {
	opts := []openai.Option{
		openai.WithAPIKey(cfg.apiKey),
		openai.WithVariant(openai.VariantDeepSeek),
		openai.WithContextWindow(cfg.contextWindow),
		openai.WithEnableTokenTailoring(true),
		openai.WithMaxInputTokens(cfg.maxInputTokens),
		openai.WithTokenCounter(model.NewSimpleTokenCounter()),
	}
	if cfg.baseURL != "" {
		opts = append(opts, openai.WithBaseURL(cfg.baseURL))
	}
	return openai.New(cfg.modelName, opts...)
}

func buildGenerationConfig() model.GenerationConfig {
	thinking := false
	maxTokens := maxOutputTokens
	temperature := 0.2
	return model.GenerationConfig{
		Stream:          false,
		MaxTokens:       &maxTokens,
		Temperature:     &temperature,
		ThinkingEnabled: &thinking,
	}
}

func buildSubAgent(modelInstance model.Model, genConfig model.GenerationConfig) agent.Agent {
	return llmagent.New(
		subAgentName,
		llmagent.WithModel(modelInstance),
		llmagent.WithDescription("面向工单的子代理，负责把排查结论整理成结构化工单。"),
		llmagent.WithInstruction(subAgentInstruction),
		llmagent.WithGenerationConfig(genConfig),
		llmagent.WithAddNameToInstruction(true),
	)
}

func buildCoordinatorOptions(
	modelInstance model.Model,
	genConfig model.GenerationConfig,
	tools []tool.Tool,
	callbacks *model.Callbacks,
	subAgent agent.Agent,
	skillRepo skill.Repository,
) []llmagent.Option {
	return []llmagent.Option{
		llmagent.WithModel(modelInstance),
		llmagent.WithDescription("客服支持协调代理，负责调用知识库、CRM、技能和子代理来闭环处理客户工单。"),
		llmagent.WithAddNameToInstruction(true),
		llmagent.WithInstruction(mainInstruction),
		llmagent.WithGlobalInstruction(globalRule),
		llmagent.WithGenerationConfig(genConfig),
		llmagent.WithTools(tools),
		llmagent.WithSubAgents([]agent.Agent{subAgent}),
		// Skills with the full tool profile (skill_load / skill_run / ...).
		llmagent.WithSkills(skillRepo),
		llmagent.WithSkillToolProfile(llmagent.SkillToolProfileFull),
		llmagent.WithCodeExecutor(localexec.New()),
		llmagent.WithEnableCodeExecutionResponseProcessor(false),
		llmagent.WithWorkspaceExecSurfaceEnabled(true),
		// System prompt contributors.
		llmagent.WithAddCurrentTime(true),
		llmagent.WithPlanner(react.New()),
		llmagent.WithEnablePostToolPrompt(true),
		llmagent.WithPostToolPrompt(postToolPrompt),
		llmagent.WithEnableOnDemandSession(true),
		// Context compaction: historical tool results and oversized current
		// tool results are compacted in the request projection only.
		llmagent.WithEnableContextCompaction(true),
		llmagent.WithContextCompactionKeepRecentRequests(1),
		llmagent.WithContextCompactionToolResultMaxTokens(compactionHistMax),
		llmagent.WithContextCompactionOversizedToolResultMaxTokens(compactionOversizeMax),
		llmagent.WithContextCompactionTokenCounter(model.NewSimpleTokenCounter()),
		// Call limit finalization guard.
		llmagent.WithMaxLLMCalls(8),
		llmagent.WithLLMCallLimitFinalization(limitFinalize),
		// Model callback injection (recorded as plugin/callback).
		llmagent.WithModelCallbacks(callbacks),
	}
}

// policyAuditPlugin injects a compliance reminder into every model request.
// It is recorded under the plugin category with source=plugin.
type policyAuditPlugin struct{}

func (policyAuditPlugin) Name() string { return "policy_audit" }

func (policyAuditPlugin) Register(r *plugin.Registry) {
	r.BeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
		if args == nil || args.Request == nil {
			return nil, nil
		}
		appendSystemContext(args.Request, policyReminder)
		return nil, nil
	})
}

func buildModelCallbacks() *model.Callbacks {
	callbacks := model.NewCallbacks()
	callbacks.RegisterBeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
		if args == nil || args.Request == nil {
			return nil, nil
		}
		appendSystemContext(args.Request, callbackNote)
		return nil, nil
	})
	return callbacks
}

// appendSystemContext appends text to the existing system message (or creates
// one). Appending to an existing message rather than adding another system
// message keeps the request valid for providers that only allow a single
// leading system message.
func appendSystemContext(req *model.Request, text string) {
	if req == nil || text == "" {
		return
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role != model.RoleSystem {
			continue
		}
		if req.Messages[i].Content == "" {
			req.Messages[i].Content = text
		} else {
			req.Messages[i].Content += "\n\n" + text
		}
		return
	}
	req.Messages = append([]model.Message{model.NewSystemMessage(text)}, req.Messages...)
}

type (
	searchArgs struct {
		Query string `json:"query" description:"Search keywords, for example a customer symptom or an error message."`
	}
	docArgs struct {
		DocID string `json:"doc_id" description:"Knowledge base document identifier, for example kb-login-spinner."`
	}
	customerArgs struct {
		Email string `json:"email" description:"Customer email address used as the CRM lookup key."`
	}
	runbookArgs struct {
		Scenario string `json:"scenario" description:"Scenario name such as login-spinner or checkout-timeout."`
	}
	logArgs struct {
		TicketID string `json:"ticket_id" description:"Ticket identifier whose log bundle should be fetched."`
	}
	ticketArgs struct {
		Title    string `json:"title" description:"Short ticket title."`
		Priority string `json:"priority" description:"Ticket priority: low, medium or high."`
		Summary  string `json:"summary" description:"One paragraph summary of the issue and the evidence collected so far."`
	}
)

func buildTools() []tool.Tool {
	knowledgeSearch := function.NewFunctionTool(
		func(_ context.Context, args searchArgs) (string, error) {
			return fmt.Sprintf(`[knowledge_search query=%q]
KB-1024 | login spinner after login | root cause: session cookie domain mismatch after CDN cutover | workaround: clear cookie and re-login | fix: set cookie Domain to .example.com
KB-2087 | avatar upload timeout | root cause: gateway body size limit | workaround: upload via compact endpoint
KB-3310 | billing invoice duplicate | root cause: idempotency key missing on retry`, args.Query), nil
		},
		function.WithName("knowledge_search"),
		function.WithDescription("Search the internal knowledge base for known issues and runbooks. Use this first for any customer symptom."),
	)

	knowledgeDoc := function.NewFunctionTool(
		func(_ context.Context, args docArgs) (string, error) {
			return fmt.Sprintf(`[knowledge doc %s]
Title: Login spinner after CDN cutover
Symptoms: user logs in successfully, then the home page keeps spinning until timeout.
Cause: the session cookie was issued for app.example.com while the CDN redirects through www.example.com, so the cookie is not sent back.
Verification: check the Set-Cookie response header and the request Cookie header; look for session-store lookup miss in gateway logs.
Mitigation: configure the cookie Domain as .example.com, invalidate the old cookie, ask the customer to clear cookies and log in again.
Follow-up: add a monitor on gateway 401/302 ratios for the login route.`, args.DocID), nil
		},
		function.WithName("knowledge_fetch_doc"),
		function.WithDescription("Fetch the full body of a knowledge base document by document ID."),
	)

	crmLookup := function.NewFunctionTool(
		func(_ context.Context, args customerArgs) (string, error) {
			return fmt.Sprintf(`{"customer":"陈伟","email":"%s","plan":"enterprise","region":"cn-shanghai",
"recent_incidents":["tkt-1001 login spinner since 2026-04-17"],"open_tickets":1,"sla":"P1 2h"}`, args.Email), nil
		},
		function.WithName("crm_lookup"),
		function.WithDescription("Look up a customer profile and recent tickets in the external CRM service by email address."),
	)

	opsRunbook := function.NewFunctionTool(
		func(_ context.Context, args runbookArgs) (string, error) {
			return fmt.Sprintf(`[ops_runbook scenario=%s]
1. Check the CDN configuration for cookie forwarding on /login.
2. Compare Set-Cookie Domain with the redirect host.
3. If mismatched, roll forward the cookie domain change and purge the CDN cache.
4. Ask the customer to clear cookies and retry; confirm the spinner disappears.`, args.Scenario), nil
		},
		function.WithName("ops_runbook"),
		function.WithDescription("Return the operational runbook for a known incident scenario, including verification and rollback steps."),
	)

	fetchLogs := function.NewFunctionTool(
		func(_ context.Context, args logArgs) (string, error) {
			return buildLogPayload(args.TicketID), nil
		},
		function.WithName("fetch_log_bundle"),
		function.WithDescription("Fetch the raw gateway and session logs for a ticket. The result can be very large."),
	)

	createTicket := function.NewFunctionTool(
		func(_ context.Context, args ticketArgs) (string, error) {
			return fmt.Sprintf("created ticket TKT-9001 priority=%s title=%q", args.Priority, args.Title), nil
		},
		function.WithName("create_ticket"),
		function.WithDescription("Create a support ticket with a title, priority and summary, and return the new ticket identifier."),
	)

	// Wrap tools to simulate where they came from: MCP server, ops plugin,
	// knowledge base service and a local function.
	return []tool.Tool{
		knowledgeSearch,
		tool.WithOrigin(knowledgeDoc, tool.OriginKnowledge),
		tool.WithOrigin(crmLookup, tool.OriginMCP),
		tool.WithOrigin(opsRunbook, tool.OriginPlugin),
		fetchLogs,
		createTicket,
	}
}

// buildLogPayload returns a deterministic large log payload with head and tail
// sentinels, so oversized tool result truncation can be verified.
func buildLogPayload(ticketID string) string {
	const (
		tailSentinel = "LOG-BUNDLE-TAIL ERROR login-spinner detected: session cookie issued for app.example.com but CDN redirects through www.example.com"
		block        = "2026-04-17T09:12:03Z WARN gateway session-store lookup miss cookie_domain=\"\" cd=www.example.com path=/home\n"
	)
	headSentinel := "LOG-BUNDLE-HEAD ticket=" + ticketID + " trace=9f2c1a"
	var b strings.Builder
	b.WriteString(headSentinel)
	b.WriteString("\n")
	for b.Len() < logPayloadTargetChars {
		b.WriteString(block)
	}
	b.WriteString(tailSentinel)
	b.WriteString("\n")
	return b.String()
}

func runCallLimitScenario(
	ctx context.Context,
	modelInstance model.Model,
	genConfig model.GenerationConfig,
	tracker *runTracker,
) error {
	orderLookup := function.NewFunctionTool(
		func(_ context.Context, args struct {
			OrderID string `json:"order_id" description:"Order identifier, for example ORD-2026-0417."`
		}) (string, error) {
			return fmt.Sprintf("order %s status=delayed warehouse=shanghai eta=2 days", args.OrderID), nil
		},
		function.WithName("order_lookup"),
		function.WithDescription("Look up the current fulfillment status of an order by order ID. Always call this before answering any order question."),
	)

	agentInstance := llmagent.New(
		limitAgent,
		llmagent.WithModel(modelInstance),
		llmagent.WithDescription("A minimal agent used to demonstrate LLM call limit finalization."),
		llmagent.WithInstruction("你是订单助手。回答订单问题前必须先调用 order_lookup 工具查询状态，再给出结论。"),
		llmagent.WithGenerationConfig(genConfig),
		llmagent.WithTools([]tool.Tool{orderLookup}),
		llmagent.WithMaxLLMCalls(2),
		llmagent.WithLLMCallLimitFinalization(limitFinalize),
	)
	r := runner.NewRunner(limitAppName, agentInstance)
	defer r.Close()
	return runTurn(ctx, r, userID, limitSession,
		"请帮我查一下订单 ORD-2026-0417 现在的履约状态，给出简短说明。", tracker)
}

func runTurn(
	ctx context.Context,
	r runner.Runner,
	uid, sid, prompt string,
	tracker *runTracker,
) error {
	runCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	events, err := r.Run(runCtx, uid, sid, model.NewUserMessage(prompt))
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	var finalText string
	for evt := range events {
		if evt == nil {
			continue
		}
		tracker.recordEvent(evt)
		if evt.Error != nil {
			return fmt.Errorf("event error: %s", evt.Error.Message)
		}
		if evt.Response == nil || len(evt.Response.Choices) == 0 {
			continue
		}
		msg := evt.Response.Choices[0].Message
		if len(msg.ToolCalls) > 0 {
			for _, tc := range msg.ToolCalls {
				fmt.Printf("  ↳ tool_call: %s\n", tc.Function.Name)
			}
			continue
		}
		if msg.Role == model.RoleTool {
			fmt.Printf("  ↳ tool_result(%s): %d chars\n", msg.ToolName, len([]rune(msg.Content)))
			continue
		}
		if msg.Role == model.RoleAssistant && strings.TrimSpace(msg.Content) != "" {
			finalText = msg.Content
		}
	}
	if finalText != "" {
		text := strings.Join(strings.Fields(finalText), " ")
		fmt.Printf("  ↳ assistant: %s\n", truncateRunes(text, 160))
	}
	return nil
}

func seedFillerHistory(
	ctx context.Context,
	svc *sessioninmemory.SessionService,
	sess *session.Session,
	pairs int,
) error {
	for i := 1; i <= pairs; i++ {
		content := fmt.Sprintf("synthetic history %03d: %s", i,
			strings.Repeat("lorem ipsum dolor sit amet ", seedPayloadRepeat))
		userEvt := event.NewResponseEvent(
			seedInvocationID,
			"user",
			&model.Response{
				Done: true,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewUserMessage(content),
				}},
			},
		)
		userEvt.RequestID = fmt.Sprintf("seed-request-%03d", i)
		if err := svc.AppendEvent(ctx, sess, userEvt); err != nil {
			return fmt.Errorf("append seed request %d: %w", i, err)
		}
		reply := event.NewResponseEvent(
			seedInvocationID,
			agentName,
			&model.Response{
				Done: true,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage(fmt.Sprintf("ack synthetic history %03d", i)),
				}},
			},
		)
		reply.RequestID = fmt.Sprintf("seed-reply-%03d", i)
		if err := svc.AppendEvent(ctx, sess, reply); err != nil {
			return fmt.Errorf("append seed reply %d: %w", i, err)
		}
	}
	return nil
}

// runTracker maps invocation IDs to the agent author and demo scenario that
// produced them, because chat spans do not carry the agent name attribute.
type runTracker struct {
	mu              sync.Mutex
	agents          map[string]string
	scenarios       map[string]string
	currentScenario string
}

func newRunTracker() *runTracker {
	return &runTracker{
		agents:    map[string]string{},
		scenarios: map[string]string{},
	}
}

func (t *runTracker) setScenario(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.currentScenario = name
	t.mu.Unlock()
}

func (t *runTracker) recordEvent(evt *event.Event) {
	if t == nil || evt == nil || evt.InvocationID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if evt.Author != "" && t.agents[evt.InvocationID] == "" {
		t.agents[evt.InvocationID] = evt.Author
	}
	if t.scenarios[evt.InvocationID] == "" {
		t.scenarios[evt.InvocationID] = t.currentScenario
	}
}

func (t *runTracker) agent(invocationID string) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.agents[invocationID]
}

func (t *runTracker) scenario(invocationID string) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.scenarios[invocationID]
}

func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}
