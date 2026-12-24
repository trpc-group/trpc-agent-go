# Multiple Queued Inputs (FIFO) and Withdrawal

Job `A` queues `Q2`, `Q3`, and `Q4` in order; all three are consumed once in
FIFO order after the accepted tool batch completes. With `-withdraw`, an
earlier pending message is discarded via `runner.CancelQueuedUserMessages`
before `Q2..Q4` are queued.

## Run

Set `OPENAI_API_KEY` (and optional `OPENAI_BASE_URL`). Model selection order is
`-model`, then `OPENAI_MODEL`, then `MODEL_NAME`, then `gpt-4.1-mini`.

```bash
go run . -check -calls=1
go run . -check -calls=1 -withdraw
```

See [all steering examples](../README.md) for the full scenario table and
real-provider smoke matrix.
