# QuickRun

透明的本地与跨网络原生执行基础设施（纯 Go 单二进制，CGO_ENABLED=0，零外部运行时依赖）。

QuickRun 不重新封装操作系统命令，也不充当另一套 IDE：AI 直接使用熟悉的原生 Unix / Shell 命令工作，底层完整保留登录环境、独立 `stdout`/`stderr`、原始 `stdin`、无损二进制字节流、退出码与信号、POSIX PTY 伪终端、跨轮次持久化会话，以及对命令语义完全透明的跨节点传输（Local / SSH 隧道 / Tailscale）。

## 核心架构与五项纯净原语

MCP 仅暴露 **5 项传输与会话原语**，不定义任何文件、进程或系统包装工具：

| 原语 | 语义对标 | 能力说明 |
| :--- | :--- | :--- |
| `exec` | `ssh node "cmd"` | 单次执行原生登录 Shell (`$SHELL -lc`) 或直接 `argv`；保留真实登录环境、独立 `stdout` 与 `[stderr]`、退出码与信号、Base64 无损二进制 `stdin`/`stdout` 及 `timeout_s=0` 无限后台运行 |
| `session` | `ssh -t node` / `tmux` | 管理跨轮次持久化 Shell / PTY 会话（`open` / `exec` / `resize` / `list` / `close`），通过 `OSC 133` 语义钩子精确追踪 `$?` 与 `$PWD`，保留 `cd`、`export`、`alias` 与交互式程序 |
| `io` | Unix `read`/`write`/`kill` | 对运行中进程或持久会话写入文本/二进制 `stdin`、关闭 `EOF`、发送 `SIGINT`/`SIGTSTP`/`SIGCONT`/`SIGTERM`/`SIGKILL`，并按游标分流读取输出 |
| `jobs` | `jobs -l` | 列出活跃持久会话与后台进程状态 |
| `nodes` | 节点路由表 | 列出当前客户端被显式授权访问的计算节点及连通延迟（其余原语传入 `node` 即可透明路由） |

返回负载采用极简纯文本头 + 原始终端输出（超长输出自动保留头部 16 KiB 与尾部 32 KiB，并支持通过 `io` 游标读取任意字节片段）：

```text
exit=0 elapsed=34ms cwd=/Users/ciro/Developer/quickrun job=c9541fbd81fec9703f9a5f32b545d2e1
## main
```

## 三权分立的显式安全边界

三类高敏权限在数据库与控制台中完全解耦，绝不隐式捆绑：

1. **目录与完整 Shell 权限**：工作区独立控制是否开启完整 Shell（否则仅允许白名单程序），客户端独立控制是否允许创建交互式 **PTY 伪终端**（`allow_pty`）。
2. **跨节点路由权限**：客户端默认仅允许访问 `["local"]`；必须显式勾选目标远端节点（`allowed_nodes`）才可跨机执行。
3. **远程网络暴露权限**：管理控制台固定绑定回环 `127.0.0.1:18780`；供 Tailscale Serve / Funnel / Aperture 使用的受限入口独立监听 `127.0.0.1:18781/mcp`，强制拒绝管理员令牌，且仅放行显式开启 `allow_remote_ingress=true` 的 `qr_` 客户端令牌。

## 快速使用与验证

```sh
make build
make test
QUICKRUN_PLAYWRIGHT=/path/to/playwright/package.json node scripts/smoke.mjs

./bin/quickrun install    # 安装/启动 macOS LaunchAgent 常驻守护进程
./bin/quickrun token      # 获取本机控制台管理员令牌
./bin/quickrun dashboard  # 打开 http://127.0.0.1:18780 控制面
```
