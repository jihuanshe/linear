# Linear CLI

面向人类、AI Agent 和无人值守自动化的 [Linear](https://linear.app/) CLI（Go 单二进制、`CGO_ENABLED=0`、`contract: 2`）。它提供可发现的专用命令、可保存的原始读取与并发冲突保护、写入效果回执以及离线内嵌指南与 GraphQL schema。

> [!IMPORTANT]
> [`jihuanshe/linear`](https://github.com/jihuanshe/linear) 是 [`schpet/linear-cli`](https://github.com/schpet/linear-cli) 的下游 fork，具有独立的命令面、机器输出契约与写入保护规则。完整契约见 [SPEC.md](SPEC.md)。

本项目不是 Linear 的官方产品，也不隶属于 Linear 或得到其认可。

常见 Linear 操作优先走专用命令；`linear schema` 和 `linear api` 用于专用命令未覆盖的 GraphQL 能力。`linear api --unprotected` 可以显式发送原生 mutation，保留 GraphQL 响应；它不提供专用命令的领域校验或原值比较。

## 快速开始

使用 mise 安装最新的滚动发布构建：

```bash
mise use -g "github:jihuanshe/linear[minimum_release_age=0s]@latest"
linear --version
linear version --json
```

mise 会选择匹配 macOS、Linux 或 Windows 的预编译静态二进制，运行时无需外部解释器。`minimum_release_age=0s` 只为本工具跳过 mise 对新 GitHub Release 的默认等待时间。需要可复现安装时，把 `latest` 换成 [GitHub Releases](https://github.com/jihuanshe/linear/releases/latest) 中的确切版本。

在 Linear 的 Settings > Account > Security & Access 创建个人 API 密钥，然后登录并核对身份：

```bash
linear auth login
linear auth whoami --json
```

多工作区、系统密钥环、CI 凭据、Orb 安装脚本 `install.sh` 与项目 `.linear.toml` 配置见[安装、认证与配置](docs/setup.md)。

### 更新与钉版本

`contract: 2` 不再内置自更新命令；升级与回滚统一由 `mise` 或 Release 资产 `install.sh` 负责：

```bash
# 使用 mise 升级到最新 Release
mise up github:jihuanshe/linear

# 单次运行指定版本（不受 mise 24 小时等待期限制）
mise exec "github:jihuanshe/linear@<tag>" -- linear --version

# 使用 install.sh 安装指定版本或预发布版
LINEAR_VERSION="<tag>" bash install.sh --strict
```

要让某台机器始终跟随最新发布，可以把全局 mise 配置中的该条目设为：

```toml
"github:jihuanshe/linear" = { version = "latest", minimum_release_age = "0s" }
```

## 给 AI 配置独立身份

让 AI Agent 以独立的 Linear 应用身份（`actor=app`）访问 Linear。CLI 可以自动取得 OAuth client credentials 临时令牌，并在命令结束时吊销。

工作区管理员一次性创建应用：

1. 打开 Linear 的 Settings > API，在 OAuth Applications 中新建应用。名称和图标就是 AI 在 Issue、评论和文档中显示的身份。
2. Callback URL 是必填项，但本流程不使用它，可填 `http://localhost`；保持非公开（不勾选 Public），不启用 Webhook。
3. 打开 Client credentials，保存后记下 Client ID 和 Client secret。
4. 令牌默认只能访问公开团队。需要访问私有团队时，在该应用详情页调整团队访问范围。

在没有已保存个人登录凭据的运行环境中，用密钥管理器向 CLI 进程注入 `LINEAR_CLIENT_ID` 和 `LINEAR_CLIENT_SECRET`，并移除 `LINEAR_API_KEY`。随后直接执行：

```bash
linear auth whoami --json
linear issue get ENG-123 --json
```

`whoami` 输出 `"app": true`、应用名称和预期的 `organization.urlKey` 后，再读取目标工作区的数据。scope 默认 `read`；需要写入时设置 `LINEAR_CLIENT_SCOPE=read,write`。同一应用在同一工作区的进程应使用一致的 scope，改变 scope 会使已有应用令牌失效。

临时令牌只保存在内存中；成功、失败、SIGINT 和 SIGTERM 都会触发吊销。凭据优先级、吊销失败处理与平台限制见[安装、认证与配置](docs/setup.md#认证)。

## 找命令和工作流

知道确切命令时直接执行。不确定命令时按需查看：

```bash
linear                      # 根导航（支持 --json）
linear issue                # Issue 领域导航（支持 --json）
linear issue create --help  # 单个命令的精确契约
linear usage --json         # 机器可读命令树与能力元数据
linear usage --summary -j   # 精简命令摘要
linear guide                # 内嵌指南索引（5 篇）
linear guide automation     # 自动化契约与写入保护指南
```

`usage` 和 `--help` 由当前二进制的实时命令树生成。指南与 GraphQL schema 随二进制静态嵌入，可离线读取。

## 使用示例

```bash
linear issue list --team ENG --assignee self --state-type unstarted
linear issue search "login bug" --team ENG
linear issue get ENG-123
linear issue get ENG-123 --json > original.json
linear issue update ENG-123 --base-file original.json --state "In Progress"
```

批量按 ID 或完整 URL 查询使用 `linear issue list --id ...`／`--url ...`（不可与筛选、排序或分页参数混用）；跨工作区 Issue／Project URL 会在读写前被拒绝。多行 Markdown 使用 `--description-file`、`--body-file` 或 `--content-file`（`-` 表示 stdin），避免 shell 引号改写正文。

无人值守执行应分离 stdout 与 stderr，并显式指定 `--json`（`-j`）、`--jsonl` 或 `--quiet`：

```bash
NO_COLOR=1 linear issue get ENG-123 --json >issue.json 2>error.log
jq -e '.meta.organization.id and .data.id' issue.json >/dev/null
```

## 按任务查入口

| 任务                                   | 入口                                                         |
| -------------------------------------- | ------------------------------------------------------------ |
| 发现命令、选项与机器能力               | `linear`、`linear <domain>`、`linear usage --json`、`--help` |
| 读取跨命令工作流                       | `linear guide`、`linear guide <name>`                        |
| 登录、切换工作区、排查凭据、安装与配置 | [安装、认证与配置](docs/setup.md)                            |
| 让 AI 以独立的 Linear 应用身份读写     | [给 AI 配置独立身份](#给-ai-配置独立身份)                    |
| 自动化输出、分页、写入效果与并发保护   | `linear guide automation`                                    |
| 编写可独立交接的 Issue                 | `linear guide issue-authoring`                               |
| Markdown 往返规范化与替换语义          | `linear guide markdown`                                      |
| 查询专用命令未覆盖的字段               | `linear guide graphql`、`linear schema`、`linear api --help` |
| 完整 `contract: 2` 规范                | [SPEC.md](SPEC.md)                                           |
| 贡献代码                               | [仓库维护规则](AGENTS.md)                                    |
| 发布 `main`                            | [发布 Skill](.agents/skills/releasing/SKILL.md)              |

## 开发

`go.mod` 与 `mise.toml` 固定 Go、Node.js（供 conformance runner 与 fake Linear 使用）、dprint（格式化检查）、Python、uv、markdownlint-cli2、AutoCorrect 和 prek 版本，`mise.lock` 记录各平台下载地址与校验和；`package-lock.json` 固定 npm 依赖：

```bash
git clone https://github.com/jihuanshe/linear
cd linear
mise trust
mise install --locked go node dprint python uv npm:markdownlint-cli2 github:huacnlee/autocorrect prek
mise exec -- npm ci
mise run hooks:install
mise run verify-release
```

`mise.toml` 升级 prek 后重新运行 `mise run hooks:install`；`package-lock.json` 变化后重新运行 `mise exec -- npm ci`。门禁范围、模块约束、实时 API 实验和发布规则见 [`AGENTS.md`](AGENTS.md#开发与验证)；`main` 的滚动发布按[发布 Skill](.agents/skills/releasing/SKILL.md)执行。

[Conformance 用例](conformance/README.md)以纯文本描述命令输入和可观察结果，对编译后的二进制并行运行：

```bash
mise run conformance:build
mise run conformance -- --binary "$PWD/outputs/conformance/linear" --filter version/contract-2
```

[可执行文件验收](test/contract/README.md)直接运行编译后的 CLI 二进制，测试程序只依赖 Python 标准库：

```bash
mise run test:contract:check
mise run test:contract:build
mise run test:contract -- --binary "$PWD/outputs/contract-install/bin/linear" --report outputs/contract-offline.json
mise run test:contract:canaries -- --binary "$PWD/outputs/contract-install/bin/linear" --report outputs/contract-canaries.json
mise run test:contract:safety -- --binary "$PWD/outputs/contract-install/bin/linear" --report outputs/contract-safety.json
```

## 上游、反馈与许可证

原项目由 [Peter Schilling](https://github.com/schpet) 及[上游贡献者](https://github.com/schpet/linear-cli/graphs/contributors)创建。本 fork 特有的命令、自动化、发布或写入规则问题请提交到 [`jihuanshe/linear`](https://github.com/jihuanshe/linear/issues)；也能在未经修改的上游复现的问题，可以提交到 [`schpet/linear-cli`](https://github.com/schpet/linear-cli/issues)。

本项目依据 [ISC License](LICENSE) 分发。版权所有 (c) Peter Schilling 及贡献者。
