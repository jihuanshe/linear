# Linear CLI

在终端里查找和更新 [Linear](https://linear.app/) Issue、管理项目和文档。脚本和 AI 可以在写入前检查字段是否被改过，再从 JSON 结果判断改动是否生效。

> [!IMPORTANT]
> 本项目从 [`schpet/linear-cli`](https://github.com/schpet/linear-cli) 分叉，独立维护，未经 Linear 官方认可。升级到 v2 可沿用已保存的登录凭据。旧脚本需要按[新版命令和输出格式](SPEC.md)核对参数和结果解析。

## 快速开始

```bash
mise use -g "github:jihuanshe/linear[minimum_release_age=0s]@latest"
linear auth login           # 粘贴在 Settings > Account > Security & Access 创建的 Personal API key
linear auth whoami --json   # 核对 organization.urlKey 是目标工作区
```

升级、固定版本、在 Orb 安装或为 AI 配置独立身份，见[安装、认证与配置](docs/setup.md)。

## 找命令

```bash
linear                      # 列出命令组
linear issue                # 查看 Issue 操作
linear issue update --help  # 查看更新参数和限制
linear usage --json         # 导出当前版本的命令和选项
linear guide --list         # 查看离线指南
```

常见操作优先用专用命令；专用命令没覆盖的字段用 `linear schema` 查、`linear api` 发 GraphQL。`linear api` 发送 mutation 必须加 `--unprotected`，它不做专用命令的领域校验和原值比较。

## 使用示例

```bash
linear issue list --team ENG --assignee self --state-type unstarted
linear issue search "login bug" --team ENG
linear issue get ENG-123 --json > original.json
linear issue update ENG-123 --base-file original.json --expect-field state --state "In Progress"
```

`issue get` 的输出保存到 `original.json`。更新时，`--base-file` 读取这份快照，`--expect-field state` 检查状态。如果状态已变，命令退出并返回 `6`，不发送更新请求。

多行 Markdown 建议从文件或标准输入（`-`）读取，避免 shell 改写。Issue 与评论用 `--body-file`，Project、Initiative 与 Document 的长正文用 `--content-file`。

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
