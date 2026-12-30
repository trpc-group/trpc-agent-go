# WebRTC Control Plane (Zero API Key Exposure)

Focused example showing how to use `server/realtime` purely as a **WebRTC Control Plane** with zero media forwarding overhead on the Go server:

- `POST /v1/realtime/client_secrets` — mints short-lived ephemeral credentials server-side (`OpenAI /v1/realtime/client_secrets` or `Gemini /v1beta/interactions/{id}/auth_tokens`)
- `POST /v1/realtime/sdp` — brokers WebRTC SDP Offer/Answer exchange (`OpenAI GPT-Live /v1/live/sessions`, `OpenAI Realtime /v1/realtime/calls`, or `Gemini /v1beta/interactions/{id}:webrtc`)
- Serves an embedded browser demo at `http://localhost:8090` establishing a direct browser-to-provider `RTCPeerConnection` (Opus audio + optional H.264 camera video)

## Run

```bash
# OpenAI GPT-Live 1.2 (native WebRTC audio + video track)
export OPENAI_API_KEY=...
go run ./webrtc_control_plane -provider=gptlive -addr=:8090

# OpenAI Realtime
export OPENAI_API_KEY=...
go run ./webrtc_control_plane -provider=openai -addr=:8090

# Gemini Live Interactions (gemini-live-duplex-1)
export GEMINI_API_KEY=...
go run ./webrtc_control_plane -provider=gemini -addr=:8090
```
