# Interrupt Before the First Response

An HTTP `WroteRequest` hook triggers `Q2` before the first response arrives.
Active steering cancels the in-flight provider request (streaming or
non-streaming), emits a single `model.interrupted`, consumes `Q2`, and sends
the replacement request within the same Run.

## Run

Set `OPENAI_API_KEY` (and optional `OPENAI_BASE_URL`). Model selection order is
`-model`, then `OPENAI_MODEL`, then `MODEL_NAME`, then `gpt-4.1-mini`.

```bash
go run . -check
go run . -check -stream=false
```

See [all steering examples](../README.md) for the full scenario table and
real-provider smoke matrix.
