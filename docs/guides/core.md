---
name: core
description: 选择命令、核对工作区、确定查询范围与写入授权
commands:
  - usage
  - version
  - auth login
  - auth whoami
  - auth list
  - auth default
  - issue list
  - issue get
  - issue search
  - issue update
  - issue attach
  - issue comment add
  - favorite list
  - project get
  - document update
---

# 命令发现与选择

已知命令直接执行；不确定时按需查看：

```bash
linear                       # 根领域导航
linear issue                 # 领域子命令导航
linear issue comment         # 嵌套命令组导航
linear issue create --help   # 单命令参考
linear usage --json          # 实时命令树（顶层 {distribution, contract, command, subcommands}）与能力元数据
linear usage --summary -j    # 精简目录（顶层 {distribution, contract, commands, ...}）与写回执样例
```

## 选择入口

常见操作用专用命令；精确字段、少见筛选和跨实体查询用 `linear api`。只有专用命令未覆盖的写入才用原生 mutation（需显式 `--unprotected`），不绕过已有命令的名称解析、输入校验、原值比较或读回。GraphQL 用法见 `linear guide graphql`。

受保护更新、批量 NDJSON 写入与效果码说明见 `linear guide automation`。

以下名称相近，但操作不同：

- `project update` 修改项目（Project），读取项目进展用 `project get <id> --include updates`；`initiative get <id> --include updates` 同理。发布进展或未覆盖的增删改走 `linear api`。
- 项目的短简介是 `description`（上限 255 字符），长正文是 `content`（Overview）。正文更新用 `--content`／`--content-file` 或 `--replace-old`／`--replace-new`；先用 `project get <id> --json` 取 `meta.hashes` 或保存 `--base-file`。
- `issue update --label` 和 `project update --label` 替换完整标签集（需 `--base-file` 或 `--unprotected`）；日常增删标签优先用原生增量 `--add-label`／`--remove-label`，不覆盖他人并发修改。
- `issue attach` 上传本地文件并创建侧栏附件（Attachment）；如需在正文或评论中内联文件链接，先运行 `linear upload <file>`（或 `--json` 取 `data.assetUrl`）再写入返回的 `assetUrl`。材料放置见 `linear guide issue-authoring`。

## 授权与身份

用户明确要求按给定内容创建或修改即构成授权，无需重复确认；调查、查看和起草不授权写入。只在未决信息会改变目标、责任、访问范围或业务结果时展示草稿或变更摘要并确认，措辞细节直接处理。

`writes: true` 表示命令能修改远端状态。能力元数据、跳过删除确认的 `--yes`（`-y`）和 JSON 输出都不构成授权。

用与后续命令相同的凭据和工作区参数运行 `auth whoami --json`，核对工作区 slug `organization.urlKey` 与稳定 `organization.id`：

- 使用已存凭据时，`auth list` 仅查看本地凭据库存，不触碰密钥环与网络。`--workspace <slug>` 选择单次命令身份，无需改默认工作区。
- `LINEAR_API_KEY` 与 `--workspace` 互斥；使用环境密钥时，不带 `--workspace` 核对身份。
- `source=shared_readonly` 表示共享查询。`viewer` 和用户列表里的 `isMe` 指向密钥签发人。查询自己的待办、收藏或写入前，先用个人凭据登录并核对 `viewer.id`。
- 浏览器登录用 `auth login --oauth`，需要环境变量 `LINEAR_OAUTH_CLIENT_ID`。远端可加 `--no-browser`，让用户在原终端粘贴回调地址，不通过聊天转交授权码。`auth whoami --json` 返回 `source: "oauth"`，`auth key` 不导出令牌。
- 遇到 401 时先检查凭据来源。`LINEAR_API_KEY` 优先于已保存的登录凭据，重新登录不会替换环境变量。保存个人密钥用 `auth login`（交互终端）或 `auth login --key-stdin`（无交互），不把密钥放进命令行参数。`--plaintext` 会将密钥明文写入文件。

身份不匹配、凭据损坏或密钥环锁定时，CLI 直接返回 `AuthError`（退出码 `4`），不会静默回退到其他工作区或 OAuth 客户端凭据。

`auth whoami` 的 `admin` 仅表示成员角色，不代表 API 密钥的权限范围。若遇到权限拒绝，不要换凭据重试；请有权限的成员在 Linear 界面处理后再引用目标对象。

## 从 URL 定位对象

Issue、Project、Initiative 和 Document 的 `get`、`update` 都接受 Linear URL。`issue delete` 接受 Issue URL，`favorite add` 接受 Issue 或 Project URL。如果链接指向其他工作区，CLI 返回 `ConflictError`（退出码 `6`）。

## 确定查询范围

- `issue list` 默认 `--limit 50`，完整翻页传 `--all`。未传 `--team`、`--all-teams` 与 `--filter` 时，沿用 `LINEAR_TEAM_KEY` 或 `.linear.toml` 中的 `team_key`。
- 个人未开始待办：`linear issue list --team ENG --assignee self --state-type unstarted`。团队状态用 `team states <team> --json` 查询，完整成员列表用 `user list --all --json` 查询。
- 按已知编号或 URL 精确批量读取用 `issue list --id`／`--id-file` 或 `--url`／`--url-file`（不可与筛选、排序或 `--limit` 混用）；全文搜索用 `issue search <text>`（默认跨团队，`--team` 使用 `filter` 严格限定团队）。
