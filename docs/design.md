# Magterm 个人版 · 产品设计

Magterm 是个人 AI 执行网关：把用户拥有或获准访问的真实机器与工具交给 AI 使用。智能与决策属于 AI 客户端，路由与执行记录属于 Magterm，真实进程、浏览器和桌面属于目标机器。

## 架构

```text
ChatGPT / Gemini / Codex / Claude
        | MCP Protocol 1.0
Magterm · exec / session / io / jobs / nodes
        | Local / SSH / Reliable SSH / 远端网关
目标机器 · Shell / Agent Browser / Cua Driver / MCP / Skills
```

本机直接执行；能够 SSH 的机器免装接入；远端网关可主动连接，也可通过一次性邀请从目标设备出站回连；保留已授权的远端网关和转发路径，见 [网关路由](gateway-routing.md)。网关转发是个人版的通信能力，不是企业资源调度器。保留真实字节、退出码、信号、任务与续读；断网不得伪造成功或自动重放未知结果。

不做聊天宿主、模型网关、企业组织治理、中央资源池、独立 Endpoint 或工业设备管理。企业版设计不在本仓库维护。五个公开工具及 Protocol 1.0 保持稳定，复用原生 Shell、OpenSSH、SQLite、现有任务与 MCP 生命周期。

## 个人使用

用户管理自己的 AI 客户端、终端、资源库和设置。Workspace 只是路径作用域。默认静默执行仅限已授权的节点和账户；完整 Shell 等价于 OS 账户权限，不是沙箱。保留显式接入、撤销、OS 权限、配置恢复与本地执行记录。

资源库收录 MCP、Skills 和原生程序。内置工具自动发现、按需检查，使用上游运行时：

- Terminal：原生 Shell 与 PTY。
- Browser：Agent Browser 原生 CLI，使用目标机器的浏览器和独立任务会话；登录状态由浏览器自己管理。
- Desktop：Cua Driver，优先后台 AX 操控，系统权限由用户授权。

内置能力表示 Magterm 提供发现、使用入口与指南，不表示第三方二进制随安装包分发。未安装时显示实际状态，不隐式安装。不为每个 CLI 复制一套协议，不建立企业浏览器身份库。

## 工程与发布

保持 Go 核心轻量，日常定点测试，真实客户端、跨节点与发版验收按风险扩大。发布见 [发布规范](releases/README.md)，升级见 [在线升级](online-upgrade.md)，当前工作见 [路线](roadmap.md)。
