# Voice Concierge (Mode 3 Dual-Layer Delegation)

Focused example showing the **Dual-Layer Voice Concierge** architecture: a low-latency real-time audio model handles listening, speaking, and barge-in, while heavy multi-step work is asynchronously delegated to any existing `trpc-agent-go` `Runner` (`LLMAgent`, `GraphAgent`, `agent/codex`, `agent/claudecode`, or `a2aagent`).

- **OpenAI GPT-Live (`-provider=gptlive`)**: uses native `DelegationModeClient` (`session.delegation.created` → backend `Runner` → `session.instructions.append`).
- **Gemini Live / OpenAI Realtime / Hunyuan (`-provider=gemini|openai|hunyuan`)**: `LiveRunner` automatically registers `delegate_task`, `steer_task`, and `cancel_task` tools wired to `SteerableRunner` / `ManagedRunner`, so the voice model gives an immediate spoken reassurance and announces the result once the backend finishes.

## Run

```bash
# Universal tool-emulated Voice Concierge on Gemini Live
export GEMINI_API_KEY=...
go run ./voice_concierge -provider=gemini

# Native client delegation on OpenAI GPT-Live 1.2
export OPENAI_API_KEY=...
go run ./voice_concierge -provider=gptlive
```
