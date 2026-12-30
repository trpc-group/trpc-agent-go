# Voice Assistant (Direct SDK)

Focused example showing direct `runner.LiveRunner` usage without running an HTTP server:

- Connects directly to Gemini Live (`gemini-4-live`), OpenAI Realtime (`gpt-realtime-2.1-mini`), or Tencent Hunyuan (`hy-realtime`)
- Executes registered `tool.CallableTool` (`get_weather`) asynchronously without blocking audio streaming
- Supports single-turn (`-prompt`) or interactive stdin chat (including `/interrupt` barge-in)
- Optionally saves the model's 24 kHz PCM voice output to a playable `.wav` file (`-out-wav`)
- Prints discrete milestone events persisted to `session.Service` (confirming raw audio is never stored)

## Run

```bash
# Single-turn with WAV output on Gemini Live
export GEMINI_API_KEY=...
go run ./voice_assistant -provider=gemini -prompt="What is the weather in Shenzhen?" -out-wav=/tmp/reply.wav

# Interactive chat on OpenAI Realtime
export OPENAI_API_KEY=...
go run ./voice_assistant -provider=openai -voice=marin

# Tencent Hunyuan hy-realtime
export HUNYUAN_REALTIME_TOKEN=...
go run ./voice_assistant -provider=hunyuan
```
