# 正式发布规范

适用于现有 Magterm 及未来 Unified Execution Fabric。研发与发布解耦；Phase 进度不自动决定版本，不在架构评审、基线收口时打 Tag。目标设计与实测交付必须明确区分。

不按研发提交维护 CHANGELOG。正式发布时，由发版操作者（可由当前 AI 协助）阅读上一个已公开正式版本至候选源码的完整 Git log 和 diff，综合归纳最终用户可见的中文变化，合并重复修复，明确兼容性及限制，不把内部实验或尚未验收的能力写成已交付。

1. 在干净、已提交的 main 上运行 `make release-plan VERSION=0.8.10`（版本仅为示例）。它查询真正已公开的上一正式版、候选 SHA、全部提交及 diff 统计，输出需放在说明首行的绑定标记。
2. 审阅完整 diff，创建 `docs/releases/v0.8.10.md`，首行使用计划输出的绑定标记（上一正式版、审阅源码 SHA），随后写 Markdown 中文产品说明。例如 `## 新增功能`、`## 体验优化`、`## 问题修复`、`## 兼容性`，每类列实际变化。可选的 `## 技术细节` 默认折叠。绑定标记不会进入公开说明。不要在说明中放凭据、私人路径或运行日志。
3. **仅**将该说明文件与 `internal/engine/store.go` 的 Version 常量修改组成独立发布准备提交。推送 main。若此后另有代码提交，重新审阅候选与说明；不能直接沿用过期准备提交。若 Version 已经是目标版本，新准备提交只需修改本版说明及绑定标记。
4. 明确获准发版后执行 `make release VERSION=0.8.10`。入口要求干净 main、远端 main 与候选一致、版本大于所有公开正式版本、上一发布为祖先、对应 main CI 成功；创建一次性 annotated tag 并推送。不会自动推送其他开发提交，不覆盖已有 tag。
5. Release 使用单个 macOS runner 固定解析 tag SHA，独立核验同 SHA 的 main push CI 成功结果，不重复执行 CI、安装浏览器或运行整套 smoke；从该 SHA 构建 5 个制品，原生 ARM64 CLI 复用 App 打包二进制。完整 CLI/MCP、浏览器及真机测试保留为本地 make verify/风险相关专项验收，不在每次 Release 重复执行。公开前验证版本、macOS 签名完整性、SHA256、manifest、上传清单、大小及 GitHub 资产 SHA256 digest。完整草稿校验后才切换公开 Latest；失败草稿不公开，人工检查或删除后可手动重跑该 tag。不得覆盖公开 Release。工作流全局并发组串行，GitHub Actions 仅保留一个等待中的运行，勿同时发多版。每次公开前再检查版本单调性。
6. 客户端六小时 ETag 检查、打开控制台或手动检查保持原状。升级弹窗按需读取当前至目标版本的公开正式说明（按版本倒序），设置里的更新历史支持最近 10/20/50/100 个版本；API 查询失败时明确提示，仅保留已知目标说明，不编造优化内容。无说明的历史版本如实显示。查询最多扫描 1000 条发布记录，超出范围明确提示。

发布资产 `release-manifest.json` 记录版本、tag、commit、上一版本、CI run ID、说明 SHA256 及五个制品的大小和 SHA256。 `release-notes.md` 是公开说明原文；`SHA256SUMS.txt` 覆盖制品、说明和 manifest。v1.0.0 为历史 ad-hoc 社区版本；后续社区分发改用固定自签名证书、固定 Bundle ID 和证书绑定 designated requirement，不要求付费 Apple 开发者资格。未配置社区签名身份时拒绝发布，不自动回退 ad-hoc。首次打开可能需要用户通过系统「隐私与安全性」单独确认。已有证书签名 App（包括自签名）不会被不匹配签名覆盖；从 Apple Development 或其他证书迁移需要一次显式手动安装，可能需要重新授权 TCC。Developer ID 签名、公证仅在明确设置仓库变量 MAGTERM_FORMAL_SIGNING=true 时执行，失败仍拒绝公开；默认不增加该耗时。Manifest 记录 CI run、Release run、签名方式及公证状态。不追加外部证明服务或重复全量测试。

不引入额外 AI API、发布服务器或发布仓库。现有 GitHub 仓库为唯一发布源。任何失败均不应通过重打已发布 tag 或覆盖已发布制品修复。


## 统一执行资源网络的附加门禁（随阶段启用）

- P0 基线只提交、不发版；发版候选需明确实际交付的后端和节点范围、逐项能力与已知限制。尚未完成评审或安全验收的 Relay 不能标为正式可用。
- 当 Endpoint/Relay 独立制品进入产品后，先更新发布资产权威清单、目标平台矩阵、签名/校验、可信接入引导及 manifest 测试，再允许公开。当前五个制品及说明/manifest/SHA256 规则不变，不提前宣布新增制品。
- 新执行契约、连接协商版本、节点身份迁移、双边授权、K1–K10、跨版本兼容、未知结果和升级/回退证据进入发版门禁；公开 MCP Protocol 1.0 目录仍锁定。安全不兼容或迁移不可回退时阻止发布或明确升级限制。
- 实际 GitHub 制品发布及下载运行验证仍是验收证据；可选 Apple 正式签名与公证不阻塞社区发布。详见 [路线图](../roadmap.md)、[执行契约](../execution-contract.md)、[在线升级](../online-upgrade.md)。


## 可选 Apple 正式分发凭据（默认关闭）

- MACOS_DEVELOPER_ID_P12：Developer ID Application 证书及对应私钥的 PKCS#12 文件，Base64 编码。
- MACOS_DEVELOPER_ID_PASSWORD：PKCS#12 导出密码。
- MACOS_NOTARY_API_KEY_P8：Apple 公证 API 私钥文件，Base64 编码。
- MACOS_NOTARY_KEY_ID 与 MACOS_NOTARY_ISSUER_ID：相应 API Key ID 与 Issuer ID。

只有确需 Apple 正式分发时，由证书所有者设置仓库变量 MAGTERM_FORMAL_SIGNING=true，并通过 GitHub 仓库 Settings → Secrets and variables → Actions 配置，不通过聊天、日志、提交或命令回显传递私钥。CI 使用一次性 keychain 与私有临时文件，始终清理，不上传签名材料。Apple Development 证书不能代替 Developer ID Application；签名配置齐全也不等于实际已公证，必须以 CI 中 Apple Accepted、stapler、spctl 和资产校验的实际证据为准。

发布耗时以 GitHub Actions 实际 createdAt、job/step startedAt/completedAt 与 Release publishedAt 统计；区分排队、普通 CI、制品构建、上传发布，不因测量新增工作流或远程步骤。


## 社区签名身份（一次性初始化）

社区签名证书由项目所有者生成并长期保存，公钥证书提交为 scripts/signing/community.pem；对应私钥的加密 PKCS#12 和密码分别配置为 GitHub Actions Secrets MACOS_COMMUNITY_P12（Base64）和 MACOS_COMMUNITY_PASSWORD。仅公钥证书可以进入 Git；私钥、导出文件、密码不得进入 Git、聊天或日志。证书更换是显式身份迁移，不能在每次 CI 自动创建。

发布 runner 使用临时 Keychain 导入身份，按证书指纹签署 App 和 macOS CLI；清理临时 Keychain。不添加系统信任根，不关闭 Gatekeeper，不执行 Apple 公证。Manifest 声明 community 签名及证书指纹。证书未配置或私钥不匹配时禁止发布。

已有 Apple Development 安装不能自动换成社区证书。确认新发行包来源与 SHA256，退出应用并结束任务，备份旧 App 和数据，手动迁移后按系统提示授权，再检查健康状态和真实辅助功能/屏幕录制。之后的自动更新必须满足当前证书的 designated requirement。固定签名身份有助于保持 TCC，但真实两版本授权连续性须在实际授权后验证；不保证所有 macOS 版本或安全政策均无提示。
