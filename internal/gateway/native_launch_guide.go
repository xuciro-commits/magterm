package gateway

func nativeLaunchGuide(os string) string {
	base := "生命周期：短命令保持有界 timeout_s；长计算用 background=true + io(stream=status) 后无损续读；启动应用/服务只在用户明确要求时交给系统原生启动器。不得通过 setsid/nohup、突破 Windows Job Object、提权或永久自启动来逃离任务回收。先确认未运行/明确归属，启动已受理≠进程存活≠业务就绪。未知副作用先查状态，不重放；停止只针对本次明确拥有的实例，不能按名称批量杀进程。"
	switch os {
	case "darwin":
		return base + "\nmacOS：同用户 GUI 已登录时 exec argv=[/usr/bin/open,-a,APP]；不要直接运行 .app/Contents/MacOS。应用可能已有实例，不能据 open 退出0声称新进程或服务就绪；按已确认 PID/应用标识检查，应用内正常退出。需要独立服务时复用已授权 launchd 用户服务，检查精确 label 和域，再显式启动/停止；不要新建永久服务作为默认路径。"
	case "windows":
		return base + "\nWindows：Start-Process 可能继承当前 Job Object，不保证独立存活。已授权的现有交互式计划任务/服务可由系统管理器 Start-ScheduledTask/Start-Service 启动，使用精确任务路径或服务名查询、停止；不得注册提权任务、绕过 UAC 或默认启用开机自启动。普通桌面应用若无可验证系统启动入口，保持未验证。"
	case "linux":
		return base + "\nLinux：优先已授权的 systemd --user 服务；可用 systemd-run --user --unit=UNIQUE --property=RuntimeMaxSec=600 --collect -- PROGRAM ARG 创建有界临时单元（确认不冲突），systemctl --user show UNIT -p ActiveState -p MainPID，systemctl --user stop UNIT。无用户 systemd 会话则明确不支持，勿退回 nohup；桌面 xdg-open 只证明启动请求被接收。"
	}
	return base + "\n平台或系统启动器未知，不保证独立运行。"
}
