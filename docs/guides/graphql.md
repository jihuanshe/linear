---
name: graphql
description: 查询 GraphQL schema、传递变量、完整分页与拆分复杂查询
commands:
  - api
  - schema dump
  - schema type
  - schema search
  - schema field
  - auth key
---

# GraphQL schema 与操作

`linear api` 用于精确字段、少见筛选、跨实体查询及专用命令未覆盖的写入；入口与授权边界见 `linear guide core`。

## 离线查询 schema

内嵌 `graphql/schema.graphql` 随二进制分发，无需联网即可查询：

```bash
linear schema type Issue --json
linear schema field Query.issues --json
linear schema search projectAddLabel --json
linear schema dump -o linear-schema.graphql
```

需要核对远端最新 schema 时运行 `linear schema dump --live`（可加 `--unauthenticated` 跳过鉴权头）。

## 执行查询与传入变量

`linear api <doc|->` 接受 query 或 mutation 文档，默认直接输出原始 GraphQL JSON（`{data?, errors?, extensions?}`），不要求加 `--json`。变量统一通过 `--vars <json|@file|->` 传入，必须是合法 JSON 对象且不能含尾部多余字符；`doc` 与 `--vars` 不能同时消费 `-`（stdin）：

```bash
linear api - --vars '{"teamId":"abc123"}' <<'GRAPHQL'
query GetTeam($teamId: String!) { team(id: $teamId) { name } }
GRAPHQL
```

```bash
linear api 'query($filter: IssueFilter!) { issues(filter: $filter, first: 10) { nodes { identifier title } } }' \
  --vars @variables.json > issues.json
```

文档含多个操作时必须用 `--operation-name` 指定；CLI 按语法树辨认实际选中的操作类型，拒绝 subscription 与语法错误。HTTP 200 仍可能带 `errors`，请同时检查退出码与 `.errors`。

## 完整分页

`--paginate` 仅支持 `query` 的单个分页连接，支持三种用法：

- 正向分页：声明可选 `$after: String`（非 `String!`），传递 `after: $after`，返回 `nodes` 与 `pageInfo { hasNextPage endCursor }`。
- 游标续翻：在 `--vars` 中传入初始 `{"after":"<cursor>"}` 从指定位置继续翻页。
- 反向分页：声明可选 `$before: String`，传递 `last` 与 `before: $before`，返回 `pageInfo { hasPreviousPage startCursor }`。

```bash
linear api - --paginate \
  --vars '{"filter":{"team":{"key":{"eq":"ENG"}}}}' > issues.json <<'GRAPHQL'
query ProjectIssues($filter: IssueFilter!, $after: String) {
  issues(filter: $filter, first: 100, after: $after) {
    nodes { identifier title state { name type } }
    pageInfo { hasNextPage endCursor }
  }
}
GRAPHQL
```

缺失游标、重复游标或后续页报错都会非零退出。未传 `--paginate` 且响应中存在 `hasNextPage: true` 时，CLI 会在 stderr 提示被截断的连接路径，stdout 保持原始响应不变。

按编号批量读取 Issue 优先用 `linear issue list --id-file`（见 `linear guide automation`），不要手写大量 `issue(id:)` 别名查询。

## 未覆盖的写入

已由专用命令覆盖的写入优先使用专用命令。对于已裁剪的长尾写入（如创建／删除 Project、Initiative、Label 或发布进展更新），使用 `linear api --unprotected`：

- `query` 传入 `--unprotected` 会被拒绝（退出码 `2`）。
- `mutation` 缺少 `--unprotected` 或搭配 `--paginate` 会被拒绝（退出码 `2`）。
- `mutation` 绝不自动重试；若服务端已返回确认回执而本地 `--output` 写盘失败，CLI 仍保留 `effect: "applied"` 并以退出码 `8` 退出。
- `auth key` 仅输出原始密钥供受控进程直接消费，禁止搭配 `--output`／`--spill`。
