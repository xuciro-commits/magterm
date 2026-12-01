# Magterm 瘦身与归位执行计划（Plan）

> **定位铁律：Magterm 是一把刀，不是安检仪。**
> - 模型逃不逃沙箱归模型宿主，敲不敲 `rm -rf` 归使用者；终端工具只对**快、方便、稳、所有地方都能到**负责。
> - 唯一保留的安全是**刀柄认主**（Token 鉴权 + 跨网 Ed25519 TLS 1.3 端到端加密，防外人握刀/窃听）；一旦验明是主人，零说教、零弹窗绑架、零合规假动作。
> - **执行规则：做完一刀，验过一刀，从本文件中删掉一刀。**

## 第二刀：砍过渡地层——跨网连接收敛为「SSH 直连 + 443 盲中继」双轨

- [ ] **删除被 E2EE Relay 淘汰的旧回连与反代桥**：删除 `internal/engine/callback.go`（HTTP 长轮询回连）与 `callback_peers` 表，删除 `internal/engine/reverse_ssh.go`（自动反向 SSH 端口桥）及节点侧冗余隧道分支（注：保留 `internal/tunnel/` 供 ChatGPT 等云端客户端接入本机 MCP）。
- [ ] **删除离线吊销退避队列与嵌套子网关账本**：删除 `internal/engine/relay_revocation.go`、`internal/gateway/relay_revocation.go`、`relay_revocations` 表及 `child_grant_identity` 表；撤权回归极简——本地移除节点公钥即刻断绝内层 TLS 1.3 握手，中继附带轻量墓碑通知重连端自清即可。
- [ ] **删除重型 Root SSH 中继安装器**：删除 `internal/gateway/relay_deploy.go`（及 `_test.go`）与 `internal/gateway/relay_artifact.go`；`magterm relay` 回归零数据库、单命令即跑的纯盲转发哨所（默认适配标准 443 端口 / 反向代理，穿透酒店与跨国防火墙）。

## 第三刀：真·所有地方都能到——极简配对与零二进制多态直跑

- [ ] **打薄配对状态机**：重写并收敛 `internal/engine/relay_device.go`、`internal/engine/assistance.go`、`internal/gateway/device_setup.go`、`internal/gateway/device_link.go`、`internal/gateway/assistance.go`、`internal/gateway/invitation.go`，砍掉 12 列四表联查的繁琐兑换流程。
- [ ] **常驻自有节点一步到位**：家里 MacServer / 远端主机一行 `magterm join` 绑定主控公钥并注册 `LaunchAgent` / `systemd`，断网无限退避重连，永不过期。
- [ ] **受限环境零二进制直跑**：面向没装二进制、容器或 `noexec` 环境，直接生成自包含零依赖 `sh / python3 / node` 纯标准库接入脚本（走同一套 E2EE 协议与真 PTY），复制粘贴即刻上线，退出即清零。

## 第四刀：磨快刀锋——MCP 原语极简降噪与前端瘦身

- [ ] **压缩 MCP 上下文噪音**：精简 `internal/gateway/tools.go` 中 `exec / session / io / jobs / nodes` 的描述文本；砍掉 `nodes(action=discover)` 的英文说教头与 `git/go/node/rustc` 等 `"state": "unknown"` 凑数 CLI 教学项，只返回在线节点与真实扩展能力（`cua-driver`、`agent-browser`、MCP、Skills）。
- [ ] **控制台 `app.js` 大瘦身**：删掉五步添加向导、确认弹窗配置、待确认吊销面板与纯中继节点树分支；添加设备压缩为「SSH 免装直连 | 跨网一键接入（原生 / Shell / Python / Node）」单弹层秒配。

## 第五刀：全量验收与封版

- [ ] **清理孤儿代码与验证闭环**：清理废弃 HTTP 路由与历史测试，跑通 `make check`、`make test` 及本机 / SSH / 443 盲中继（原生 + 纯脚本 PTY）端到端实测。
