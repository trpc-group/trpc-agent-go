# Interactive Terminal Steering Chat

Read user input and stream agent events concurrently:

- Type a correction while text is streaming to interrupt the current generation
  within the same Run.
- Ask for a slow job (`work`) and type while the tool runs to observe
  whole-batch tool-boundary steering.
- Use `/cancel` to explicitly cancel the active Run, or `/quit` to exit.
- When `EnqueueUserMessage` returns `runner.ErrRunNotFound` because the current
  Run is closing, input is buffered and only starts a new Run in the same
  session after the previous Run's event channel closes.

## Run

Set `OPENAI_API_KEY` (and optional `OPENAI_BASE_URL`). Model selection order is
`-model`, then `OPENAI_MODEL`, then `MODEL_NAME`, then `gpt-4.1-mini`.

```bash
go run . -timeout=30m
```

See [all steering examples](../README.md) for the full scenario table and
real-provider smoke matrix.
