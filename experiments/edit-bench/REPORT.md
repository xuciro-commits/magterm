# Snapshot 编辑短路径实验报告与拍板结论（Track 3，修订版）

- **日期**：2026-12-05
- **基线**：`main` `23bcff9`（`v1.2.20` + Wave 1 自动安灯与能力索引）
- **拍板结论**：**暂不进入 Magterm 内核（NO-GO）**——按门禁诚实收口，不再追加烧模型额度，不改动任何产品内核代码。

## 1. 机械基准完整归档（`/tmp/magterm-edit-bench.2KsY4Q`）

- 已将全部原始机械基准脚本、日志与原始 JSON 结果（`bench.py`、`extended.py`、`run20.log`、`extended.log`、`results.json`、`extended_results.json`）及 `SHA256SUMS.txt` 归档至 `experiments/edit-bench/mechanical/`（不含任何凭证或临时目录）。

## 2. 原型合成边界验证（`boundary_verify.py`，9/9）

- 本套件验证的是隔离原型中的 9 项合成边界反例（`cross_host_ref_scope`、`reject_symlink`、`reject_traversal`、`lru_cap_eviction`、`ref_ttl_expiry`、`realtime_node_revocation`、`restart_fail_closed`、`crlf_noeof_atomic_rename`、`honest_multifile_partial`）。
- **诚实限制**：这 9 项是本地原型合成检查，**不等同于真实 SSH/生产安全验证**；重复 `ref`/区间重叠、短写与文件权限 `mode` 保留、外部并发写者 TOCTOU 尚未在生产实现中验证。

## 3. 30 轮真实模型对照结果与诚实计量修正（`real_model_results_low.json`）

- **环境与方法局限**：
  - 零新增付费约束下，`claude` 403 余额不足、`gemini` 个人 CLI 停用、`ollama` 无本地权重，仅使用了本机 `codex-cli 0.174.0`（`-s read-only --ephemeral --json`，`model_reasoning_effort="low"`）。
  - 本次固定了 CLI 但未显式锁定模型 ID，`low` 档不代表弱模型；`PROTOCOL.md` 与结果在同一提交落盘，不独立构成时间戳意义上的预注册证明。
  - **计量口径修正**：`req_bytes` 仅计模型生成的编辑 JSON，`res_bytes` 仅计读取视图与错误回执（未计 read 请求、apply 成功回执、verify 请求与响应），属**部分线缆代理**而非完整闭环字节；`latency_ms` 仅计**模型生成阶段时延**；Output Tokens 下降**不可等同于总 Token 或账单收益**。
  - **安全限制修正**：原始 30 轮中 `shell` 组在宿主临时目录执行了模型生成的 `python3 -c`（临时目录并非真实文件/网络沙箱）。`real_model_bench.py` 现已默认禁用该路径（需显式环境变量才可解锁），后续禁止在无真实文件/网络隔离环境下执行模型生成的任意代码。

| 表达方式 | 通过率 | 重试 | 平均部分线缆代理字节（req+res） | 平均 Input Tokens | 平均 Output Tokens | 平均总 Tokens（in+out） | 模型阶段 P50 时延 (ms) |
|---|---|---|---|---|---|---|---|
| `shell` | 6/6 | 0 | 900.3 B | 25,648.5 | 127.8 | 25,776.3 | 16,462.6 |
| `replace` | 6/6 | 0 | 813.7 B | 25,981.7 | 108.8 | **26,090.5** | 16,793.4 |
| `patch` | 6/6 | 0 | 945.2 B | 26,610.0 | 164.2 | 26,774.2 | 18,575.8 |
| `hashline` | 6/6 | 0 | 829.8 B | 26,442.3 | 68.0 | 26,510.3 | 16,495.2 |
| `snapshot` | 6/6 | 0 | 766.5 B | 26,699.2 | 72.5 | **26,771.7** | 15,644.0 |

## 4. 最终结论

- 按原始 JSON 重算总 Token（`input + output`）：`snapshot`（`26,771.7`）相对 `replace`（`26,090.5`）反而高 **+2.61%**，相对 `patch`（`26,774.2`）基本持平；部分线缆代理字节相对 `replace` 仅省 `5.8%`，成功率完全持平（`6/6`），无弱模型降错分化证据。
- **决定：保持 Magterm 现有 5 原语极简，不将 Snapshot 编辑能力合入内核。**
