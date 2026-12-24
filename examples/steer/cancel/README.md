# Distinguish Active Steering from Explicit Run Cancellation

`Q2` interrupts the first streaming response via active steering. When the
replacement HTTP request is sent (`WroteRequest`), `ManagedRunner.Cancel`
explicitly terminates the Run. The second provider request observes
`context.Canceled`, no third model request starts, and the Run emits one
`runner.completion`.

## Run

Set `OPENAI_API_KEY` (and optional `OPENAI_BASE_URL`). Model selection order is
`-model`, then `OPENAI_MODEL`, then `MODEL_NAME`, then `gpt-4.1-mini`.

```bash
go run . -check
```

See [all steering examples](../README.md) for the full scenario table and
real-provider smoke matrix.
