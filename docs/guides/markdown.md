---
name: markdown
description: 通过 API 编写 Linear 提及与可折叠正文，查找真实成员 URL
commands:
  - issue get
  - issue create
  - issue update
  - issue comment add
  - issue comment update
  - document create
  - document update
  - project update
  - initiative update
  - user list
---

# Linear Markdown

本指南说明通过 CLI 提交 Markdown 时的提及、折叠与格式边界。CLI 原样传递正文，提及由 Linear 服务端解析。

## 提及成员与资源

提及成员时写入查询返回的完整 Linear 资料 URL；命名成员链接同样会触发提及。不要写裸 `@name`。

用 `linear user list --with-teams --json`（含已停用成员加 `--include-disabled`）核对 `id`、名称与邮箱后，原样复制 `url` 字段，不手工拼接：

```text
https://linear.app/acme/profiles/someuser 请确认这个接口的验收标准。
```

引用 Issue 时从 `linear issue get <id> --fields url --json` 获取完整 URL 写入正文。不要自动替换日志、代码或引文里的 `@name`。

## 折叠长内容

Issue 描述、评论和文档正文使用 `+++` 折叠块，结论、阻塞与待办留在折叠块之外（不要用 HTML `<details>`）：

```text
+++ 服务器日志

这里放长日志或辅助证据。

+++
```

## 提交、编辑器与读回边界

- 行内参数 `--body`／`--description`／`--content` 一律按字面文本处理，不解析 `@file` 或 `-`；多行正文请走 `*-file <path|->`（UTF-8）或 `--edit`。
- `--edit` 按 `git config --global core.editor` → `$EDITOR` → `$VISUAL` 解析并按 POSIX 引号拆分为 argv（支持 `code --wait`）；编辑前冻结当前令牌，编辑后经最终窄读检测并发修改。
- 原始值保护始终字节精确比较。写后读回时，Issue `description`、Document／Project／Initiative `content` 与 Comment `body` 使用有方向 Markdown 等价比较，接受 Linear 已知改写：列表符号转 `*`、链接 URL 百分号编码、空行规范化与列表紧凑／松散切换，以及把写入的成员资料 URL（裸 URL 或任意文字的链接）改为 `@handle` 提及（反向或 handle 不同仍判为不一致）。
- 导出的 Markdown 不是富文本无损备份；涉及成员提及或行内评论锚点时，下一次受保护编辑必须使用 `get --json` 最新读回的服务端值，详细保护规则见 `linear guide automation`。
- Document 修改 `content` 会强制检查活动行内评论锚点，仅 `--allow-anchor-loss` 可放行（`--unprotected` 不跳过）。
