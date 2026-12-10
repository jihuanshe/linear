# Linear CLI

面向人类、AI Agent 和无人值守自动化的 [Linear](https://linear.app/) 命令行工具。它是一个静态 Go 二进制，提供可发现的专用命令、写入前的原值比较、带写入效果的机器回执，以及离线可读的内嵌指南与 GraphQL schema。

> [!IMPORTANT]
> [`jihuanshe/linear`](https://github.com/jihuanshe/linear) 是 [`schpet/linear-cli`](https://github.com/schpet/linear-cli) 的下游 fork，命令面、机器输出契约（`contract: 2`）和写入保护规则都已独立演进，完整契约见 [SPEC.md](SPEC.md)。本项目不是 Linear 的官方产品，也不隶属于 Linear 或得到其认可。

## 快速开始

```bash
mise use -g "github:jihuanshe/linear[minimum_release_age=0s]@latest"
linear auth login           # 粘贴在 Settings > Account > Security & Access 创建的 Personal API key
linear auth whoami --json   # 核对 organization.urlKey 是目标工作区
```

升级与钉版本、Orb 安装脚本 `install.sh`、多工作区、系统密钥环、给 AI 配置独立的应用身份和项目 `.linear.toml` 见[安装、认证与配置](docs/setup.md)。

## 找命令

知道确切命令时直接执行；不确定时从导航往下找，所有入口都由当前二进制的实时命令树生成：

```bash
linear                      # 根导航，加 --json 输出机器可读目录
linear issue                # 领域导航
linear issue update --help  # 单个命令的精确契约
linear usage --json         # 完整命令树与能力元数据
linear guide --list         # 内嵌的跨命令工作流指南
```

常见操作优先用专用命令；专用命令没覆盖的字段用 `linear schema` 查、`linear api` 发 GraphQL。`linear api` 发送 mutation 必须加 `--unprotected`，它不做专用命令的领域校验和原值比较。

## 使用示例

```bash
linear issue list --team ENG --assignee self --state-type unstarted
linear issue search "login bug" --team ENG
linear issue get ENG-123 --json > original.json
linear issue update ENG-123 --base-file original.json --expect-field state --state "In Progress"
```

`--base-file` 保存的是讨论前读到的原值；`--expect-field state` 要求状态在写入前仍与原值一致，否则以冲突退出、不派发写入。多行 Markdown 正文建议经文件或 stdin（`-`）传入，避免 shell 改写：Issue 与评论用 `--body-file`，Project、Initiative 与 Document 的长正文用 `--content-file`。

无人值守执行时分离 stdout 与 stderr，并显式选择 `--json`（`-j`）、`--jsonl` 或 `--quiet`：

```bash
NO_COLOR=1 linear issue get ENG-123 --json >issue.json 2>error.log
```

## 按任务查入口

| 任务                                 | 入口                                                         |
| ------------------------------------ | ------------------------------------------------------------ |
| 安装、登录、切换工作区、AI 应用身份  | [安装、认证与配置](docs/setup.md)                            |
| 命令选择、核对工作区、查询范围与授权 | `linear guide core`                                          |
| 自动化输出、分页、写入效果与并发保护 | `linear guide automation`                                    |
| 编写可独立交接的 Issue               | `linear guide issue-authoring`                               |
| 成员提及、可折叠正文与 Markdown 读回 | `linear guide markdown`                                      |
| 查询专用命令未覆盖的字段             | `linear guide graphql`、`linear schema`、`linear api --help` |
| 完整 `contract: 2` 规范              | [SPEC.md](SPEC.md)                                           |
| 开发、测试与发布                     | [仓库维护规则](AGENTS.md)                                    |

## 上游、反馈与许可证

原项目由 [Peter Schilling](https://github.com/schpet) 及[上游贡献者](https://github.com/schpet/linear-cli/graphs/contributors)创建。本 fork 的命令、自动化、发布或写入规则问题提交到 [`jihuanshe/linear`](https://github.com/jihuanshe/linear/issues)；能在未经修改的上游复现的问题，可以提交到 [`schpet/linear-cli`](https://github.com/schpet/linear-cli/issues)。

本项目依据 [ISC License](LICENSE) 分发。版权所有 (c) Peter Schilling 及贡献者。
