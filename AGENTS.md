# Linear CLI 维护规则

本仓维护 `jihuanshe/linear`：一个用 Go（`CGO_ENABLED=0`）编写、面向人类、AI Agent 和无人值守自动化的 Linear CLI（`contract: 2`）。用户入口、系统边界、安装和任务导航由 [README](README.md) 负责，冻结契约见 [SPEC.md](SPEC.md)；本文件只记录代码、文档和发布资产的维护约束。

`CLAUDE.md` 是指向本文件的兼容性符号链接，不单独维护。

## 事实归属

| 事实                                   | 权威位置                                                                                                            |
| -------------------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| 命令、参数、别名和单命令语义           | `cmd/linear/`、`internal/cli/`、对应 `internal/cli/*_test.go`                                                       |
| 契约冻结规范（`contract: 2`）          | `SPEC.md`                                                                                                           |
| 渐进发现、能力元数据和机器契约         | `internal/cli/usage.go`（与 Kong 实时命令树绑定）                                                                   |
| 跨命令且随版本变化的工作流指南         | `docs/guides/*.md`、`docs/guides/embed.go`                                                                          |
| Linear GraphQL schema 与内嵌校验       | `graphql/schema.graphql`、`graphql/embed.go`、`internal/schemautil/`                                                |
| 认证、配置、OAuth 与系统密钥环         | `internal/config/`、`internal/auth/`、`internal/keyring/`、`docs/setup.md`                                          |
| GraphQL 传输、请求期限、重试与错误分类 | `internal/graphql/`、`internal/clierr/`                                                                             |
| 原始依据比较与 Markdown 往返等价       | `internal/basis/`、`internal/markdown/`                                                                             |
| 结构化输出、`--spill` 与终端渲染       | `internal/output/`、`internal/ui/`、`internal/editor/`                                                              |
| 语言无关的行为用例与 fake Linear       | `conformance/`（格式见 `conformance/README.md`）                                                                    |
| 独立 Python 可执行文件验收             | `test/contract/`（只依赖 Python 标准库，运行方式见 `test/contract/README.md`）                                      |
| 开发工具版本与任务                     | `go.mod`、`mise.toml`、`mise.lock`、`package.json`、`package-lock.json`、`tsconfig.json`、`dprint.json`             |
| 提交前检查与 Markdown 规则             | `prek.toml`、`.markdownlint-cli2.jsonc`、`.autocorrectrc`                                                           |
| Orb 工具链                             | `.agents/setup`、`.agents/resume`                                                                                   |
| PR 门禁与滚动发布                      | `.github/workflows/verify-pull-request.yml`、`.github/workflows/ship-main.yml`、`.agents/skills/releasing/SKILL.md` |

命令事实以实时 Kong 命令树为准。能由一个命令完整表达的内容写进该命令的描述、选项帮助或校验错误；跨多个命令的 Linear 工作流写进内嵌指南；安装、配置和维护规则写进 `README.md`、`docs/` 或本文件。不要新增与命令树重复的手册。

## 实现边界

- 常见领域操作、名称解析和写入校验使用专用命令。`linear schema` 与 `linear api` 只补专用命令未覆盖的长尾 GraphQL；已有专用写命令时，不用原生 mutation 绕过它的校验、原始值比较或读回。
- `usage` 与根／领域导航从实际 Kong 命令树生成，不维护第二份命令目录。`writes`、`interactive` 和 `outputModes` 描述能力，不代表授权。无子命令的根／领域入口在文本与 `--json` 模式下均输出导航并退出 0，拼错子命令退出 2。
- 全局 `--json`／`-j`、`--jsonl`、`--quiet` 选择机器输出，命令是否支持由自身输出契约决定，不支持或互斥时在任何副作用前拒绝。机器输出 stdout 不混入进度、诊断或提示。
- 指南的 Markdown 是内容唯一事实来源，通过 `docs/guides/embed.go` 静态嵌入二进制。元数据头只使用 `name`、`description`、`commands`；测试（`TestBundledGuidesMatchLiveCommandTree`）必须证明文件、名称、命令引用、内嵌指南引用与实时命令树一致。
- GraphQL schema 通过 `graphql/embed.go` 静态嵌入二进制；`internal/cli/` 中所有嵌入的 GraphQL 文档都由测试对照 `graphql/schema.graphql` 校验。
- 保留 GraphQL 字段名称和嵌套结构。分页 JSON 保留 `{nodes,pageInfo}` 分页连接，拼接 `nodes`，不扁平化或重命名。遇到 `hasNextPage: true` 但 `endCursor` 为空或重复时必须报错，不得静默截断或死循环。
- 保留 Issue 与 Project URL 中的工作区 slug，在读写前与当前凭据对应组织的 `urlKey` 核对；跨工作区链接不得命中当前工作区的同号对象。
- 显式无效输入必须失败，不能回退或静默忽略。错误由 `internal/clierr` 分类并统一输出：JSON 错误只在 stdout 输出一份结果，人类诊断写 stderr。GraphQL／网络／回执错误保留 `none`、`applied`、`unknown` 写入效果（含 `data: null` 且带子字段 `path` 的 mutation 错误记为 `unknown`／退出码 7，以及原生 `api` mutation 在写 `--output` 前记录回执／输出失败退出码 8）。堆栈与底层调试信息只在 `LINEAR_DEBUG=1` 时显示。
- 专用命令与原生 `api` 共用 `internal/graphql` 的请求期限与查询重试。按实际选中的 GraphQL 操作分类，不重试 mutation；总期限包含正文读取与等待，保留调用方更短的取消期限，不丢弃部分数据或改变原始响应结构。OAuth 刷新循环在缺失 GraphQL 信封的 HTTP 401/403 上转为 `AuthError`（退出码 4）。
- 编译产物坚持 `CGO_ENABLED=0`，不引入 CGO 依赖。系统密钥环在 macOS 使用 `security -q -i -X`、Linux 使用 `secret-tool`、Windows 使用纯 Go `wincred`。

## 原始读取与写入

- Issue、Comment、Project、Initiative、Document 的字段替换通过 `internal/basis` 共用原始依据比较；读取保留 `{organization, <API 对象>}`、稳定 ID，以及字段缺失与显式值的区别。
- 原始读取在讨论／编辑前保存；提交前做最终窄读。不能临时读取新值冒充用户的原始依据。仅提交判定为写入的字段，一个字段冲突即拒绝整个更新；Markdown 比较复用 `internal/markdown` 的往返等价规则，只有明确 ID 集合使用集合语义。
- 默认缺依据拒绝；`--unprotected` 只跳过原值比较，保留领域校验。`--replace-old`／`--replace-new` 仍须核验显式 `--if-match` 与 `--base-file`。Document 行内评论锚点检查基于最终快照执行，且为独立守卫（仅 `--allow-anchor-loss` 可放行）。原生增量（如 `projectAddLabel`／`projectRemoveLabel`）不改成完整集合替换，读回按目标成员关系核验。
- 实际 mutation 使用解析后的同一 UUID；按名解析里程碑或团队作用域字段后，最终窄读必须核验所依赖的项目／团队未漂移。
- 原生 `api` 是明确例外：mutation 要求 `--unprotected`，保持 GraphQL 响应，自动分页仅处理 query。

## Kadoraba 实时 API 实验

`LINEAR_KADORABA_API_KEY` 是 Kadoraba 测试工作区的专用实验凭据。只有正确性依赖未文档化或不确定的 Linear API 行为、且确定性本地测试无法裁定时，才使用范围受限的实时实验。

- 在 Kadoraba 测试工作区内，创建、修改和清理本实验自己创建的对象不需另行确认。涉及其他工作区、他人既有对象、预期外成本／停机或无法清理的资源时，先说明要验证的行为和受影响对象，取得用户确认。
- 只检查专用凭据是否存在。不得打印、派生、指纹化、比较或检查其内容；不得读取、使用或回退到已有 `LINEAR_API_KEY`。
- CLI 需要 `LINEAR_API_KEY` 时，只对单个进程映射：`env LINEAR_API_KEY="$LINEAR_KADORABA_API_KEY" <linear-command>`。
- 第一次 mutation 前，用同一个目标可执行文件运行 `auth whoami --json`。只有 `organization.name` 为 `Kadoraba` 或 `organization.urlKey` 为 `kadoraba` 才能继续；其他身份立即停止。
- 使用唯一、可丢弃的测试对象，优先只修改本实验创建的对象。通过生产 CLI 入口清理，等待传播后结构化读回；报告所有无法删除的对象或资产。除非实验本身验证上传，否则不要创建缺少删除入口的独立 upload。
- PR 验收必须测试确切目标提交编译出的二进制（如 `python3 test/contract/build.py` 产物）。Orb `PATH` 上的 `linear` 是源码构建包装脚本，不是发布归档产物。
- 不通过中断 mutation、破坏认证或断网人为制造真实环境中的 `unknown`。这类路径使用确定性故障注入；只有用户另外授权实验及对账计划时才触碰真实远端。

## 开发与验证

1. `go.mod` 与 `mise.toml` 固定 Go、Node.js（运行 conformance runner、fake Linear 与 TypeScript 测试，直接执行 `.ts`，不经构建）、dprint（格式化 TypeScript、JSON、Markdown 与 YAML）、Python、uv、markdownlint-cli2、AutoCorrect 和 prek 版本；`package.json` 与 `package-lock.json` 固定 graphql、TypeScript 等 npm 依赖，克隆后与锁文件变化后运行 `npm ci`。非 Orb 环境按 [README 开发入口](README.md#开发)安装工具和 hook；Orb 只在工具链缺失或损坏时运行 `.agents/setup`，平时由 `.agents/resume` 维护包装脚本和 pre-commit hook。
2. 修改前读取负责该行为的模块及其测试。
3. 行为变化时修改对应层级测试。开发中先跑最窄的相关 `go test -race -run ...`、单条 `mise run conformance -- --binary ... --filter ...` 或 Python 契约用例；测试固定 `TZ=UTC`。
4. 修改 `graphql/schema.graphql` 或内嵌指南后，运行 `go test -race ./...` 确认 schema 校验与指南命令树校验通过，并验证编译产物离开源码目录后仍可离线读取。
5. 修改 Markdown 时检查相对链接；修改 Mermaid 时用目标渲染器解析并实际渲染。
6. 开 Pull Request 前运行完整本地检查：

   ```bash
   mise run verify-release
   mise run test:contract:build
   mise run test:contract -- --binary "$PWD/outputs/contract-install/bin/linear" --report outputs/contract-offline.json
   mise run test:contract:canaries -- --binary "$PWD/outputs/contract-install/bin/linear" --report outputs/contract-canaries.json
   mise run test:contract:safety -- --binary "$PWD/outputs/contract-install/bin/linear" --report outputs/contract-safety.json
   git diff --check
   ```

pre-commit hook 检查暂存文件的 `gofmt`、dprint 格式化、Markdown 结构、中英文排版以及 `test/contract/` 的 Python 静态检查（`ruff` 与 `ty`）。`verify-pull-request.yml` 同时执行 Go 竞态测试与五平台交叉编译、文档与 harness 测试、可执行文件验收、conformance（`conformance/cases/` 全部用例）、Linux Secret Service 密钥环集成测试与 Windows Credential Manager（`wincred`）集成测试；`ship-main.yml` 发布前通过 `workflow_call` 对合并后的提交复跑同一套检查。

本仓是 `schpet/linear-cli` 的 GitHub fork。`gh repo clone` 会把 `upstream` 记为 gh 的默认仓库（`remote.upstream.gh-resolved=base`），不带 `-R` 的 `gh pr`、`gh issue` 会读写上游仓库。gh 命令一律带 `-R jihuanshe/linear`，或者 clone 后先运行 `gh repo set-default jihuanshe/linear`。

push `main` 或发布前取得用户明确授权；其他分支可直接 push。用户要求发布 `main` 时，加载并遵循 `.agents/skills/releasing/SKILL.md`；不要手工修改版本、创建 tag 或另建发布流程。

## 测试设计约束

- 不要在写完生产代码之后才补单元测试。若隔离测试确有必要，先写下该系统可能失败的方式，再写实现和测试。
- 默认用 E2E 测试；复杂功能用 E2E 验证完整行为（经 `cli.Run` 或编译后二进制对 `httptest`／`fake-linear` 运行），并断言 stdout、stderr、退出码、请求与写入状态。
- 只有 E2E 无法有效覆盖的真实风险才保留隔离测试；不要只为实现细节或重复帮助文本写测试。`usage` 与内嵌指南的机器可读元数据是契约，继续由测试覆盖。
