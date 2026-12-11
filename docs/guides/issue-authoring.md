---
name: issue-authoring
description: Issue 的责任归属、持久证据、验收依据与后续交接
commands:
  - project list
  - project get
  - initiative list
  - initiative get
  - document list
  - document get
  - issue list
  - issue search
  - issue create
  - issue update
  - issue get
  - issue comment add
  - issue comment get
  - issue comment update
  - issue comment resolve
  - issue attach
  - upload
  - download
---

# 编写可独立交接的 Issue

正文说明具体情景、问题、当前结论和要解决的工作，让没有前情的同事也能接手。只保留会改变问题理解、处理范围或后续决定的信息；证据和验证细节放评论或附件。预期行为写到可核验的程度，信息不足时直接列出缺口并区分事实与推测。

## 责任与范围

负责人、状态、优先级和项目（Project）归属使用原生属性，正文解释问题和范围。用户未指定项目时，定归属前按顺序查看：

1. `linear project list --all --json`：当前凭据可见的项目目录与短简介 `description`。
2. `linear project get <id> --include teams --json`：读取长正文 `content`（项目边界与承接安排）及关联团队。
3. `linear initiative get <id> --json`：读取跨项目分流条件。
4. `linear issue list --url <稳定来源 URL> --json` 或 `linear issue search <关键词>` 查重。

创建 Issue 时用 `issue create --team <key> --title <标题> --body-file body.md --json`；不希望套用团队默认模板时加 `--no-use-default-template`。需要基于已有父 Issue 创建子任务时传 `--parent <id>`，未显式传 `--project` 时会自动继承父 Issue 的项目。需要委派给工作区 Agent 账号（`user list --json` 中 `app: true` 且 `isAssignable: true`）时传 `--delegate <agent>`（与人类负责人 `--assignee` 相互独立，更新时可用 `--clear-delegate` 清空）；设置或变更 `delegate` 可能直接启动该 Agent 的会话。

## 证据放置

把复现或验收必需的材料放在接手者可访问的位置，并写明用途与验证范围：

- 侧栏附件：用 `linear issue attach <issue> <file> --title <标题> --json` 上传并挂载，上传与挂载保留独立效果回执（上传成功但挂载失败时返回 `effect: "applied"` 与 `assetUrl`，可用 `issue attach <issue> <assetUrl>` 补挂）。
- 外部链接：同一命令第二个参数传 http(s) URL，`linear issue attach <issue> <url> --title <标题> --json` 关联 PR、日志或文档。
- 正文／评论内联文件：先运行 `linear upload <file> --json` 取得 `data.assetUrl`（文本模式直接输出 `assetUrl`），再把 Markdown 链接写入 `--body-file`。`upload` 禁止 `--output`／`--spill`，预签名 `uploadUrl` 永不落盘。
- 引用其他 Issue 时写成完整 Markdown 链接 `[ENG-123](https://linear.app/<workspace>/issue/ENG-123)`，URL 的取法见 `linear guide markdown`。
- 下载托管附件用 `linear download <url> -o <path> --json`；CLI 仅向 HTTPS `*.linear.app` 域发送鉴权头，跨站重定向自动剥离。

上传前先移除凭据与非必要个人数据。

## 维护正文与讨论

编辑已有正文前，先用 `linear issue get <issue> --json > original.json` 保存完整快照（不要加 `--fields`），或记下 `meta.hashes.description`，再用 `issue update --base-file original.json --body-file desired.md --json` 提交；局部微调可直接用 `--replace-old`／`--replace-new`。详细保护与冲突处理见 `linear guide automation`，Markdown 提及与折叠语法见 `linear guide markdown`。

讨论形成结论后，用 `issue comment resolve <rootCommentId>` 收束线程；如需指定结论回复，先在同一根评论下发回复再传入 `--resolving-comment <replyId>`：

```bash
set -euo pipefail
linear issue comment add ENG-123 --parent "$ROOT_ID" --body-file conclusion.md --json > reply.json
REPLY_ID=$(jq -er 'select(.ok == true) | .data.id' reply.json)
linear issue comment resolve "$ROOT_ID" --resolving-comment "$REPLY_ID" --json
```

结论回复必须是同一根评论的直接回复；已用同一结论解决的线程再次执行会返回 `effect: "none"`。如需重新打开，运行 `issue comment resolve <rootCommentId> --reopen`。

取消、判重或改派前，先用 `linear issue get <issue> --include context --json` 检查子任务、关系、他人评论与历史变更（`context` 涵盖除 `documents` 外的全部连接，其中 `history` 包含已归档的历史记录，以及操作人、Project、Cycle、标签和关联的变更），并在关闭评论里说明原因与去向。
