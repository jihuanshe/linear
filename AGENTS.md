# Linear CLI 维护规则

本仓维护 `jihuanshe/linear`：面向人类、AI Agent 和无人值守自动化的 Linear CLI，冻结契约为 `contract: 2`。命令和机器输出不兼容 v1，也不为它们保留兼容代码；已保存的凭据文件与密钥环条目仍按 SPEC 第 7 节读取，升级用户无需重新登录。用户入口与安装见 [README](README.md) 和 [docs/setup.md](docs/setup.md)，契约见 [SPEC.md](SPEC.md)；本文件只记录代码、文档、测试和发布的维护约束。

`CLAUDE.md` 是指向本文件的符号链接，不单独维护。

## 语言与事实归属

产品代码只有 Go，编译坚持 `CGO_ENABLED=0`。TypeScript 由 Node.js 直接执行 `.ts`、不经构建，只用于 conformance runner、fake Linear、schema 同步和 harness 测试。Bash 只用于发布资产 `install.sh` 与 Orb 的 `.agents/setup`、`.agents/resume`，CI 对三个脚本逐一做 `bash -n`；安装器行为由 `test/install.test.ts` 覆盖。

| 事实                                   | 唯一事实来源                                                                                            |
| -------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| 命令、参数和单命令语义                 | `cmd/linear/`、`internal/cli/`，Kong 实时命令树                                                         |
| 渐进发现、能力元数据和机器契约         | `internal/cli/cmd_tools.go`                                                                             |
| 契约规范（`contract: 2`）              | `SPEC.md`                                                                                               |
| 跨命令工作流指南                       | `docs/guides/*.md`（经 `docs/guides/embed.go` 嵌入二进制）                                              |
| Linear GraphQL schema 与内嵌查询校验   | `graphql/schema.graphql`、`graphql/embed.go`、`internal/schemautil/`                                    |
| 认证、配置、OAuth 与系统密钥环         | `internal/config/`、`internal/auth/`、`internal/keyring/`；用户说明在 `docs/setup.md`                   |
| GraphQL 传输、请求期限、重试与错误分类 | `internal/graphql/`、`internal/clierr/`                                                                 |
| 原值比较与 Markdown 往返等价           | `internal/basis/`、`internal/markdown/`                                                                 |
| 结构化输出、`--spill` 与终端渲染       | `internal/output/`、`internal/ui/`、`internal/editor/`                                                  |
| 语言无关的行为用例与 fake Linear       | `conformance/`（格式见 `conformance/README.md`）                                                        |
| 开发工具版本与任务                     | `go.mod`、`mise.toml`、`mise.lock`、`package.json`、`package-lock.json`、`tsconfig.json`、`dprint.json` |
| 提交前检查与 Markdown 规则             | `prek.toml`、`.markdownlint-cli2.jsonc`、`.autocorrectrc`                                               |
| PR 门禁、滚动发布与 schema 同步        | `.github/workflows/`、`.agents/skills/releasing/SKILL.md`                                               |

能由一个命令完整表达的内容写进该命令的描述、选项帮助或校验错误；跨多个命令的 Linear 工作流写进内嵌指南；安装与配置写进 `docs/setup.md`。不新增与命令树重复的手册，文档里不写指南篇数、命令总数这类会随命令树变化的数字。

## 实现边界

- 常见领域操作、名称解析和写入校验使用专用命令。`linear schema` 与 `linear api` 只补长尾 GraphQL；已有专用写命令时，不用原生 mutation 绕过它的校验、原值比较或读回。每个命令只有一个正式名称，不加别名。
- `usage` 与根／领域导航从 Kong 命令树生成。`writes`、`interactive` 和 `outputModes` 描述能力，不代表授权。无子命令的根／领域入口在文本与 `--json` 模式下都输出导航并退出 0，拼错子命令退出 2。
- 全局 `--json`／`-j`、`--jsonl`、`--quiet` 选择机器输出；命令不支持或选项互斥时在任何副作用前拒绝。机器输出的 stdout 不混入进度、诊断或提示。
- 内嵌指南的元数据头只用 `name`、`description`、`commands`；`TestBundledGuidesMatchLiveCommandTree` 证明文件、名称、命令引用与实时命令树一致。`internal/cli/` 中所有嵌入的 GraphQL 文档都由测试对照 `graphql/schema.graphql` 校验。
- 保留 GraphQL 字段名称和嵌套结构。分页 JSON 保留 `{nodes,pageInfo}` 连接并拼接 `nodes`；`hasNextPage: true` 但 `endCursor` 为空或重复时报错，不静默截断或死循环。
- 保留 Issue、Project、Initiative 与 Document URL 中的工作区 slug，读写前与当前凭据对应组织的 `urlKey` 核对；跨工作区链接不得命中当前工作区的同号对象。
- 显式无效输入必须失败，不回退或静默忽略。错误由 `internal/clierr` 分类：JSON 错误只在 stdout 输出一份结果，人类诊断写 stderr；写入错误保留 `none`、`applied`、`unknown` 效果及对应退出码（见 SPEC）。堆栈与底层调试信息只在 `LINEAR_DEBUG=1` 时显示。
- 专用命令与原生 `api` 共用 `internal/graphql` 的请求期限与查询重试，按实际选中的操作分类，不重试 mutation。重试条件和期限以 SPEC 为准。
- 系统密钥环在 macOS 用 `security -q -i`（经 stdin 传 `-X` 写入，密钥不进 argv）、Linux 用 `secret-tool`、Windows 用纯 Go `wincred`，不引入 CGO 依赖。

## 原始读取与写入

- Issue、Comment、Project、Initiative、Document 的字段替换通过 `internal/basis` 共用原值比较；读取保留 `{data, meta}`（含 `meta.organization` 与 `meta.hashes`）、稳定 ID，以及字段缺失与显式 `null` 的区别。透传给用户的 Linear 数据、GraphQL 变量与过滤条件保持原始 JSON，不为读取方便改成结构体。
- 原始读取在讨论或编辑前保存，提交前再做最终窄读，不能临时读取新值冒充原值。只提交判定为写入的字段，一个字段冲突就拒绝整个更新。写前对受保护的长文本按原始字节比较，引用字段只比较 ID，其余字段按 SPEC 第 6.1 节的类型规则比较；写后读回才对 Markdown 字段按 `internal/markdown` 的往返等价验证（SPEC 第 6.2 节）。不要把 Markdown 等价比较用在写前，否则会覆盖并发编辑。
- 全量替换受保护的长文本或集合时，默认要求原值依据。离散字段按显式 `--expect` 或 `--expect-field` 检查。`--unprotected` 只跳过原值比较，保留领域校验。只有 `--allow-anchor-loss` 能允许丢失 Document 行内评论锚点。原生增量 mutation（如 `projectAddLabel`）不改成整集合替换，读回按目标成员关系核验。
- 实际 mutation 使用解析后的同一 UUID；按名解析里程碑或团队作用域字段后，最终窄读核验所依赖的项目或团队没有漂移。
- 原生 `api` 是明确例外：mutation 要求 `--unprotected`，原样保留 GraphQL 响应，自动分页只处理 query。

## Kadoraba 实时 API 实验

`LINEAR_KADORABA_API_KEY` 是 Kadoraba 测试工作区的专用实验凭据。只有正确性依赖未文档化或不确定的 Linear API 行为、且本地确定性测试无法裁定时，才做范围受限的实时实验；结论落进 fake Linear 或 Go 测试，不保留实时测试套件。

- 在 Kadoraba 内创建、修改和清理本实验自己的对象不需另行确认。涉及其他工作区、他人既有对象、预期外成本或无法清理的资源时，先说明要验证的行为和受影响对象，取得用户确认。
- 只检查该凭据是否存在，不打印、派生、指纹化或比较其内容；不读取、使用或回退到已有的 `LINEAR_API_KEY`。需要时只对单个进程映射：`env LINEAR_API_KEY="$LINEAR_KADORABA_API_KEY" <linear-command>`。
- 第一次 mutation 前，用同一个目标二进制运行 `auth whoami --json`；只有 `organization.urlKey` 为 `kadoraba` 才继续。
- 测试的是目标提交编译出的二进制（如 `mise run conformance:build` 的产物）。Orb `PATH` 上的 `linear` 是源码构建包装脚本，不是发布产物。
- 用唯一、可丢弃的测试对象，经生产 CLI 入口清理并结构化读回，报告所有没删掉的对象。不通过中断 mutation、破坏认证或断网在真实环境制造 `unknown`，这类路径用 fake Linear 的故障注入。

## 开发与验证

非 Orb 环境克隆后安装锁定的工具链和 hook：

```bash
mise trust
mise install --locked go node dprint npm:markdownlint-cli2 github:huacnlee/autocorrect prek
mise exec -- npm ci
mise run hooks:install
```

`package-lock.json` 变化后重跑 `npm ci`，`mise.toml` 升级 prek 后重跑 `mise run hooks:install`。Orb 只在工具链缺失或损坏时运行 `.agents/setup`，平时由 `.agents/resume` 维护包装脚本和 hook。

1. 修改前读负责该行为的模块及其测试。
2. 行为变化时改对应层级的测试：默认写 E2E，经 `cli.Run` 对 `httptest` 或经编译后二进制对 fake Linear 运行，断言 stdout、stderr、退出码、请求和写入状态。只有 E2E 无法覆盖的真实风险（如计时、并发）才写隔离测试；不为实现细节或帮助文本写测试。若需要隔离测试，先写下系统可能失败的方式，再写实现和测试。
3. 开发中先跑最窄的 `go test -race -run ...` 或 `mise run conformance -- --binary ... --filter ...`；测试固定 `TZ=UTC`。fake Linear 只模拟在真实 API 上观察过的行为，缺失时用例报 `GAP`，补 fake 而不是放宽断言。
4. 改 `graphql/schema.graphql` 或内嵌指南后跑 `go test -race ./...`。schema 由每周一 03:17 UTC 的 `sync-graphql-schema.yml` 从线上内省更新，强制推到分支 `automation/sync-graphql-schema`；若尚无对应 PR 则维护追踪 Issue 并附一键开 PR 链接，追平后自动关闭该 Issue；本地对应 `mise run sync-graphql-schema`。
5. 改 Markdown 时检查相对链接；改 Mermaid 时用目标渲染器实际渲染。
6. 开 PR 前跑完整检查：

   ```bash
   mise run verify-release
   mise run conformance:build
   mise run conformance -- --binary "$PWD/outputs/conformance/linear"
   git diff --check
   ```

pre-commit hook 检查暂存文件的 `gofmt`、dprint、Markdown 结构和中英文排版。PR 门禁 `verify-pull-request.yml` 跑 Go 竞态测试与五平台交叉编译、Linux Secret Service 集成测试、文档与 harness 测试、全部 conformance 用例，以及 Windows 上唯一的 `TestWindowsWincredInterop`。`main` 的生效规则要求必需状态检查 `Source gate` 通过、评审线程全部解决。组织另外要求 `company-commit-identity.yml` 通过：author 与 committer 须为 `@jihuanshe.com` 邮箱或该 workflow 允许名单里的自动化邮箱（如每周 schema 同步用的 Actions 邮箱），网页提交的 committer 可以是 `noreply@github.com`。人工提交前用 `git config --show-origin --get user.email` 核对，不要重写允许名单内的自动化提交。

## 合并即发布

`main` 受保护，只接受 squash 合并。每次合并都会触发 `ship-main.yml`：先用 `workflow_call` 对合并后的提交复跑 `verify-pull-request.yml`，再发布滚动版本 `0.0.<提交时间戳>-g<短 SHA>` 的 GitHub Release，仍是 `main` 最新提交时标记为 `latest`，并记录同版本的 Linear Release。所以合并 PR 就是发布，合并前取得用户授权；其他分支可直接 push。不手工改版本、打 tag 或另建发布流程，发布步骤与发布后验证见 `.agents/skills/releasing/SKILL.md`。

本仓是 `schpet/linear-cli` 的 GitHub fork，`gh repo clone` 会把 `upstream` 记为 gh 的默认仓库，不带 `-R` 的 `gh pr`、`gh issue` 会读写上游。gh 命令一律带 `-R jihuanshe/linear`，或 clone 后先运行 `gh repo set-default jihuanshe/linear`。
