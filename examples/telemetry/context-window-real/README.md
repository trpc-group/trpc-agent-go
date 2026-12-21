# Context Window Observability (Real Provider Demo)

This example calls a real model provider (DeepSeek by default) and records
context window usage for every LLM call through the OpenTelemetry pipeline. It
is the end-to-end companion to the offline `telemetry/context-window` example
and exercises the whole feature set of the context window usage branch:

- tool definitions split by origin: function, MCP, plugin, knowledge, skill
  (full skill tool profile) and sub-agent (`transfer_to_agent`)
- skills (`skills/skills_overview`, `skills/skills_loaded`)
- system prompt contributors: identity, instruction, time, planning, post-tool
  prompt, on-demand session overview, workspace exec and call limit finalization
- global rules (`rules/global_instruction`)
- plugin (`plugin/policy_audit`) and model callback (`plugin/callback`) injection
- context compaction for historical and oversized tool results
- provider-side token tailoring
- provider usage alignment (`input_token_delta`, `usage_ratio`)
- sub-agent invocation as its own chat span
- both new metrics: `trpc_agent_go.client.context_window.usage` and
  `trpc_agent_go.client.context_window.usage_ratio`

## Run

```bash
cd examples
DEMO_API_KEY=sk-... go run ./telemetry/context-window-real \
  -out ../context-window-real-data.json
```

Flags:

| Flag | Default | Description |
| --- | --- | --- |
| `-model` | `deepseek-v4-flash` | Model name. |
| `-context-window` | `32000` | Window used for this demo run. Smaller than the real model window so ratios are readable. |
| `-max-input-tokens` | `12000` | Provider-side token tailoring budget. |
| `-skills-root` | auto | Skills repository root; defaults to the `skills/` directory next to this file. |
| `-out` | `context-window-real-data.json` | Path for the exported run data JSON. |

`DEMO_API_KEY` (or `DEEPSEEK_API_KEY`) is read from the environment. The demo
never hardcodes credentials.

## Output

The program prints a summary per chat span and writes a JSON file containing:

- `chat_spans`: each model call with its `gen_ai.usage.context_window.*`
  attributes, parsed segments and grouped segments
- `histograms.usage` / `histograms.usage_ratio`: exported metric data points with
  bounds and bucket counts

The JSON can be turned into an HTML dashboard (the panel used during
development renders KPIs, per-call timeline, stacked segment bars, histograms
and a coverage checklist).
