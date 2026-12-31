# Preflight Queue Recheck Before First Model Request

`llmagent.WithModelSelector` enqueues `Q2` after the round-start drain and
before the model call is registered. Active steering detects `Q2` during its
preflight check under the queue lock, rebuilds the request without consuming
`MaxLLMCalls` or emitting `model.interrupted`, and sends both `Q1` and `Q2` on
the very first real model request.

## Run

Set `OPENAI_API_KEY` (and optional `OPENAI_BASE_URL`). Model selection order is
`-model`, then `OPENAI_MODEL`, then `MODEL_NAME`, then `gpt-4.1-mini`.

```bash
go run . -check
```

See [all steering examples](../README.md) for the full scenario table and
real-provider smoke matrix.
