#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { writeFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

export function parseBenchmarkOutput(stdout) {
  const line = String(stdout || "")
    .split(/\r?\n/)
    .find(l => l.includes("MAGTERM_AX_BENCH_JSON="));
  if (!line) {
    throw new Error("未在基准测试输出中找到 MAGTERM_AX_BENCH_JSON 载荷");
  }
  const idx = line.indexOf("MAGTERM_AX_BENCH_JSON=");
  const parsed = JSON.parse(line.slice(idx + "MAGTERM_AX_BENCH_JSON=".length));
  validateBenchmarkReport(parsed);
  return parsed;
}

export function validateBenchmarkReport(rep) {
  if (!rep || rep.schema !== "magterm.ax_ux_benchmark.v1" || rep.sanitized !== true) {
    throw new Error("AX 体验基准报告 schema 或脱敏标记无效");
  }
  if (!Array.isArray(rep.scenarios) || rep.scenarios.length < 5) {
    throw new Error("AX 体验基准必须覆盖 A~E 全部 5 个固定场景");
  }
  const raw = JSON.stringify(rep);
  if (/Bearer\s+[A-Za-z0-9._-]{16,}|admin\.token|PRIVATE KEY/i.test(raw)) {
    throw new Error("AX 体验基准报告检测到疑似凭据泄露");
  }
  for (const sc of rep.scenarios) {
    if (sc.rounds < 5) throw new Error(`场景 ${sc.id} 重复轮次不足 5 轮: ${sc.rounds}`);
    if (sc.success_rate !== 1) throw new Error(`场景 ${sc.id} 成功率未达 100%: ${sc.success_rate}`);
    if (sc.invalid_retries_total !== 0) throw new Error(`场景 ${sc.id} 出现无效盲目重试: ${sc.invalid_retries_total}`);
    if (sc.host_tokens !== "unknown" && typeof sc.host_tokens !== "number") {
      throw new Error(`场景 ${sc.id} host_tokens 口径不诚实: ${sc.host_tokens}`);
    }
  }
  return true;
}

export function runAXUXBenchmark({ outPath = "" } = {}) {
  const out = execFileSync(
    "go",
    ["test", "./internal/gateway", "-run", "^TestIssue45_AXUXCostBenchmarkSuite$", "-v", "-count=1"],
    { encoding: "utf8", maxBuffer: 16 << 20 }
  );
  const report = parseBenchmarkOutput(out);
  if (outPath) {
    writeFileSync(outPath, JSON.stringify(report, null, 2) + "\n");
  }
  return report;
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  const outIdx = process.argv.indexOf("--out");
  const outPath = outIdx >= 0 && process.argv[outIdx + 1] ? process.argv[outIdx + 1] : "";
  const rep = runAXUXBenchmark({ outPath });
  console.log("=== Magterm AX 真实体验基准（5 场景 × " + rep.rounds + " 轮）===");
  for (const s of rep.scenarios) {
    console.log(
      `- [${s.id}] ${s.title}: 成功率=${(s.success_rate * 100).toFixed(0)}% | P50调用=${s.p50_tool_calls} | 无效重试=${s.invalid_retries_total} | P50载荷=${s.p50_wire_bytes}B (P95=${s.p95_wire_bytes}B) | P50可见字符=${s.p50_model_visible_chars} | P50耗时=${s.p50_total_ms.toFixed(2)}ms (P95=${s.p95_total_ms.toFixed(2)}ms) | 宿主Token=${s.host_tokens}`
    );
    if (s.legacy_comparison_note) {
      console.log("  改善对比: " + s.legacy_comparison_note);
    }
  }
}
