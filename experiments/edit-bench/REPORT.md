# Snapshot 编辑短路径实验报告与拍板结论（Track 3）

- **日期**：2026-12-05
- **基线**：`main` `23bcff9`（`v1.2.20` + Wave 1 自动安灯与能力索引）
- **拍板结论**：**暂不进入 Magterm 内核（NO-GO）**——严格遵循 `PROTOCOL.md` 预注册门禁：相对成熟 `replace`，在当前可测授权模型上成功率持平（均为 `6/6`）、全链路总字节仅省 `5.8%`（未达预注册 `>= 15%` 净收益门槛），且缺少弱/小模型样本证明错误率显著下降。

## 1. 机械基准归档（`/tmp/magterm-edit-bench.2KsY4Q`）

- 已归档至 `experiments/edit-bench/mechanical/`（含 `bench.py`、`extended.py`、`run20.log`、`extended.log` 与 `SHA256SUMS.txt`）。
- 1,400 次隔离机械实验基线：10 任务全链路总字节 `snapshot 11,094 B` vs `replace 11,747 B`（`-5.6%`）；5 轮只读一次连续复用 `replace 1,818 B` 短于 `snapshot 1,914 B`。

## 2. 安全与工程边界验证（`boundary_verify.py`）

9/9 全绿：
- `cross_host_ref_scope`、`reject_symlink`、`reject_traversal`、`lru_cap_eviction`、`ref_ttl_expiry`、`realtime_node_revocation`、`restart_fail_closed`、`crlf_noeof_atomic_rename`（15B 逐字节精确）、`honest_multifile_partial`（显式报告 `atomic_cross_file=false` 及已落盘/失败文件清单）。

## 3. 真实模型 30 轮随机化对照结果（`codex-cli 0.174.0`, `model_reasoning_effort="low"`）

- 环境约束（零新增付费）：`claude` 返回 403 余额不足、`gemini` CLI 个人版不再支持、`ollama` 无已拉取模型，故仅使用本机已授权 `codex-cli 0.174.0`（`-s read-only --ephemeral --json`，返回真实 Token）。
- 原始结果见 `real_model_results_low.json`（6 任务 × 5 表达 = 30 轮，种子 `20261205` 随机化顺序，逐字节校验）：

| 表达方式 | 首次/最终通过 | 重试 | 平均请求字节 | 平均响应字节 | 平均总字节 | 平均 Output Tokens | P50 / P95 时延 (ms) |
|---|---|---|---|---|---|---|---|
| `shell` | 6/6 · 6/6 | 0 | 377.7 B | 522.7 B | 900.3 B | 127.8 | 16,462.6 / 18,549.7 |
| `replace` | 6/6 · 6/6 | 0 | 291.0 B | 522.7 B | 813.7 B | 108.8 | 16,793.4 / 19,860.3 |
| `patch` | 6/6 · 6/6 | 0 | 422.5 B | 522.7 B | 945.2 B | 164.2 | 18,575.8 / 23,893.1 |
| `hashline` | 6/6 · 6/6 | 0 | 175.8 B | 654.0 B | 829.8 B | 68.0 | 16,495.2 / 17,806.3 |
| `snapshot` | 6/6 · 6/6 | 0 | 181.7 B | 584.8 B | 766.5 B | 72.5 | 15,644.0 / 22,300.8 |

## 4. 关键发现与决策依据

1. **大块删除优势明显，小改反而不如 `replace`**：在 `t4_delete_block`（删 35 行）上，`snapshot` 输出仅 `45 tokens / 100 B`，而 `replace` 需 `296 tokens / 732 B`、`patch` 需 `336 tokens / 859 B`；但在 `t1_escaping`、`t5_crlf_noeof`、`t6_two_files` 三个小改任务上，`replace` 的全链路总字节和输出 Token 均低于 `snapshot`。
2. **全链路总字节收益与机械基准高度一致**：`snapshot` 相对 `patch` 省 `18.9%` 总字节与 `55.8%` Output Tokens，但相对成熟 `replace` 全链路仅省 `5.8%`（机械基准为 `5.6%`），**未达到预注册 `>= 15%` 净收益门槛**。
3. **结论**：当前阶段**不向 Magterm 内核引入新的编辑能力**，保持 5 原语极简与零心智负担；实验夹具、边界验证与结果已完整归档，后续若本机接入更弱/更便宜模型并复测出显著成功率差距再重新触发评审。
