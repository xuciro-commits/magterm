# Magterm 瘦身与归位执行计划（Plan）

> **定位铁律：Magterm 是一把刀，不是安检仪。**
> - 模型逃不逃沙箱归模型宿主，敲不敲 `rm -rf` 归使用者；终端工具只对**快、方便、稳、所有地方都能到**负责。
> - 唯一保留的安全是**刀柄认主**（Token 鉴权 + 跨网 Ed25519 TLS 1.3 端到端加密，防外人握刀/窃听）；一旦验明是主人，零说教、零弹窗绑架、零合规假动作。
> - **执行规则：做完一刀，验过一刀，从本文件中删掉一刀。**

## 第四刀：磨快刀锋——MCP 原语极简降噪与前端瘦身

- [ ] **压缩 MCP 上下文噪音**：精简 `internal/gateway/tools.go` 中 `exec / session / io / jobs / nodes` 的描述文本；砍掉 `nodes(action=discover)` 的英文说教头与 `git/go/node/rustc` 等 `"state": "unknown"` 凑数 CLI 教学项，只返回在线节点与真实扩展能力（`cua-driver`、`agent-browser`、MCP、Skills）。
- [ ] **控制台 `app.js` 大瘦身**：删掉五步添加向导、确认弹窗配置、待确认吊销面板与纯中继节点树分支；添加设备压缩为「SSH 免装直连 | 跨网一键接入（原生 / Shell / Python / Node）」单弹层秒配。

## 第五刀：全量验收与封版

- [ ] **清理孤儿代码与验证闭环**：清理废弃 HTTP 路由与历史测试，跑通 `make check`、`make test` 及本机 / SSH / 443 盲中继（原生 + 纯脚本 PTY）端到端实测。
