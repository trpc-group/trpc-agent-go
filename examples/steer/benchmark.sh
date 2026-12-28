#!/usr/bin/env bash
# Runs alternating A/B latency and wasted-work benchmarks comparing queued mode
# (default, -interrupt=false) vs active steering (-interrupt=true) against an
# OpenAI-compatible provider environment file.
#
# Credentials are loaded only inside this script and redacted before saving logs.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_dir="$(cd "${script_dir}/../.." && pwd)"
env_file=""
rounds=3
warmup=1
case_timeout=120s
output_dir=""
only_scenarios=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --env-file) env_file="$2"; shift 2 ;;
    --rounds) rounds="$2"; shift 2 ;;
    --warmup) warmup="$2"; shift 2 ;;
    --timeout) case_timeout="$2"; shift 2 ;;
    --output-dir) output_dir="$2"; shift 2 ;;
    --scenarios) only_scenarios="$2"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

[[ "$rounds" =~ ^[1-9][0-9]*$ ]] || { echo "rounds must be positive" >&2; exit 2; }
[[ "$warmup" =~ ^[0-9]+$ ]] || { echo "warmup must be non-negative" >&2; exit 2; }
if [[ -n "$env_file" ]]; then
  [[ -f "$env_file" ]] || { echo "environment file not found: $env_file" >&2; exit 2; }
  # shellcheck disable=SC1090
  source "$env_file"
fi

: "${OPENAI_API_KEY:?OPENAI_API_KEY is required (pass --env-file or export it)}"
model_name="${MODEL_NAME:-${OPENAI_MODEL:-}}"
: "${model_name:?MODEL_NAME or OPENAI_MODEL is required}"

if [[ -z "$output_dir" ]]; then
  output_dir="$(mktemp -d -t steer-bench-results-XXXXXX)"
fi
mkdir -p "$output_dir"
output_dir="$(cd "$output_dir" && pwd)"
build_dir="$(mktemp -d -t steer-bench-bin-XXXXXX)"
trap 'rm -rf "$build_dir"' EXIT

cd "${repo_dir}/examples"

for pkg in preflight before_response stream tool_batch; do
  go build -o "${build_dir}/${pkg}" "./steer/${pkg}"
done

redact_stream() {
  python3 -c '
import os, sys
secrets = [v for k in ("OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENAI_PROJECT")
           if (v := os.environ.get(k, ""))]
for line in sys.stdin:
    for s in secrets:
        line = line.replace(s, "[REDACTED]")
    sys.stdout.write(line)
'
}

raw_jsonl="${output_dir}/raw.jsonl"
: > "$raw_jsonl"

run_one() {
  local scenario="$1"
  local mode="$2"
  local round="$3"
  local bin="$4"
  shift 4
  local interrupt_flag="-interrupt=true"
  if [[ "$mode" == "queued" ]]; then
    interrupt_flag="-interrupt=false"
  fi
  local log_file="${output_dir}/${scenario}-${mode}-r${round}.log"
  local status="PASS"
  if ! "${build_dir}/${bin}" -model "$model_name" -timeout "$case_timeout" "$interrupt_flag" "$@" \
      2>&1 | redact_stream > "$log_file"; then
    status="FAIL"
  fi
  local summary_line
  summary_line="$(grep -E '^\{.*\}$' "$log_file" | tail -n 1 || true)"
  if [[ "$round" != "0" ]]; then
    python3 - "$scenario" "$mode" "$round" "$status" "$summary_line" "$log_file" >> "$raw_jsonl" <<'PY'
import json, sys
scenario, mode, round_s, status, summary_line, log_file = sys.argv[1:]
rec = {"scenario": scenario, "mode": mode, "round": int(round_s), "status": status, "log": log_file}
if summary_line:
    try:
        rec["summary"] = json.loads(summary_line)
    except Exception:
        pass
print(json.dumps(rec))
PY
  fi
  if [[ "$status" == "PASS" && -n "$summary_line" ]]; then
    local dur consumed ttft wasted reqs tools
    read -r dur consumed ttft wasted reqs tools < <(python3 - "$summary_line" <<'PY'
import json, sys
d = json.loads(sys.argv[1])
print(d.get("duration_ms", 0), d.get("enqueue_to_consumed_ms", 0), d.get("enqueue_to_new_ttft_ms", 0),
      d.get("wasted_bytes_after_enqueue", 0), d.get("model_requests", 0), d.get("tool_calls_executed", 0))
PY
)
    printf 'PASS %-22s %-6s [r%s] total=%sms consumed=%sms new_ttft=%sms wasted_bytes=%s reqs=%s tools=%s\n' \
      "$scenario" "$mode" "$round" "$dur" "$consumed" "$ttft" "$wasted" "$reqs" "$tools"
  else
    printf 'FAIL %-22s %-6s [r%s] log=%s\n' "$scenario" "$mode" "$round" "$log_file"
  fi
}

# Scenarios: name | binary | extra flags
scenarios=(
  "stream_long|stream|-check -bench-prompt -temperature=0"
  "before_nonstream|before_response|-check -stream=false -bench-prompt -temperature=0"
  "before_stream|before_response|-check -stream=true -bench-prompt -temperature=0"
  "preflight_rebuild|preflight|-check -bench-prompt -temperature=0"
  "tool_before_admission|tool_batch|-check -before-admission -temperature=0"
  "tool_after_admission|tool_batch|-check -calls=2 -parallel -temperature=0"
  "no_steer_baseline|stream|-check -no-steer -temperature=0"
)

if (( warmup > 0 )); then
  echo "=== Warmup ($warmup run) ==="
  for (( w=1; w<=warmup; w++ )); do
    run_one "warmup" "active" 0 "stream" -check -no-steer -temperature=0
  done
fi

echo "=== Alternating A/B Benchmark ($rounds rounds) ==="
for entry in "${scenarios[@]}"; do
  IFS='|' read -r name bin flags_str <<< "$entry"
  if [[ -n "$only_scenarios" && ",${only_scenarios}," != *",${name},"* ]]; then
    continue
  fi
  # shellcheck disable=SC2206
  flags=( $flags_str )
  for (( r=1; r<=rounds; r++ )); do
    if (( r % 2 == 1 )); then
      run_one "$name" "queued" "$r" "$bin" "${flags[@]}"
      run_one "$name" "active" "$r" "$bin" "${flags[@]}"
    else
      run_one "$name" "active" "$r" "$bin" "${flags[@]}"
      run_one "$name" "queued" "$r" "$bin" "${flags[@]}"
    fi
  done
done

report_md="${output_dir}/report.md"
results_json="${output_dir}/results.json"

python3 - "$raw_jsonl" "$results_json" "$report_md" "$rounds" <<'PY'
import json, statistics, sys
from collections import defaultdict

raw_path, json_out, md_out, rounds_s = sys.argv[1:]
rows = [json.loads(line) for line in open(raw_path) if line.strip()]

order = []
grouped = defaultdict(lambda: {"queued": [], "active": []})
for row in rows:
    sc = row["scenario"]
    if sc not in order:
        order.append(sc)
    grouped[sc][row["mode"]].append(row)

def med_range(vals):
    if not vals:
        return "-", None
    m = int(round(statistics.median(vals)))
    lo, hi = min(vals), max(vals)
    if lo == hi:
        return f"{m}", m
    return f"{m} ({lo}-{hi})", m

def agg(items):
    ok = [r["summary"] for r in items if r["status"] == "PASS" and "summary" in r]
    out = {"passed": len(ok), "total": len(items)}
    for key in [
        "duration_ms",
        "enqueue_to_interrupt_ms",
        "enqueue_to_consumed_ms",
        "enqueue_to_new_ttft_ms",
        "enqueue_to_done_ms",
        "wasted_bytes_after_enqueue",
        "wasted_chunks_after_enqueue",
        "model_requests",
        "tool_calls_executed",
        "prompt_tokens",
        "completion_tokens",
        "last_prompt_tokens",
    ]:
        vals = [s.get(key, 0) for s in ok]
        fmt, med = med_range(vals)
        out[key] = {"median": med, "min": min(vals) if vals else None, "max": max(vals) if vals else None, "text": fmt}
    return out

summary = {"rounds": int(rounds_s), "scenarios": {}}
lines = [
    f"# Queued vs Active Steering A/B Benchmark (median across {rounds_s} alternating rounds)",
    "",
    "| Scenario | Mode | Pass | Enqueue→Consumed (ms) | Enqueue→New TTFT (ms) | Enqueue→Done (ms) | Total Run (ms) | Wasted Bytes | Reqs | Tools | Last Prompt Tok |",
    "| --- | --- | :---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
]

for sc in order:
    q = agg(grouped[sc]["queued"])
    a = agg(grouped[sc]["active"])
    summary["scenarios"][sc] = {"queued": q, "active": a}
    for label, stats in [("queued", q), ("active", a)]:
        lines.append(
            f"| `{sc}` | {label} | {stats['passed']}/{stats['total']} "
            f"| {stats['enqueue_to_consumed_ms']['text']} "
            f"| {stats['enqueue_to_new_ttft_ms']['text']} "
            f"| {stats['enqueue_to_done_ms']['text']} "
            f"| {stats['duration_ms']['text']} "
            f"| {stats['wasted_bytes_after_enqueue']['text']} "
            f"| {stats['model_requests']['text']} "
            f"| {stats['tool_calls_executed']['text']} "
            f"| {stats['last_prompt_tokens']['text']} |"
        )

md = "\n".join(lines) + "\n"
open(json_out, "w").write(json.dumps(summary, indent=2) + "\n")
open(md_out, "w").write(md)
print("\n" + md)
print(f"Saved: {json_out} and {md_out}")
PY
