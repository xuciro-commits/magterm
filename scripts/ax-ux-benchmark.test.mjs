import assert from "node:assert/strict";
import test from "node:test";
import { parseBenchmarkOutput, validateBenchmarkReport } from "./ax-ux-benchmark.mjs";

test("AX UX benchmark parser enforces 5 scenarios, >=5 rounds, zero blind retries, honest token boundary and credential scrubbing", () => {
  const mk = id => ({
    id,
    title: id,
    rounds: 5,
    success_rate: 1,
    p50_tool_calls: 2,
    invalid_retries_total: 0,
    p50_wire_bytes: 512,
    p95_wire_bytes: 540,
    p50_model_visible_chars: 220,
    p50_total_ms: 1.5,
    p95_total_ms: 2.2,
    host_tokens: "unknown",
    samples: []
  });
  const valid = {
    schema: "magterm.ax_ux_benchmark.v1",
    rounds: 5,
    sanitized: true,
    scenarios: ["A", "B", "C", "D", "E"].map(mk)
  };
  const parsed = parseBenchmarkOutput("    ax_ux_benchmark_45_test.go:330: MAGTERM_AX_BENCH_JSON=" + JSON.stringify(valid));
  assert.equal(parsed.scenarios.length, 5);

  assert.throws(() => validateBenchmarkReport({ ...valid, scenarios: valid.scenarios.slice(0, 4) }), /5 个固定场景/);
  assert.throws(() => validateBenchmarkReport({
    ...valid,
    scenarios: [{ ...mk("A"), invalid_retries_total: 1 }, ...valid.scenarios.slice(1)]
  }), /盲目重试/);
  assert.throws(() => validateBenchmarkReport({
    ...valid,
    scenarios: [{ ...mk("A"), title: "Bearer secret_token_1234567890abcdef" }, ...valid.scenarios.slice(1)]
  }), /凭据泄露/);
});
