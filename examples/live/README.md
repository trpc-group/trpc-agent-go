# Bidirectional Audio & Video Live Examples

Focused, self-contained runnable demos illustrating each real-time audio/video usage scenario in `trpc-agent-go`:

| Example | Scenario | Key Capabilities Demonstrated | Supported Providers |
| --- | --- | --- | --- |
| [`voice_assistant/`](voice_assistant/) | Direct SDK Voice Agent | `runner.LiveRunner`, non-blocking async tool calls, barge-in `/interrupt`, 24 kHz `.wav` recording, `session.Service` discrete transcript persistence | Gemini, OpenAI Realtime, Hunyuan |
| [`video_vision/`](video_vision/) | Real-Time 1 FPS Video Vision | `SendVideoFrame`, `FrameSampler` FPS throttling, custom `FrameFilter` privacy/size guard, visual QA | Gemini (`gemini-4-live`), OpenAI (`gpt-realtime-2.1`) |
| [`voice_concierge/`](voice_concierge/) | Mode 3 Dual-Layer Delegation | Decoupled real-time voice front-end + asynchronous backend `LLMAgent` (`DelegationModeClient` on GPT-Live & auto-injected `delegate_task`/`steer_task`/`cancel_task` on other providers) | GPT-Live, Gemini, OpenAI Realtime, Hunyuan |
| [`hunyuan_duplex/`](hunyuan_duplex/) | Tencent Hunyuan `hy-realtime` | `server_duplex_vad`, `GreetingConfig`, pre-audio `History` (`conversation.context.create`), managed `web_search` progress, `speculation=off`, `Usage.Speculative` breakdown | Hunyuan (`hy-realtime` Taiji WS) |
| [`realtime_server/`](realtime_server/) | WebSocket Bridge Server + Browser UI | `server/realtime` Bridge Mode (`/v1/realtime`), auth hook, graceful WebSocket drain, embedded browser UI with live mic PCM + 1 FPS webcam | Gemini, OpenAI Realtime, GPT-Live, Hunyuan |
| [`webrtc_control_plane/`](webrtc_control_plane/) | WebRTC Control Plane (Zero Key Leak) | `POST /v1/realtime/client_secrets` + `POST /v1/realtime/sdp` + embedded browser `RTCPeerConnection` direct media to provider edge | GPT-Live, OpenAI Realtime, Gemini Interactions |

## Quick Start

Run any scenario directly from `examples/live`:

```bash
cd examples/live

# 1. Direct SDK voice assistant (saves reply to WAV)
GEMINI_API_KEY=... go run ./voice_assistant -provider=gemini -prompt="What is the weather in Shenzhen?" -out-wav=/tmp/reply.wav

# 2. Real-time 1 FPS video vision + FrameFilter
GEMINI_API_KEY=... go run ./video_vision -provider=gemini

# 3. Mode 3 Dual-Layer Voice Concierge (real-time front-end + async backend LLMAgent)
GEMINI_API_KEY=... go run ./voice_concierge -provider=gemini

# 4. Tencent Hunyuan hy-realtime duplex + greeting + managed search + speculation metrics
HUNYUAN_REALTIME_TOKEN=... go run ./hunyuan_duplex -disable-speculation=true

# 5. Production WebSocket Bridge server + embedded browser mic/camera UI
GEMINI_API_KEY=... go run ./realtime_server -provider=gemini -addr=:8080

# 6. WebRTC Control Plane server + browser RTCPeerConnection demo
OPENAI_API_KEY=... go run ./webrtc_control_plane -provider=gptlive -addr=:8090
```

See each subdirectory's `README.md` for scenario-specific flags and architecture notes.
