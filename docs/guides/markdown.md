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

用 `linear user list --all --include teams --json` 核对 `id`、名称与邮箱，原样复制 `url` 字段。查已停用成员时加 `--include-disabled`。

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
- `--edit` 依次查找 `git config --global core.editor`、`$EDITOR`、`$VISUAL`，按 POSIX 引号规则解析参数（支持 `code --wait`）。CLI 在打开编辑器前记录原值，提交前重新读取并检查是否有人修改。
- 原值比较始终字节精确比较。写后读回时，Issue `description`、Document／Project／Initiative `content` 与 Comment `body` 使用有方向 Markdown 等价比较，接受以下 Linear 已知改写（反方向改写、目标 URL 或文本语义变化仍判为不一致）：
  - **列表与任务列表**：无序列表符号统一为 `*`、列表紧凑／松散切换（如嵌套引用块前插空行）、GFM 任务列表 `[x]` 转为 `[X]`。
  - **GFM 表格**：分隔行归一并去掉列对齐标记（如 `| :--- | ---: |` 改为 `| -- | -- |`）。
  - **链接与自动链接**：链接／图片 URL 非 ASCII 字符百分号编码及加尖括号（`(<url>)`）；裸域名与裸 `http(s)://` URL 自动转为链接；邮箱自动链接 `<user@example.com>` 转为 `[user@example.com](<mailto:user@example.com>)`；已引用的参考式链接（`[text][ref]` + `[ref]: url`）展平为行内链接并移除已消费的参考定义；链接标题属性（`[text](url "title")`）被 Linear 移除。注意：外链图片 URL 会被 Linear 异步转存到 `uploads.linear.app`，该 URL 改写不在等价规则内。
  - **Linear 站内资源链接与提及**：裸 Issue URL 改为 `[<ID>](<url>)`；裸 Project／Document／Initiative URL（含 `/overview` 等子路径）改为 `[<对象标题>](<url>)`（要求 URL 一致）；成员资料 URL（裸 URL 或任意文字的链接）改为 `@handle` 提及（要求 handle 一致）。
  - **强调与行内代码**：加粗、斜体与粗斜体（含嵌套）块内的行内代码被拆出强调（如 ``**对 `2015` 生效**`` 改为 ``**对** `2015` **生效**``、``*斜体 `code` 文*`` 改为 ``*斜体* `code` *文*``、``***粗斜 `code` 文***`` 改为 ``***粗斜*** `code` ***文***``）。
  - **换行、空白与 HTML 实体**：BOM、CRLF／CR 与首尾空行规范化；CommonMark 反斜杠硬换行（行尾 `\`）转为普通换行（双空格硬换行由 Linear 原样保留）；普通正文中的 HTML 实体（如 `&amp;`、`&lt;tag&gt;` → `<tag>`、数字实体）有方向解码（代码块内、反斜杠转义或二次编码实体以及改变 Markdown 语义的解码仍判为不一致）。
- 导出的 Markdown 不是富文本无损备份；涉及成员提及或行内评论锚点时，下一次受保护编辑必须使用 `get --json` 最新读回的服务端值，详细保护规则见 `linear guide automation`。
