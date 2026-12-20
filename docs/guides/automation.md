---
name: automation
description: 保存原值快照、执行原值比较并解释 JSON 写入效果与分页
commands:
  - api
  - version
  - rate-limit
  - issue list
  - issue get
  - issue create
  - issue update
  - issue comment add
  - issue comment update
  - issue comment get
  - issue comment resolve
  - favorite list
  - favorite add
  - favorite remove
  - project list
  - project get
  - project update
  - initiative list
  - initiative get
  - initiative update
  - document list
  - document create
  - document get
  - document update
---

# 无人值守执行与写入结果

自动化脚本写入前，先用 `linear version --json` 确认 `.contract == 2`。

## 保存讨论开始时的依据

单对象读取统一返回 `{data, meta}`，其中 `meta.organization` 保存稳定工作区身份，`meta.hashes` 保存各受保护长文本字段的依据令牌（`v2:...`），`meta.omitted` 列出默认省略的子连接。

| 读取入口                               | 受保护长文本字段         | 对应更新入口           |
| -------------------------------------- | ------------------------ | ---------------------- |
| `issue get <issue> --json`             | `description`            | `issue update`         |
| `issue comment get <commentId> --json` | `body`                   | `issue comment update` |
| `project get <project> --json`         | `description`、`content` | `project update`       |
| `initiative get <initiative> --json`   | `description`、`content` | `initiative update`    |
| `document get <document> --json`       | `content`                | `document update`      |

在讨论或编辑前保存完整快照（不要加 `--fields`，含 `meta.fields` 的裁剪快照会被 `--base-file` 拒绝）：

```bash
linear issue get ENG-123 --json > original.json
linear issue update ENG-123 \
  --base-file original.json --body-file desired.md --json > result.json
```

也可以直接传递依据令牌 `--if-match description=<token>`，或对唯一片段做免 `base-file` 的局部替换（若同时显式传了 `--if-match` 或 `--base-file`，仍会按最终快照严格校验）：

```bash
linear issue update ENG-123 \
  --replace-old "旧片段" --replace-new "新片段" --json
```

离散标量与引用字段（如 `title`、`priority`、`state`、`assignee`、`delegate`）默认免 `--base-file`，可用 `--expect field=value` 附加写前条件（引用字段按 ID 比较，值为空写 `--expect assignee=` 或 `--expect delegate=`），或用 `--expect-field <field>` 对照 `--base-file` 中的同一字段。

## CLI 能检查什么

如果读取后还需解析名称、打开编辑器、上传文件或分页检查行内评论，CLI 会在提交前重新读取相关字段。发现原值冲突时返回 `ConflictError`（退出码 `6`），不发送更新请求。Linear 不会锁定对象，最后一次检查与写入之间仍可能有其他人修改。

- 替换整段长文本用 `--if-match` 或 `--base-file`。替换整组标签（`--label`）或项目团队（`project update --team`）只能用 `--base-file` 检查原值。移动单条 Issue 到其他团队时，可用 `--base-file` 配合 `--expect-field team` 检查原团队。
- `--unprotected` 仅跳过原值比较，不跳过身份、归档拒写、跨工作区 URL 核对等校验。**`document update` 修改 `content` 时的开放行内评论锚点守卫只能由 `--allow-anchor-loss` 放行，`--unprotected` 不会跳过。**
- `issue update` 与 `project update` 的 `--add-label`／`--remove-label` 均使用原生增量 mutation，不覆盖他人并发添加的标签。
- `issue relation add` 检查唯一性与非自指；`issue relation delete <issue> <type> <related>` 按边三元组幂等删除，边不存在时返回 `effect: "none"`。
- `issue comment resolve` 校验 `--resolving-comment` 是同一根评论的回复；已按同一结论解决时返回 `effect: "none"`，尝试更换已结案线程结论会被拒绝。
- `linear api` 的 mutation 必须显式传 `--unprotected`，且不提供领域校验或写后读回。

## 机器输出、写入效果与退出码

- 单 ID 专用更新返回 `{ok, effect, data, changes, verification?}`，默认不回显多份长文本全文；创建、上传（`upload`）、关系与评论解决等单动作写入返回 `{ok, effect, data}`（无 `changes`，且 `issue create` 的 `data` 仅含最小字段，核对写入属性请再读回）。所有更新类命令在 `--quiet` 下仅当 `effect == "applied"` 时输出主标识，无变更时静默。
- 多 ID 幂等批写（`issue update K1 K2 ...`、`favorite add K1 K2 ...`、`favorite remove K1 K2 ...`）在 `--jsonl` 下流式输出 NDJSON（拒绝 `--json`、`--output`、`--spill` 与 `--fields`），并在派发下一条 mutation 前立即 `flush` stdout；每行格式为 `{"id":"...","status":"completed|failed|unknown|unattempted","effect":"applied|none|unknown","data":...,"error":...}`（无 `ok`，按 `.status` 判断）。遇 `unknown` 立即停止后续派发，将剩余 ID 记为 `unattempted` 并以退出码 `7` 退出；至少有一项实际写入生效（`effect: "applied"`）且存在失败时返回退出码 `8`，全部效果为 `none` 时返回首个失败对应的退出码。
- 回执输出中断时，CLI 停止处理后续 ID。缺少回执的那条写入可能已经生效，按 stderr 中的 ID 读回核对，不要整批重跑。
- `--json` 永不自动落盘；需要写盘时显式传 `--output <path>`（stdout 留空）或 `--spill <dir>`（stdout 输出 `{path, bytes, sha256}`，文件权限 `0600`，不改动已有目录权限）。`auth key`、`upload`、多 ID 批写与失败回执禁止 `--output`/`--spill`。
- 单次调用最多允许 1 个 stdin 消费者；正文参数的字面语义见 `linear guide markdown`。

| 写入效果 `effect` | 退出码优先级 | 下一步动作                                                                             |
| ----------------- | -----------: | -------------------------------------------------------------------------------------- |
| `unknown`         |          `7` | 无法确认远端结果；停止自动重试，先按稳定 ID 读回对账                                   |
| `applied`（失败） |          `8` | 写入已确认但读回不一致／不可用或后续步骤失败，勿重发                                   |
| `none`            |   其他错误码 | 无远端写入：`2` 校验、`3` 不存在／歧义、`4` 认证、`5` 网络／限流、`6` 冲突、`124` 超时 |

退出码 `5` 看失败那次输出本身：专用命令看 `error.code`，`RateLimited` 是限流，`NetworkError` 是网络故障；`linear api` 收到 GraphQL 响应时原样透传，看 `errors[]` 是否标明限流：`extensions.code` 为 `RATELIMITED`、`extensions.type` 为 `ratelimited`，或像搜索接口那样只在 `message` 里写 rate limit；没收到合法响应时输出 CLI 失败信封，同样看 `error.code`。不要事后用 `linear rate-limit --json` 归因：它查的是查询当时的额度，还会再消耗一次请求。

写后读回对长文本按 Markdown 等价比较（规则见 `linear guide markdown`），Linear 的等价改写列入 `verification.normalizedFields`，其余字段做精确比较；遇到短暂旧值按 `[250ms, 500ms, 1000ms, 2000ms]` 退避重读（总上限 `10s`），仍失败时返回 `VerificationError`（退出码 `8`，`error.details` 含 `verification` 与按实体字段名排序的 `fields`）。

## 限流与重试

安排批处理前直接用 `linear rate-limit --json` 查看剩余额度（输出自动省略 `identifier`，避免泄露 API 密钥）。

专用命令与 `linear api` 共用同一传输层：默认单次逻辑请求总预算 `60s`（可用 `--timeout` 调整），同一凭据下，`query` 在连接或读取响应失败、HTTP 429／502／503／504 与错误全是限流时重试，一轮最多尝试 3 次（含首次），遵守 `Retry-After`；响应带非空 `data`、或混有其他错误时不再重试，原样返回部分数据与错误。OAuth 应用身份的令牌被拒时，CLI 会换新令牌后重发 query，规则见 SPEC 第 7.3 节。**绝不重试 `mutation`**，并禁止 `307`/`308` 自动重放 POST。

## 分页与批量读取

列表命令默认 `--limit 50`，返回 `{nodes, pageInfo, meta}`（含 `meta.organization`）；全量翻页传 `--all`。使用完整集合前检查 `.pageInfo.hasNextPage == false`。

按编号查 Issue 用 `issue list --id` 或 `--id-file <path|->`（每行一个编号），支持迁移前的旧编号，不能与筛选或 `--limit` 混用。即使只传一个编号，JSON 也包含 `resolutions` 和 `reconciliation`，`pageInfo` 的游标为 `null`。

**退出码为 `0` 也可能有编号未找到。** 检查 `reconciliation.notFound`，从 `resolutions` 中筛出 `status` 为 `not_found` 的 `input`。

只有 GraphQL 报查询复杂度超限且未返回部分数据时，CLI 才会拆批并调小 `first`。HTTP 429 不会触发拆批。
