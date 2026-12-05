# Snapshot 编辑短路径预注册公平实验协议（Track 3）

- **状态**：预注册（在运行任何真实模型试验前锁定；未达净收益门槛或样本不足，绝不合入 Magterm 内核）。
- **代码基线**：`main` `23bcff9`（`v1.2.20` + Wave 1 自动安灯与能力索引）。
- **机械基准归档**：`experiments/edit-bench/mechanical/`（原始 `/tmp/magterm-edit-bench.2KsY4Q` 的 `bench.py`、`extended.py`、`run20.log`、`extended.log` 及 `SHA256SUMS.txt`）。

## 1. 本地授权模型环境（零新增付费）

- **已验证可用本机 CLI**：`codex-cli 0.174.0`（`codex exec --json --ephemeral --skip-git-repo-check -s read-only`，真实返回 `input_tokens` / `cached_input_tokens` / `output_tokens` / `reasoning_output_tokens`）。
- **不可用/跳过（零新增付费）**：
  - `claude`（`2.1.332`）：返回 `403 账户余额不足`，跳过；
  - `gemini`（`0.72.0`）：个人版 CLI 提示不再支持，跳过；
  - `ollama`：本机未拉取权重，跳过。
- **对照层级**：在同一授权 `codex` 引擎下固定相同模型配置（例如默认档与 `model_reasoning_effort="low"` 档分列报告）；**严禁把不同模型之间的差异当成工具收益**。

## 2. 固定五种编辑表达与随机化顺序

每种表达均在相同隔离沙箱夹具上执行完整 `read → generate_edit → apply → verify` 闭环，由确定性 harness 逐字节校验结果（byte-exact oracle），模型不得直接改写磁盘：

1. `shell`：模型输出 `python3` / shell 脚本完成文件修改；
2. `replace`：模型输出精确 `old_text` / `new_text` 替换块（成熟基线 1）；
3. `patch`：模型输出标准 unified diff（成熟基线 2）；
4. `hashline`：模型基于 `line:hash` 锚点输出行区间替换；
5. `snapshot`：模型基于强内容快照 `ref`（`node:workspace:path:sha256_12`）+ 1-indexed 行号区间输出极简编辑表达。

- **顺序随机化**：按固定随机种子（`seed=20261205`）对每个 `(task, repeat)` 打乱五种表达的执行顺序，消除顺序/缓存偏差。
- **固定恢复预算**：单任务最多允许 `1` 次初始生成 + `1` 次带精确错误回执的恢复重试（总计最多 `2` 轮）。

## 3. 固定任务集（6 个代表性高摩擦编辑场景）

1. `t1_escaping`：多引号、反斜杠、正则与模板字符串转义修改；
2. `t2_three_hunks`：单文件跨 3 处分散位置（头/中/尾）同时修改；
3. `t3_duplicate_ctx`：含 3 处高度相似重复代码块的精准定位修改；
4. `t4_delete_block`：精准删除 35 行冗余代码块并保持邻接空行与缩进；
5. `t5_crlf_noeof`：Windows CRLF 换行且无末尾换行符文件的逐字节无损修改；
6. `t6_two_files`：跨 2 个文件的协同符号重命名与导入更新。

## 4. 指标与诚实披露规则

按模型档位分别报告五种表达的：
- 首次成功率（First-try exact pass %）与最终成功率（含 1 次恢复）；
- 错误恢复重试次数（Recovery retries）；
- 工具调用次数（Calls）；
- 真实 Token（`input_tokens` / `output_tokens` / `reasoning_output_tokens`，若宿主未提供则标 `unknown`）；
- 请求与响应字节数（Request / Response / Total bytes，含 `read → edit → verify` 全链路）；
- 端到端时延 P50 / P95（ms）。

## 5. 预注册净收益拍板门禁（进内核前置条件）

`snapshot` 仅在同时满足以下两项时才进入内核候选评审，否则维持现有短路径、**不入内核**：
1. **安全反例 100% 通过**：零未披露覆盖，全部通过 `boundary_verify.py`（跨主机作用域、符号链接/路径穿越拒绝、TTL/容量上限、实时撤权、重启 fail-closed、单文件原子 rename、CRLF/无末尾换行无损、诚实多文件部分落盘报告）；
2. **相对成熟 `replace` 与 `patch` 同时达成净收益**：
   - 最终成功率（或首次成功率）提升 `>= 5` 个百分点且恢复重试次数不增加；**或**
   - 成功率持平或更高，且全链路总字节（或真实总 Token）相对 `replace` 与 `patch` 均下降 `>= 15%`。
