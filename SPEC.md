# Linear CLI v2 契约规范

本文件是 `jihuanshe/linear` 的冻结行为契约（`contract: 2`，见 [RFC #128](https://github.com/jihuanshe/linear/issues/128)）。

## 1. 适用范围

契约只约束可观察行为：参数、stdin、环境变量和文件进，stdout、stderr、退出码、写入效果和 Linear 状态出。[conformance/](conformance/) 黑盒用例是语言无关的验收依据。`contract: 2` 的命令和机器输出不兼容 v1，第 2.12 节列出已移除的 v1 命令及替代路径；已保存的凭据文件与系统密钥环条目继续按第 7 节读取。

## 2. 正式命令与输出模式

每个命令只有一个正式名称，不提供别名。v2 不向各域注入 `<domain> usage` 子命令，统一通过 `linear <domain> [--json]` 或 `linear usage [domain]` 发现。

- `usage --json` 不列出 `usage` 自身。
- `outputModes` 取值：`text`、`json`、`jsonl`、`raw`、`quiet`。不支持的输出模式必须在认证、读文件或任何远端请求之前以退出码 `2` 拒绝。

### 2.1 `issue`

| 正式路径                               | writes | interactive | outputModes             | 关键参数与语义                                                                                                                                                                                                                                                                                                                                                                                                  |
| -------------------------------------- | ------ | ----------- | ----------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `linear issue list`                    | false  | false       | `text,json,jsonl,quiet` | 默认 `--limit 50`（显式 `--all` 全翻，拒绝 `--limit 0`）；支持 `--id` / `--id-file <path\|->`、`--url` / `--url-file <path\|->`、`--include` / `--full`、`--filter <json\|@file\|->`、`--team`、`--project`、`--state`、`--state-type`、`--priority`（`-p`）、`--assignee`、`--delegate`、`--label`、`--cycle`、`--milestone`、`--updated-since`、`--all-teams`、`--sort`、`--include-archived`、`--unassigned` |
| `linear issue get <id>`                | false  | false       | `text,json,quiet`       | 严格接收 1 个 ID；默认省略深层连接并在 `meta.omitted` 列出；支持 `--include` / `--full`、`--web`                                                                                                                                                                                                                                                                                                                |
| `linear issue search <text>`           | false  | false       | `text,json,jsonl,quiet` | 默认跨团队；支持 `--team`、`--include-archived`、`--include-comments`、`--limit`、`--all`；搜索限流文案归类为 `RateLimited`                                                                                                                                                                                                                                                                                     |
| `linear issue create`                  | true   | false       | `text,json,quiet`       | 非交互创建；支持 `--team`、`--title`、`--body` / `--body-file <path\|->`、`--edit`、`--priority`（`-p`）、`--estimate`、`--due-date`、`--state`、`--assignee`、`--delegate`、`--project`、`--parent`、`--milestone`、`--cycle`、`--label`、`--no-use-default-template`                                                                                                                                          |
| `linear issue update <id...>`          | true   | false       | `text,json,jsonl,quiet` | 单 ID 返回写回执对象；多 ID 仅开放幂等赋值（含 `--delegate`）、清空（`--clear-assignee`、`--clear-delegate` 等 `--clear-*`）与增删标签并流式输出 NDJSON（见第 4.6 节）；保护规则见第 6 节                                                                                                                                                                                                                       |
| `linear issue delete <id>`             | true   | true        | `text,json,quiet`       | 软删除（`--permanent` 永久删除）；非 TTY 需 `--yes` 跳过确认                                                                                                                                                                                                                                                                                                                                                    |
| `linear issue attach <id> <file\|url>` | true   | false       | `text,json,quiet`       | 第二个参数是 http(s) URL 时关联外部链接（支持 `--metadata`），否则上传本地文件（支持 `--content-type`、`--public`，保留独立上传回执与可见性检查）；均支持 `--title`、`--subtitle`                                                                                                                                                                                                                               |

### 2.2 `issue comment`

| 正式路径                            | writes | interactive | outputModes       | 关键参数与语义                                                                                                         |
| ----------------------------------- | ------ | ----------- | ----------------- | ---------------------------------------------------------------------------------------------------------------------- |
| `linear issue comment get <id>`     | false  | false       | `text,json,quiet` | 严格 1 个评论 UUID，返回 `meta.hashes.body`                                                                            |
| `linear issue comment add <issue>`  | true   | false       | `text,json,quiet` | 支持 `--body` / `--body-file <path\|->`、`--edit`、`--parent <comment-id>`（校验线程根）、`--quoted-text`；不支持多 ID |
| `linear issue comment update <id>`  | true   | false       | `text,json,quiet` | `body` 为受保护长文本，支持 `--if-match` / `--base-file` / `--unprotected` 与 `--replace-old` / `--replace-new`        |
| `linear issue comment delete <id>`  | true   | true        | `text,json,quiet` | 非 TTY 需 `--yes`                                                                                                      |
| `linear issue comment resolve <id>` | true   | false       | `text,json,quiet` | 标记根评论已解决，支持 `--resolving-comment <id>`；`--reopen` 取消解决状态                                             |

### 2.3 `issue relation`

| 正式路径                                                | writes | interactive | outputModes       | 关键参数与语义                                                                                                                                     |
| ------------------------------------------------------- | ------ | ----------- | ----------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `linear issue relation add <issue> <type> <related>`    | true   | false       | `text,json,quiet` | `type` 为 `blocks` / `blocked-by` / `related` / `duplicate` / `similar`；校验唯一性与非自指                                                        |
| `linear issue relation delete <issue> <type> <related>` | true   | false       | `text,json,quiet` | 按边三元组幂等删除关系；删除成功返回 `effect: "applied"` 与 `data: {id, deleted: true}`，边不存在返回 `effect: "none"` 与 `data: {deleted: false}` |

### 2.4 `favorite`

| 正式路径                             | writes | interactive | outputModes             | 关键参数与语义                                                                                                                      |
| ------------------------------------ | ------ | ----------- | ----------------------- | ----------------------------------------------------------------------------------------------------------------------------------- |
| `linear favorite list`               | false  | false       | `text,json,jsonl,quiet` | 支持 `--type issue\|project`、`--limit`、`--all`；节点包含 `createdAt`，`--json` 含 `meta.organization`                             |
| `linear favorite add <target...>`    | true   | false       | `text,json,jsonl,quiet` | 支持 `--folder <name>`；先查去重保持幂等；支持 `--type issue\|project` 对裸 UUID／名称消歧（歧义退出码 `3`）；多目标输出流式 NDJSON |
| `linear favorite remove <target...>` | true   | false       | `text,json,jsonl,quiet` | 先查去重保持幂等；支持 `--type issue\|project` 消歧；多目标输出流式 NDJSON                                                          |

### 2.5 `project`

| 正式路径                     | writes | interactive | outputModes             | 关键参数与语义                                                                                                                                                   |
| ---------------------------- | ------ | ----------- | ----------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `linear project list`        | false  | false       | `text,json,jsonl,quiet` | 支持 `--team`、`--status`、`--lead`、`--include-archived`、`--limit`、`--all`                                                                                    |
| `linear project get <id>`    | false  | false       | `text,json,quiet`       | 严格 1 个 ID；默认不翻项目下全部 Issue；支持 `--include teams,updates,issues,labels,milestones,documents`、`--full`、`--web`                                     |
| `linear project update <id>` | true   | false       | `text,json,quiet`       | 支持 `--description` / `--description-file`（上限 255 字符）与 `--content` / `--content-file`；`teams`/`labels` 支持增量 `--add-*`/`--remove-*` 与受保护全量替换 |

### 2.6 `initiative`

| 正式路径                        | writes | interactive | outputModes             | 关键参数与语义                                                                                                                    |
| ------------------------------- | ------ | ----------- | ----------------------- | --------------------------------------------------------------------------------------------------------------------------------- |
| `linear initiative list`        | false  | false       | `text,json,jsonl,quiet` | 支持 `--status`、`--owner`、`--include-archived`、`--limit`、`--all`                                                              |
| `linear initiative get <id>`    | false  | false       | `text,json,quiet`       | 严格 1 个 ID；续页不重拉正文、`--web` 不拉正文、已翻完子连接不重置 `after`；支持 `--include projects,updates,documents`、`--full` |
| `linear initiative update <id>` | true   | false       | `text,json,quiet`       | 支持 `--description` / `--description-file`（上限 255 字符）与 `--content` / `--content-file`；保护规则见第 6 节                  |

### 2.7 `document`

| 正式路径                      | writes | interactive | outputModes             | 关键参数与语义                                                                                                                                                                       |
| ----------------------------- | ------ | ----------- | ----------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `linear document list`        | false  | false       | `text,json,jsonl,quiet` | 支持 `--project`、`--issue`、`--initiative`、`--include-archived`、`--limit`、`--all`                                                                                                |
| `linear document get <id>`    | false  | false       | `text,json,quiet`       | 严格 1 个 ID；续页不重拉正文、`--web` 不拉正文；支持 `--include comments`、`--full`                                                                                                  |
| `linear document create`      | true   | false       | `text,json,quiet`       | 必填 `--title` 与三选一父对象 `--project` / `--issue` / `--initiative`；支持 `--content` / `--content-file <path\|->`、`--edit`、`--icon`                                            |
| `linear document update <id>` | true   | false       | `text,json,quiet`       | `content` 走 `--content` / `--content-file` 或 `--replace-old` / `--replace-new`；修改 `content` 强制执行行内评论锚点守卫，仅 `--allow-anchor-loss` 可放行（`--unprotected` 不跳过） |

### 2.8 `team`、`user`、`label`

| 正式路径                    | writes | interactive | outputModes             | 关键参数与语义                                                                                     |
| --------------------------- | ------ | ----------- | ----------------------- | -------------------------------------------------------------------------------------------------- |
| `linear team list`          | false  | false       | `text,json,jsonl,quiet` | 列出团队                                                                                           |
| `linear team states <team>` | false  | false       | `text,json,jsonl,quiet` | `{nodes, pageInfo, meta: {organization, team: {id, key, name, triageEnabled, defaultIssueState}}}` |
| `linear user list`          | false  | false       | `text,json,jsonl,quiet` | 支持 `--include-disabled`、`--include teams`；节点含 `isAssignable`、`disableReason`、`lastSeen`   |
| `linear label list`         | false  | false       | `text,json,jsonl,quiet` | 支持 `--team`、`--include-archived`、`--limit`、`--all`                                            |

### 2.9 `auth`

| 正式路径                          | writes | interactive | outputModes       | 关键参数与语义                                                                                                                          |
| --------------------------------- | ------ | ----------- | ----------------- | --------------------------------------------------------------------------------------------------------------------------------------- |
| `linear auth login`               | false  | true        | `text,json,quiet` | 隐藏输入 API key 或 Bearer 令牌，非交互用 `--key-stdin`。浏览器登录用 `--oauth`，手动回调加 `--no-browser`。联网核对工作区后保存凭据    |
| `linear auth logout [workspace]`  | false  | false       | `text,json,quiet` | 浏览器登录先吊销授权，成功后删除本地凭据；无法解析的 OAuth 条目直接清理本地记录。其他登录只删除本地凭据。扁平 JSON `{removed, default}` |
| `linear auth list`                | false  | false       | `text,json,quiet` | 仅列本地凭据库存，不触碰密钥环与网络；扁平 JSON `{default, storage, workspaces}`                                                        |
| `linear auth default <workspace>` | false  | false       | `text,json,quiet` | 设置默认工作区；扁平 JSON `{default}`                                                                                                   |
| `linear auth whoami`              | false  | false       | `text,json`       | 扁平顶层 JSON：`{source, workspace, actor, organization, viewer}`                                                                       |
| `linear auth key`                 | false  | false       | `raw,quiet`       | 仅输出手动保存的密钥、Bearer 令牌或 `LINEAR_API_KEY` 原值。浏览器和 client credentials 登录拒绝导出。禁止 `--output`/`--spill`          |

### 2.10 `schema`

| 正式路径                           | writes | interactive | outputModes     | 关键参数与语义                                                                                                                                          |
| ---------------------------------- | ------ | ----------- | --------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `linear schema [Type\|Type.field]` | false  | false       | `raw,text,json` | 无参数输出内嵌 `graphql/schema.graphql`（可配 `-o`）；`Type` 查类型定义，`Type.field` 查字段签名，`--search <pattern> [--limit]` 搜索名称；三种用法互斥 |

### 2.11 顶层工具

| 正式路径                 | writes | interactive | outputModes       | 关键参数与语义                                                                                                                                                                                     |
| ------------------------ | ------ | ----------- | ----------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `linear api <doc\|->`    | true   | false       | `json`            | 原生 GraphQL；`--vars <json\|@file\|->`、`--operation-name`、`--paginate`（支持正向 `first`/`after`、反向 `last`/`before` 与已有 `$after` 游标续翻）、`--unprotected`（mutation 必填，query 拒绝） |
| `linear guide [name]`    | false  | false       | `text,json`       | 支持 `--list`（返回 `rc=0`，`--json` 为 `{guides: [...]}`）、`--toc`、`--section <heading>`                                                                                                        |
| `linear usage [path...]` | false  | false       | `text,json`       | 从实时命令树生成能力元数据；`--summary` 返回精简目录与成功／验证失败样例                                                                                                                           |
| `linear upload <file>`   | true   | false       | `text,json,quiet` | 申请预签名上传并 PUT 文件；`--public`、`--content-type`、`--filename`；`--json` 返回写回执 `{ok, effect, data}`，预签名 `uploadUrl` 永不落盘                                                       |
| `linear download <url>`  | false  | false       | `text,json,quiet` | 下载 Linear 托管附件到 `-o` / `--output <path>`（仅对受信任 Linear 资产域发送鉴权头；`--json`/`--quiet` 须传 `-o`/`--output`，禁止 `--spill`）                                                     |
| `linear version`         | false  | false       | `text,json`       | 扁平顶层 JSON：`{distribution: "jihuanshe/linear", version, contract: 2, commit?, builtAt?, goVersion}`                                                                                            |
| `linear rate-limit`      | false  | false       | `text,json`       | 查询 `rateLimitStatus`，**默认省略 `identifier` 字段**（防止泄露 API key）                                                                                                                         |

### 2.12 已移除的 v1 命令与替代路径

- `issue plan` / `issue apply`：幂等批量操作改用多 ID `issue update` / `favorite add|remove`；跨步骤编排由调用方脚本处理。
- `recipe` 与内嵌 `docs/guides/doctor.md`、`docs/guides/issue-delivery.md`：移除。
- `cycle` 用 `linear api` 查询。`milestone` 改用 `project get <id> --include milestones`。读取 `project-update` 和 `initiative-update` 分别用 `project get <id> --include updates` 和 `initiative get <id> --include updates`。发布进展用 `linear api`。
- `issue pick|title|url|identifier|export`：改用 `issue get --fields` 与 `--if-match` / `--base-file`。
- `project create|delete|teams`：`teams` 并入 `project get --include teams`，其余走 `linear api`。
- `initiative create|delete|archive|unarchive|add-project|remove-project`：走 `linear api`。
- `document delete`、`team create|delete|key|members`、`label create|delete|update|view`：走 `linear api`。
- `auth migrate`：既有明文 `credentials.toml` 继续只读／读写兼容，迁移至密钥环采用显式 `auth logout` + `auth login` 重登。
- `issue history`、`issue comment list`、`issue relation list`：改用 `issue get <id> --include history|comments|relations`，批量用 `issue list --id-file - --include ...`。
- `issue link`：并入 `issue attach <id> <url>`；`issue comment unresolve` 并入 `issue comment resolve --reopen`；`schema dump|type|search|field` 合并为 `schema [Type|Type.field]` 与 `schema --search`。
- 静默别名（`ls`、`view`、`create`、`status`）：移除，只认正式名称。
- `update`、`config`、`completions`：安装升级改由 `install.sh` 与 `mise` 接管；`.linear.toml` / `.config/linear.toml` 读取保持支持。

## 3. 全局选项与参数互斥表

全局选项：`--workspace <slug>`（对应配置 `workspace` 与环境变量 `LINEAR_WORKSPACE`）、`--json`（`-j`）、`--jsonl`、`--quiet`（`-q`）、`--fields <comma-paths>`、`--output <path>`（`-o`）、`--spill <dir>`、`--timeout <duration>`、`--version`、`--help`（`-h`）。

正文与 JSON 输入规则：

- 正文参数 `--body <text>` / `--description <text>` / `--content <text>` **一律按字面文本处理，不解析 `@file` 或裸 `-` 前缀**；文件与 stdin 读取必须走对应的 `*-file <path|->`。
- JSON 对象参数 `api --vars <json|@file|->` 与 `issue list --filter <json|@file|->` 接受内联 JSON 对象、`@file` 路径与 `-`（stdin）。非法 JSON 或非对象（数组、`null`、标量、空串）在认证和联网前以退出码 `2` 拒绝。
- 文件路径参数后紧跟的已知 flag 禁止被吞成文件名。

| 组合                                                                                                                                                               | 规则                                                                                                                   | 失败退出码 |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------- | ---------: |
| 任意两个消费 `-`（stdin）的参数（如 `api - --vars -`、`--body-file - --base-file -`、`--filter - --id-file -`）                                                    | 单次调用最多允许 **1** 个 stdin 消费者                                                                                 |        `2` |
| `--json`、`--jsonl`、`--quiet`                                                                                                                                     | 互相排斥；多 ID 批写下禁止 `--json`（须改用 `--jsonl`），且批写禁止 `--output` / `--spill` / `--fields`（见第 4.6 节） |        `2` |
| `--output <path>` 与 `--spill <dir>`                                                                                                                               | 互相排斥；两者均禁止用于 `auth key`、`upload`、批写与失败回执；`download` 禁止 `--spill`                               |        `2` |
| `--fields` 用于非 JSON 模式、空串、`linear api` 或信封键（`data`/`nodes`/`meta`/`ok`/`effect`/`pageInfo`/`changes`/`verification`/`resolutions`/`reconciliation`） | 仅限 JSON/JSONL 命令；信封命令相对 `data` 或各节点裁剪并保留信封键，禁止传入任何信封键；扁平命令相对顶层               |        `2` |
| `--fields` 产出的 JSON 传入 `--base-file`                                                                                                                          | 裁剪输出含非空 `meta.fields`，拒绝作为 `--base-file`                                                                   |        `2` |
| 同字段同时传 `--body` 与 `--body-file`（或 `--edit`）                                                                                                              | 互相排斥（`--description`/`--content` 同理）                                                                           |        `2` |
| 同字段同时传 `--if-match` 与 `--base-file`                                                                                                                         | 互相排斥                                                                                                               |        `2` |
| `--unprotected` 与 `--if-match` / `--base-file` / `--expect` / `--expect-field`                                                                                    | 互相排斥                                                                                                               |        `2` |
| `--replace-old` 与 `--replace-new`                                                                                                                                 | 必须成对提供，且 `--replace-old` 不得为空串                                                                            |        `2` |
| `--replace-old/--replace-new` 与全量 `--body`/`--content`/`--description`                                                                                          | 互相排斥                                                                                                               |        `2` |
| `--label`（全量）与 `--add-label` / `--remove-label`                                                                                                               | 互相排斥（Project `teams`/`labels` 同理）                                                                              |        `2` |
| `--limit` 与 `--all`；`--limit 0` 或负数                                                                                                                           | 互相排斥；`--limit` 必须为正整数                                                                                       |        `2` |
| `document create` 的 `--project`、`--issue`、`--initiative`                                                                                                        | 必须指定且仅指定 1 个                                                                                                  |        `2` |
| `LINEAR_API_KEY` 环境变量与 `--workspace`                                                                                                                          | 互相排斥                                                                                                               |        `2` |
| `api` 的 query 与 `--unprotected`                                                                                                                                  | query 禁止 `--unprotected`                                                                                             |        `2` |
| `api` 的 mutation 与缺失 `--unprotected`                                                                                                                           | mutation 必须显式 `--unprotected`                                                                                      |        `2` |
| `api` 的 mutation 与 `--paginate`                                                                                                                                  | mutation 禁止 `--paginate`                                                                                             |        `2` |
| `api --paginate` 的 `$after` / `$before` 变量                                                                                                                      | 必须定义可选 `String`（非 `String!`）；支持初始 `$after` 游标续翻与 `last`/`before` 反向分页                           |        `2` |
| `--yes` 用于非删除命令                                                                                                                                             | 拒绝（仅 `delete` 类命令接受 `--yes`）                                                                                 |        `2` |
| `document update` 修改 `content` 触发行内评论锚点丢失                                                                                                              | 仅 `--allow-anchor-loss` 可放行；`--unprotected` **不跳过**                                                            |        `6` |

### 3.1 终端图片预览

`issue get` 和 `document get` 的人类可读输出在 Rex、kitty、Ghostty 的 TTY 中默认预览正文及已请求评论里的 Markdown PNG 图片。CLI 将 kitty 图形协议数据直接写入终端，只把文字和 Unicode 占位符交给 `less -FRX`。设置 `PAGER=cat` 可关闭自动分页并直接输出正文。

- `inline_images = false`、设置 `NO_COLOR`、tmux、screen、不支持的终端、管道、机器输出、`--output` 和 `--spill` 均不下载图片，不生成图形控制序列。
- 初始地址和每次重定向只允许 `https://uploads.linear.app` 和 `https://public.linear.app`，禁止用户信息和显式端口。仅向原始 `uploads.linear.app` 及其同域重定向发送凭据。跨域后不再附带凭据或来源地址。
- 单图最多 16 MiB，正文和评论每次命令合计最多 64 MiB，包含从缓存读取的图片。PNG 单边最多 16384 像素，总像素最多 4000 万。下载、校验或渲染失败时保留原链接，不影响详情读取。
- 磁盘缓存仅供当前用户访问，目录权限 `0700`、文件权限 `0600`，无法验证时禁用磁盘缓存。

## 4. JSON 信封与输出样例

格式化规则：stdout 为 TTY 时 2 空格缩进；非 TTY 时单行紧凑 JSON + `\n`，关闭 HTML 转义（`SetEscapeHTML(false)`）。**`--json` 默认永不自动落盘**；仅显式 `--output <path>`（stdout 为空）或 `--spill <dir>`（以 `0700`/`0600` 写入临时文件，stdout 输出 `{"path":"...","bytes":123,"sha256":"..."}`）时写文件。

### 4.1 单对象实体 `get`

实体字段置于 `data`，CLI 元数据置于 `meta`（避免与 `Initiative`、`Team`、`User` 自身的 GraphQL `organization` 字段冲突）。`meta.hashes` 默认返回该实体所有受保护长文本字段的依据令牌；`--web --json` 同样返回 `{data, meta: {organization}}` 信封（不含 `hashes`）。

```json
{
  "data": {
    "id": "00000000-0000-4000-8000-000000000101",
    "identifier": "ENG-42",
    "title": "Fix timeout handling",
    "description": "Body text",
    "priority": 2,
    "state": { "id": "...", "name": "In Progress", "type": "started" }
  },
  "meta": {
    "organization": { "id": "...", "name": "Acme", "urlKey": "acme" },
    "hashes": {
      "description": "v2:..."
    },
    "omitted": [
      "comments",
      "history",
      "relations",
      "attachments",
      "documents",
      "children"
    ]
  }
}
```

当使用 `--fields` 裁剪时，`meta.fields` 记录所选路径数组；`--base-file` 遇到含非空 `meta.fields` 的文档直接以退出码 `2` 拒绝。

### 4.2 非实体工具与身份命令

非远端实体读写的扁平命令（`version`、`rate-limit`、`auth login/logout/list/default/whoami`、`schema`、`guide`（`--list` 返回 `{"guides": [...]}`）、`usage`、`download`）直接输出扁平顶层 JSON 对象，不额外包裹 `{data, meta}` 或写回执：

```json
{
  "distribution": "jihuanshe/linear",
  "version": "0.0.1796700000-gabcdef0",
  "contract": 2,
  "goVersion": "go1.27.4"
}
```

```json
{
  "kind": "api",
  "limits": [
    {
      "type": "requests",
      "allowedAmount": 5000,
      "remainingAmount": 4980,
      "requestedAmount": 1,
      "period": 3600000,
      "reset": 1796703600000
    }
  ]
}
```

`rate-limit` 输出中**不得**出现原始 `identifier` 字段。

### 4.3 列表与 `team states`

所有列表命令（含 `issue list`、`issue search`）均返回 `{nodes, pageInfo, meta}`，其中 `meta.organization` 标识所属工作区，`pageInfo` 始终显式包含 `hasNextPage`、`hasPreviousPage`、`startCursor`、`endCursor` 四个键：

```json
{
  "nodes": [
    { "id": "...", "name": "Backlog", "type": "backlog", "position": 0 }
  ],
  "pageInfo": {
    "hasNextPage": false,
    "hasPreviousPage": false,
    "startCursor": "...",
    "endCursor": "..."
  },
  "meta": {
    "organization": { "id": "...", "name": "Acme", "urlKey": "acme" },
    "team": {
      "id": "...",
      "key": "ENG",
      "name": "Engineering",
      "triageEnabled": false,
      "defaultIssueState": { "id": "...", "name": "Backlog", "type": "backlog" }
    }
  }
}
```

### 4.4 批量 ID 读取（`issue list --id` / `--id-file`）

即使仅传入 **1** 个 ID，仍保持集合形态，并附带 `meta.organization`、`resolutions` 与 `reconciliation` 逐项对账（`pageInfo` 游标固定为 `null`；仅迁移旧号或非规范拼写标记 `aliasOf`，重复传入同一规范 ID 计入 `duplicates` 而不标 `aliasOf`）：

```json
{
  "nodes": [{ "id": "...", "identifier": "ENG-42", "title": "Fix timeout" }],
  "pageInfo": {
    "hasNextPage": false,
    "hasPreviousPage": false,
    "startCursor": null,
    "endCursor": null
  },
  "meta": {
    "organization": { "id": "...", "name": "Acme", "urlKey": "acme" }
  },
  "resolutions": [
    {
      "input": "ENG-42",
      "status": "found",
      "id": "...",
      "identifier": "ENG-42"
    },
    {
      "input": "OLD-9",
      "status": "found",
      "id": "...",
      "identifier": "ENG-42",
      "aliasOf": "ENG-42"
    },
    { "input": "ENG-999", "status": "not_found" }
  ],
  "reconciliation": {
    "requested": 3,
    "uniqueFound": 1,
    "notFound": 1,
    "duplicates": 1
  }
}
```

部分 ID 缺失时记入 `resolutions`（`status: "not_found"`），退出码仍为 `0`；凭据无权访问返回 `AuthError`（退出码 `4`）。仅对明确且无部分数据的 GraphQL complexity 错误拆批；HTTP 429 绝不拆批。

### 4.5 单 ID 专用写入

所有单对象写入命令（含 `upload`）统一返回 `{ok, effect, data, changes?, verification?}`。更新命令默认不回显多份长文本全文（`issue update` 可加 `--include-values` 附带非空写入值）。在 `--quiet` 模式下，创建、挂载与更新类命令仅当 `effect == "applied"` 时输出主标识（Issue 输出 `identifier`，其余实体输出 `id`，`upload` 输出 `assetUrl`），`effect == "none"` 时静默；删除与解决线程命令在 `--quiet` 下静默。

```json
{
  "ok": true,
  "effect": "applied",
  "data": {
    "id": "...",
    "identifier": "ENG-42",
    "title": "New title",
    "updatedAt": "2026-12-08T00:00:00.000Z"
  },
  "changes": [
    { "field": "title", "verdict": "write" },
    { "field": "description", "verdict": "unchanged" }
  ],
  "verification": { "status": "verified", "normalizedFields": ["description"] }
}
```

`verification.status` 取值：`verified`、`different`、`unavailable`。若全部字段均为 `unchanged`，不派发 mutation，`effect` 为 `"none"`。

### 4.6 多 ID 幂等批写（流式 NDJSON）

`issue update K1 K2 ...`、`favorite add K1 K2 ...`、`favorite remove K1 K2 ...` 传入 ≥ 2 个目标时，在任何认证、网络或写入副作用前拒绝 `--json`（须改用 `--jsonl`）以及 `--output` / `--spill` / `--fields`（退出码 `2`）。机器模式（`--jsonl`）强制流式 NDJSON（每行 1 个独立 JSON 对象，**必须在派发下一条 mutation 之前 `flush` stdout**）：

```json
{"id":"ENG-1","status":"completed","effect":"applied","data":{"id":"...","identifier":"ENG-1"}}
{"id":"ENG-2","status":"unknown","effect":"unknown","error":{"code":"NetworkError","message":"connection reset after request sent","suggestion":"Inspect ENG-2 before retrying."}}
{"id":"ENG-3","status":"unattempted","effect":"none"}
```

规则：

- `status` 取值：`completed`、`failed`、`unknown`、`unattempted`。
- 遇到 `status: "failed"`（且 `effect: "none"`）时继续处理后续 ID；若至少有一项实际写入生效（`effect == "applied"`）且存在失败，返回退出码 `8`；若所有条目效果均为 `none`，按第 5 节返回首个失败对应的退出码（如不存在返回 `3`）。
- 遇到任一 `status: "unknown"` 时**立即停止**后续派发，将剩余所有 ID 逐行输出为 `{"id":"...","status":"unattempted","effect":"none"}` 并以退出码 `7` 退出。
- 回执写入 stdout 或 `flush` 失败时，立即停止派发和输出，在 stderr 标明当前 ID、`status` 和 `effect`。退出码按第 5 节计入此前所有写入。
- 收到 SIGINT / SIGTERM 时停止派发新 ID，等待当前在途请求结束（受共享截止时刻约束），将其余未派发 ID 输出为 `unattempted`。

### 4.7 CLI 失败信封与封闭错误码

stdout 仅输出唯一一份 JSON 错误信封，人类诊断写 stderr：

```json
{
  "ok": false,
  "effect": "none",
  "error": {
    "code": "ConflictError",
    "message": "Field \"description\" changed since the provided basis.",
    "suggestion": "Re-read the object with --json and retry with the latest token.",
    "details": { "fields": ["description"] }
  }
}
```

封闭 `error.code` 枚举：

| `error.code`        | 含义                                                                                                                                                                  | 默认退出码（`effect == "none"` 时） |
| ------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------: |
| `ValidationError`   | 参数、语法、schema 过滤校验、stdin 互斥、本地输入错误                                                                                                                 |                                 `2` |
| `NotFoundError`     | 目标对象不存在                                                                                                                                                        |                                 `3` |
| `AmbiguousError`    | 名称或裸 UUID 匹配多个候选（如未指定 `--type`）                                                                                                                       |                                 `3` |
| `AuthError`         | 未登录、令牌无效、scope 不足、凭据文件损坏、密钥环锁定／故障                                                                                                          |                                 `4` |
| `NetworkError`      | 连接失败、TLS、5xx、连接中断                                                                                                                                          |                                 `5` |
| `RateLimited`       | HTTP 429 或 GraphQL／搜索限流错误                                                                                                                                     |                                 `5` |
| `ConflictError`     | 原值不匹配、`--replace-old` 0 处或多处匹配、归档拒写、工作区不一致、文档锚点丢失                                                                                      |                                 `6` |
| `TimeoutError`      | 超过逻辑请求或命令截止时刻                                                                                                                                            |                               `124` |
| `VerificationError` | 写入已确认（`effect == "applied"`），但写后读回不一致或不可用；`error.details` 统一为 `{"verification": "different\|unavailable", "fields"?: [...], "cause"?: "..."}` |                                 `8` |
| `GraphQLError`      | 未归类服务端 GraphQL 业务错误                                                                                                                                         |                                 `1` |
| `InternalError`     | 未预期本地或运行时错误                                                                                                                                                |                                 `1` |

### 4.8 原生 `linear api` 透传

收到合法 GraphQL HTTP JSON 响应时，原样透传 `{data?, errors?, extensions?}`，不丢弃部分 `data`（因此拒绝 `--fields`）；存在非空 `errors` 时不写入 `--output` / `--spill`，直接在 stdout 输出原始响应并在 stderr 输出人类诊断，以非零退出码退出（按错误类别映射，mutation 已确认写入时保留效果优先级）。本地校验失败（含 `--paginate` 选出多个连接）、分页游标故障（`hasNextPage: true` 但 `endCursor` 为空或重复）或未收到合法 GraphQL 响应的传输故障，均输出第 4.7 节 CLI 失败信封且不输出部分页数据。

## 5. 退出码优先级（写入效果优先于错误类别）

按以下顺序从上到下判定，**先命中者胜出**：

1. 任一操作写入效果为 `unknown` → **`7`**（即使同时发生超时、SIGINT 或 SIGTERM）。
2. 存在 `applied` 写入，且发生写后读回失败／不一致、后续步骤失败（如 OAuth 吊销失败）、或多 ID 批写出现 `completed` 与 `failed` 混合 → **`8`**。
3. 批量读 `resolutions` 含 `not_found` → 仍为 **`0`**。
4. 全部操作效果为 `none` 时：
   - `0`：成功
   - `1`：通用失败（`GraphQLError` / `InternalError`）
   - `2`：参数／语法／离线校验（`ValidationError`）
   - `3`：不存在或歧义（`NotFoundError` / `AmbiguousError`）
   - `4`：认证／权限／凭据或密钥环故障（`AuthError`）
   - `5`：网络或限流（`NetworkError` / `RateLimited`）
   - `6`：冲突或领域保护拒绝（`ConflictError`）
   - `124`：超时（`TimeoutError`）
   - `130`：SIGINT 中断
   - `143`：SIGTERM 终止

## 6. 写入保护矩阵

Linear 的 `update` mutation 不提供服务端 CAS。`--if-match`、`--base-file`、`--expect*` 与 `--replace-old` 均为**写前原值比较**（最终窄读与 mutation 派发之间仍存在远端并发窗口）。

依据令牌格式（调用方必须视为不透明字符串）：

- 版本前缀 `v2:` 后接 canonical 负载的 SHA-256 绑定值；
- 绑定六元组：`workspaceId` + `objectType` + `objectId` + `field` + `valueKind`（`missing` | `null` | `empty` | `string`）+ `sha256(rawUtf8Bytes)`；
- 保证空串、`null`、缺字段以及跨对象／跨字段／跨工作区的令牌绝不碰撞。

### 6.1 字段分类总表

| 实体                 | 长文本全量替换（默认必须 `--if-match` / `--base-file` / `--unprotected`） | 局部唯一替换（`--replace-old` / `--replace-new`，免 `base-file`） | 集合字段（`--add-*` / `--remove-*` 免依据；全量替换需 `--base-file` / `--unprotected`） | 离散标量／引用字段（默认免 `base-file`，支持可选 `--expect` / `--expect-field`）                                                                                                    |
| -------------------- | ------------------------------------------------------------------------- | ----------------------------------------------------------------- | --------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Issue（14 字段）     | `description`                                                             | `description`                                                     | `labels`                                                                                | `title`、`priority`、`estimate`、`dueDate`、`state`、`assignee`、`delegate`、`team`、`project`、`parent`、`projectMilestone`（`--milestone`）、`cycle`（12 项，含对应 `--clear-*`） |
| Comment（1 字段）    | `body`                                                                    | `body`                                                            | —                                                                                       | —                                                                                                                                                                                   |
| Project（9 字段）    | `description`（≤255 字符）、`content`                                     | `content`                                                         | `teams`、`labels`                                                                       | `name`、`startDate`、`targetDate`、`status`、`lead`（5 项）                                                                                                                         |
| Initiative（8 字段） | `description`（≤255 字符）、`content`                                     | `content`                                                         | —                                                                                       | `name`、`status`、`targetDate`、`color`、`icon`、`owner`（6 项）                                                                                                                    |
| Document（4 字段）   | `content`（另受 `--allow-anchor-loss` 锚点守卫）                          | `content`（仍受 `--allow-anchor-loss` 锚点守卫）                  | —                                                                                       | `title`、`icon`、`project`（3 项）                                                                                                                                                  |

离散字段的写前条件使用 `get --json` 返回的字段名。例如，`--milestone` 设置里程碑，`--expect projectMilestone=<id>` 或 `--expect-field projectMilestone` 检查原值。

- `--expect <field>=<value>`（可重复）对照最终窄读的当前值。引用字段按 ID 比较，空值写作 `--expect assignee=` 或 `--expect delegate=`。`priority` 另接受 `none|urgent|high|medium|low`。
- `--expect-field <field>`（可重复）只接字段名，必须配 `--base-file`，比较该字段在快照中的值（引用取 `id`）与当前值；带 `=` 的写法以退出码 `2` 拒绝。
- 不一致时返回 `ConflictError`（退出码 `6`），不派发 mutation。

### 6.2 写前最终窄读、写后读回与领域守卫

- 最终窄读：只要初读之后跨过按名 lookup、外部编辑器、文件上传、Document 锚点分页或跨团队兼容性检查，派发 mutation 前必须执行一次最终窄读以检测并发漂移；无中间步骤的纯单字段写可合并为 1 次读。
- 四态输入编码：区分「未传（省略键）」「显式 `null`（清空）」「`""` / `0`」「`[]`」，使用类型化 `Optional[T]` / `Nullable[T]` 序列化。
- 存在性与语义相等分离：使用 `map[string]json.RawMessage` 判定字段 presence；值比较在解码后按字段类型做语义相等（`"<"` 与 `"\u003c"` 相等、对象键序无关、数字精度保留，仅显式 ID 集合忽略顺序）。
- 写后读回：
  - Markdown 长文本（Issue `description`、Document／Project／Initiative `content`、Comment `body`）使用有方向 Markdown 比较器（`internal/markdown`，黄金语料见 [conformance/fixtures/markdown-equivalence.json](conformance/fixtures/markdown-equivalence.json)），Linear 等价改写（如列表标记 `-` 改为 `*`、链接 URL 非 ASCII 字符百分号编码、列表紧凑／松散切换、成员资料 URL 改写为 `@handle` 提及）记为 `verification.normalizedFields`；写前原值保护始终字节精确比较。
  - 其余字段（含 Project／Initiative 的纯文本 `description`）做标量／引用精确读回，ID 集合按集合语义比较。
  - 读回遇到 `different` 时按 `[250ms, 500ms, 1000ms, 2000ms]` 退避重试（总上限 10s，尊重调用方更短取消期限）。
- 保留的领域守卫：归档／回收站对象拒写、工作区一致性校验、按目标团队解析 `state`/`label`/`cycle`、Project 与团队归属预检、解析期间漂移检测、关系唯一性与非自指、评论线程根校验、附件可见性检查。

## 7. 认证、凭据互操作与传输不变量

### 7.1 凭据优先级

1. `LINEAR_API_KEY`（值原样作为 `Authorization` 请求头；与 `--workspace` 互斥）；
2. `--workspace <slug>` 指定的已保存凭据；
3. `LINEAR_WORKSPACE`（环境变量优先于 `.env`）、项目配置 `workspace`、用户配置 `workspace` 中第一个已设置的值对应的已保存凭据；
4. `credentials.toml` 中的 `default` 工作区；
5. `LINEAR_CLIENT_ID` + `LINEAR_CLIENT_SECRET`（自动 OAuth client credentials，`actor=app`，默认 `LINEAR_CLIENT_SCOPE=read`）；
6. `LINEAR_READONLY_API_KEY`（共享只读，`source=shared_readonly`）。`viewer` 是签发人。`auth key`、`me`／`self` 用户解析、收藏命令与 GraphQL mutation 均返回 `AuthError`（退出码 `4`），不发送写请求。

**红线**：显式工作区不存在、凭据文件损坏／混用格式、OS 密钥环锁定／故障或应用凭据不完整时，必须直接返回 `AuthError`（退出码 `4`），严禁静默回退到其他身份。

### 7.2 凭据文件与三端 Keyring 兼容

- 凭据文件路径：Unix 为 `$XDG_CONFIG_HOME/linear/credentials.toml`（回退 `$HOME/.config/linear/credentials.toml`），Windows 为 `%APPDATA%\linear\credentials.toml`；Unix 写盘权限固定 `0600`。
- 同时支持 v1 两种 TOML 格式：keyring 格式（`default` + `workspaces = [...]`）与 inline 明文格式（`default` + `<workspace> = "<secret>"`）；混用两种格式报错拒绝。
- 三端共享服务名 `linear-cli`：
  - macOS：`/usr/bin/security`。读取 `find-generic-password -a <account> -s linear-cli -w`（exit `44` 为 absent，其余非零一律报错）；写入走 **`security -q -i`**（禁用 `-v` 防止回显）经 stdin 发送 `add-generic-password -a "<escaped>" -s "linear-cli" -X <hex> -U`，密钥绝不进入 `argv`；删除 `delete-generic-password`（exit `44` 幂等）。
  - Linux：`secret-tool`。属性 `service=linear-cli`、`account=<workspace>`；`lookup` 仅在 `exit == 1` 且 `stderr` 为空时视作 absent，`stdout` 原样保留不 trim；`store` 经 stdin 原样写入；`clear` 删除。
  - Windows：纯 Go `danieljoos/wincred`（`CGO_ENABLED=0`）。`TargetName = "linear-cli:<account>"`、`UserName = <account>`、`Persist = PersistLocalMachine`、`CredentialBlob` 为无 NUL 终止符的小端 UTF-16LE 字节序列；奇数长度 blob 报损坏错误；仅 `ERROR_NOT_FOUND`（1168）视作 absent。
- 编辑器解析顺序：`git config --global core.editor` → `$EDITOR` → `$VISUAL`，按 shell 词法拆分为 argv 列表执行（支持 `code --wait` 等带参编辑器）。

### 7.3 传输与 OAuth 不变量

- 专用命令与原生 `api` 共用同一传输层，默认单次逻辑请求总预算 `60s`（覆盖正文读取、`Retry-After` 等待、`viewer` 探测、换票与重试），保留调用方更短截止时刻。
- 按实际选中的 GraphQL 操作类型分类：仅重试 `query`，**绝不重试 `mutation`**。
- 配置 `http.Client.CheckRedirect` **禁止 307 / 308 自动重放 POST / mutation**。
- 应用身份（`client_credentials`）的并发请求共用单次换票且共享调用方截止时刻 `end`。`query` 遇不含非空 `data` 的 HTTP 401，或仅含 `INPUT_ERROR` 的 HTTP 400 `Entity not found: User` 且单次 `viewer` 探测确认令牌被拒时，换票重试（最多 3 次）。退出时吊销应用的临时令牌，每次限时 10 秒，不自动重试。
- 收到 SIGINT 或 SIGTERM 后停止发送新请求，等待已发送请求的回执。
- 浏览器登录（`source: "oauth"`、`actor: "user"`）用授权码和 PKCE S256，校验回调地址和 `state`。`--oauth` 与 `--key-stdin` 互斥。默认用系统密钥环，只有显式 `--plaintext` 才明文保存。令牌仅用于官方服务。
- 浏览器令牌剩余有效期不超过 60 秒时刷新。查询收到不含非空 `data` 的 HTTP 401 时刷新并重试一次。跨进程加锁后重读凭据，成对保存新令牌。登录未能保存凭据时尝试吊销新授权。`auth logout` 吊销失败时返回 `AuthError` 并保留本地凭据，无法解析的 OAuth 条目除外，此时直接清理本地记录。

## 8. 发行资产

- Tag 格式为 `^0\.0\.(0|[1-9][0-9]*)-g[0-9a-f]{7}(-pre)?$`：滚动发布不带后缀；手动触发的预发布追加 `-pre` 并标记 GitHub prerelease（`--latest=false`）。`install.sh` 的版本校验使用同一格式。
- 发行资产为 **6** 项核心文件（加各自 `.sha256`、`sha256.sum` 与 attestation）：
  - `install.sh`
  - `linear-aarch64-apple-darwin.tar.xz`
  - `linear-x86_64-apple-darwin.tar.xz`
  - `linear-aarch64-unknown-linux-gnu.tar.xz`
  - `linear-x86_64-unknown-linux-gnu.tar.xz`
  - `linear-x86_64-pc-windows-msvc.zip`
- `install.sh` 支持 `--version <tag>` 与 `LINEAR_VERSION=<tag>`（仅覆盖 Linux x86_64 / aarch64 与 Darwin arm64；Darwin x86_64 与 Windows 通过 `mise` 或归档安装）。
