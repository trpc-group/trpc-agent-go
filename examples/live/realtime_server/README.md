# Realtime WebSocket Bridge Server + Browser UI

Focused example demonstrating `server/realtime` in **Bridge Mode** with an embedded zero-build browser client:

- Exposes OpenAI-Realtime-compatible `/v1/realtime` WebSocket endpoint (plus `input_video_frame` for 1 FPS video)
- Drives `runner.LiveRunner` with async tool execution (`get_current_time`), `IdleTimeout`, optional Bearer/query auth (`-auth-token`), and graceful HTTP + WebSocket shutdown draining (`RegisterOnShutdown` + `Shutdown`)
- Serves an interactive single-page browser demo at `http://localhost:8080` supporting live microphone streaming, 1 FPS webcam snapshots, 24 kHz PCM playback, text turns, and barge-in interruption

## Run

```bash
export GEMINI_API_KEY=...
go run ./realtime_server -provider=gemini -addr=:8080

# Open http://localhost:8080 in your browser
# Or inspect capabilities & active connections:
curl http://localhost:8080/healthz
```
