# 正式发布规范

使用 'make release-plan VERSION=vX.Y.Z' 生成对应版本的更新说明草稿，审阅后执行 'make release VERSION=vX.Y.Z' 完成 CI 校验、签名打包与 GitHub Release 发布。历史版本说明归档于 GitHub Releases。

## 组件发布与兼容

- distribution tag / 主控版本：`internal/version/version.go`；正式签名发布快照。
- 纯终端、纯 Relay 版本：`internal/version/components.go`。只有组件实际变化才递增；终端推荐制品快照 AgentRelease 独立固定。
- Relay 传输协议 v2 以及原有兼容协议继续支持。能力扩展按明确声明或握手选择；旧端静默执行保持不变，现场可见 PTY 不得自动退化。
- 发主控版本不意味着重新部署 Relay 或现有 Agent。部署时按组件选制品和版本；新终端安装使用推荐签名快照，镜像优先使用 `/dl/v<release>/`，旧平面镜像只有签名和版本完全匹配才可使用。
- 保留原有签名、CI、tag 不可变门禁。Windows 原生 ConPTY 等待与输入测试属于正式 CI；真实交互桌面显示/重启接入另行保留现场验收。
