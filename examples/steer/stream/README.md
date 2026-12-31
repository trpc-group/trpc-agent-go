# Interrupt a Streaming Response (vs Queued Follow-Up)

The first visible assistant text delta triggers `Q2`:

- Default active mode (`-interrupt=true`): cancels the streaming call, emits
  `model.interrupted`, drops partial text from M2 history, consumes `Q2`, and
  generates a fresh answer in the same Run.
- `-persist-partial`: persists the accumulated partial assistant text to the
  session with `reason: "user_input"` so M2 can see it, without emitting a
  duplicate `Done=true` assistant completion before `model.interrupted`.
- `-interrupt=false`: demonstrates default queued mode — M1 completes naturally
  with `R1`, then M2 runs as a follow-up in the same Run carrying `Q1 -> R1 -> Q2`
  with zero `model.interrupted` markers.

## Run

Set `OPENAI_API_KEY` (and optional `OPENAI_BASE_URL`). Model selection order is
`-model`, then `OPENAI_MODEL`, then `MODEL_NAME`, then `gpt-4.1-mini`.

```bash
go run . -check
go run . -check -persist-partial
go run . -check -interrupt=false
```

See [all steering examples](../README.md) for the full scenario table and
real-provider smoke matrix.
