# Issues

Magterm 自带的本地 Issue 管理界面。不是 GitHub 集成，不依赖第三方账号、服务或新增运行时中间件。

## 入口与生命周期

桌面侧栏 Issues、手机 Issues 面板、AI 的 issue 能力操作同一份数据。旧 Memo/Inner Box 直接作为 Issue 展示；升级时原位增加元数据列与追加式时间线，不改变原编号、正文、状态、作用域和已关联 AX 证据。旧 memo/feedback 调用保留兼容，不再作为独立产品入口。消息 Inbox 仍只处理会话消息。

- Open / Closed：按原状态映射；已领取和待发版事项仍是 Open。
- New issue、标题/正文、Labels、Assignee、搜索、评论、关闭、重开。
- 自动安灯和主动反馈进入同一 Issues 界面的待审区。主人可创建 Issue、按编号归并到既有 Issue、忽略或恢复。原始证据仅主人可见，不因归并泄露给 AI；共享正文由主人明确确认。
- 一个 Issue 只有一个领取人，竞争领取只有一个成功。主人可以重新指派；AI 只能处理当前授权工作区和节点中的事项，身份由网关解析。
- 处理代码事项时提交完整修复 commit SHA 与验收证据，置为待发版；不能提前以已完成关闭。非代码事项可用验收证据关闭；重复或不计划处理须给出原因。重开保留时间线。
- 正式发布流程核对已公开 Release、不可变 tag、manifest、CI/制品门禁与修复 SHA 祖先关系，随后关闭匹配的待发版事项。发布失败或修复不在发布提交内则保留 Open。人工验收说明不等同于自动证明所有现场行为成功。

## AI 操作

沿用公共 exec 原语；通过 nodes 发现操作 Schema，无第六个公共工具。新客户端统一使用以下操作：

| 操作 | 参数示例 |
| --- | --- |
| issue.create | title, body, labels, kind, workspace, node；request_id 放外层用于幂等重试 |
| issue.list | status=open/closed/all, query, label, assignee, limit, before_seq |
| issue.get | id（mm_…、#编号或纯数字）, before_seq（评论分页） |
| issue.update | id, action=claim/unclaim/assign/edit/comment/ready/close/reopen；其他参数取决于 action |
| issue.report | body, kind, intent, workaround, expectation；进入待审反馈 |

示例：先通过 collab/checkin 建立可核验的会话身份，再调用：

```text
exec(capability="issue", operation="list", arguments={"status":"open","label":"bug"})
exec(capability="issue", operation="update", arguments={"id":"#42","action":"claim"})
exec(capability="issue", operation="update", arguments={"id":"#42","action":"comment","comment":"已复现，正在修复"})
```

也可直接使用 issue/claim、issue/comment、issue/ready 等薄别名。交班并追加事项评论：

```text
exec(capability="collab",operation="done",arguments={"summary":"已验收","issue":"#42"})
```

主人指派后通过顺风消息和 HUD 提示；ready 后不再提示待处理。保持五原语公共 Schema 不变。

## 发布与本地数据

研发仓库执行 `make release VERSION=X.Y.Z`，若本机已提供 Issues API 且有匹配待发版事项，则等待正式发布门禁成功后关单。若首次升级前旧网关无 Issues API，或发布时本机离线，则在正式发布和升级后运行 `make issue-close-release VERSION=X.Y.Z` 补做校验及关单。重复执行不会重复关闭。

运行时 Issues 仅使用本机 SQLite；发布校验复用既有 GitHub Release 通道，不把事项或凭据上传到 GitHub。列表使用游标及轻投影，评论按页读，不整页重建全部历史。
