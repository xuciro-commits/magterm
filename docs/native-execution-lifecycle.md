# 原生启动与受控任务生命周期（#43）

使用已有目录：`nodes(action="search",node="NODE",query="启动应用")`，再 inspect 返回的原生启动指南。设备观察和权限来自既有节点/初始化授权，不是独立授权系统。原生指南是按需披露的操作配方，不是新的工具、MCP 代理或后台执行器。

| 意图 | 入口 | 所有权及收口 |
| --- | --- | --- |
| 普通命令 | exec(command/argv,timeout_s) | 原任务拥有进程树；超时/取消仍回收 |
| 长计算 | exec(background=true,timeout_s=明确期限)；io(stream=status)，再 io(cursor=…) | 同一托管任务，连续输出可回读；不自动放宽期限 |
| 用户明确要求启动独立应用/服务 | 按目标平台使用已授权的系统启动器，经普通 exec 提交 | 系统管理器拥有实例，调用成功只表示受理；按精确实例查询、显式停止 |

终态等待遵守宿主的 15 秒调用上限。持续输出时可用 `io(stream="status",yield_ms=15000)` 避免每次新输出都唤回宿主。在本地网关托管的命令失败后，按回执的 `read_failure` 读取日志尾部，或使用原游标继续读。后台任务也可在执行其他工作时由工牌回执提示完成。

启动前核实当前用户、目标应用、设备在线和权限、是否已运行、是否需要长期运行；用户只要求运行命令时不得转换成独立服务。优先系统已登记的启动入口，不默认创建开机启动项、提权任务或无限后台进程，不用 nohup、setsid 或 Job Object 逃逸绕过回收。每次新建临时单元/测试任务应有唯一身份、有限寿命和清理动作。未知副作用先查询，不盲重放，不按应用名批量杀进程。Magterm 的 jobs 列表不是系统服务列表。

三种事实分别观察：
- **accepted**：系统启动器调用成功；不能由此推断创建了新进程。
- **alive**：系统管理器或经核实的实例身份表明进程存活；已有实例不归本次任务所有。
- **ready**：用户要求的真实业务行为或明确的应用就绪探测通过。没有就绪探针则保留 unknown。

macOS 的 `open -a` 可能复用原窗口；同用户 launchd 服务按域和 label 检查、停止。Windows 的 Start-Process 不保证脱离 Job Object；按已获授权的现有 SCM 服务或交互用户任务处理，锁屏、安全桌面、提权边界不绕过。Linux 的 `systemd-run --user` 临时服务应有 RuntimeMaxSec 和唯一 unit；无用户服务管理器则如实说明限制。xdg-open 仅提交桌面启动请求。具体候选命令在已有目录的 native-launch inspect 中按系统披露。

## Windows 纯受控端普通命令的进程树（#46）

非 PTY 命令以挂起状态创建，绑定仅属于本次任务、启用 KILL_ON_JOB_CLOSE 的 Windows Job Object 后才恢复初始线程。绑定或恢复失败时终止并回收该命令，不退化成单 PID 管理。任务超时、主动取消、终止信号、Runner 关闭与正常父进程退出均收口这个 Job Object；不按名称扫描系统进程。已明确授权、由 OS 服务管理器受理的独立实例不属于该普通命令的进程树。

## 验收

`go test ./internal/endpoint -run '^TestNativeLifecycleManagedJobs$' -count=1` 检查短任务超时不留下后续写入、长任务有限等待与完整回读。真实系统管理器验收须显式设置 `MAGTERM_TEST_NATIVE_BROKER=1`，运行 `go test ./internal/endpoint -run '^TestNativeLifecycleSystemBroker$' -v -count=1`。使用唯一测试实例，不注册开机启动，有限运行期和精确清理。系统管理器不具备条件时明确 skip，不能作为真机通过；Mac 本地 GUI 域、Linux 用户系统管理器和 Windows 交互任务分别记录实际证据。物理重启/系统授权提示必须另做真机门禁。

Windows 真机另运行 `go test ./internal/endpoint -run "^TestManagedTreeWindowsLifecycle$" -v -count=1`，必须实际建立子进程后验证超时、取消、Runner 关闭、父进程先正常退出、显式终止五条路径均不发生后续写入。交叉编译不替代此门禁。
