# Tencent Hunyuan `hy-realtime` Full-Duplex Demo

Focused example showcasing Tencent Hunyuan `hy-realtime` specific protocol extensions over the Taiji OpenAI-compatible WebSocket gateway:

- Automatic handshake sequencing (`session.created` → `session.update` → `session.updated` → `conversation.context.create` → 16 kHz PCM upload)
- `server_duplex_vad` full-duplex VAD (`EventVADSpeechPaused` pause signals)
- Immediate assistant opening speech via `GreetingConfig`
- Managed Yuanbao `web_search` progress tracking (`EventWebSearchProgress`)
- `speculation=off` toggle, `memory_init_threshold`, location params (`country`/`city`), and full `Usage.Speculative` token breakdown

## Run

```bash
source /path/to/hunyuan-taiji.sh # exports API_KEY
go run ./hunyuan_duplex -disable-speculation=true -city=深圳
```
