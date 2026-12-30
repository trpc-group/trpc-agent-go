# Video Vision (1 FPS Streaming & FrameFilter)

Focused example showing real-time visual understanding with outgoing frame governance:

- Streams JPEG video frames to **Gemini Live** (`gemini-4-live`, continuous `realtimeInput.video`) or **OpenAI Realtime** (`gpt-realtime-2.1`, discrete `input_image`)
- Enforces outgoing frame rate via `RunConfig.VideoMaxFPS` (`live.FrameSampler`) so camera/screen bursts never flood model tokens
- Installs a `live.FrameFilter` hook to inspect/drop oversized or sensitive frames before transmission
- Works out of the box with a synthetic red/blue split test frame, or pass `-image=/path/to/photo.jpg`

## Run

```bash
# Gemini 4 Live continuous video frame QA
export GEMINI_API_KEY=...
go run ./video_vision -provider=gemini

# Custom local screenshot with OpenAI Realtime
export OPENAI_API_KEY=...
go run ./video_vision -provider=openai -image=/path/to/screen.jpg -question="What error is shown on screen?"
```
