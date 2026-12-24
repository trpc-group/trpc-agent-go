# Tool-Batch Boundaries (Pre-Admission vs Post-Admission)

Demonstrates the exact decision-admission boundary for tool calls:

- `-before-admission`: M1 proposes `[A, B]`, and `AfterModel` enqueues
  "only use job A, do NOT call job B" **before** Flow commits the batch. Both
  old calls execute 0 times, `model.interrupted` fires once, M2 receives only
  `Q1` and `Q2` (with no old calls/results), and M2 calls only `A`.
- Post-admission modes (default): once Flow accepts the tool batch, Job `A`
  enqueues `Q2` on entry. All accepted calls run once across all four execution
  and event-delivery combinations (serial/parallel × merged/per-call), persist
  all results before `Q2` is consumed, and emit zero `model.interrupted` markers.

## Run

Set `OPENAI_API_KEY` (and optional `OPENAI_BASE_URL`). Model selection order is
`-model`, then `OPENAI_MODEL`, then `MODEL_NAME`, then `gpt-4.1-mini`.

```bash
go run . -check -before-admission
go run . -check -calls=1
go run . -check -calls=3
go run . -check -calls=3 -per-call
go run . -check -calls=3 -parallel
go run . -check -calls=3 -parallel -per-call
go run . -check -calls=1 -interrupt=false
```

See [all steering examples](../README.md) for the full scenario table and
real-provider smoke matrix.
