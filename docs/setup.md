# 安装、认证与配置

## 安装

```bash
mise use -g "github:jihuanshe/linear[minimum_release_age=0s]@latest"
linear --version
```

mise 会安装适用于当前系统的可执行文件。`minimum_release_age=0s` 只为本工具跳过新版本的等待期。升级、固定版本和回滚用 mise 或下文的 `install.sh`。

```bash
mise up github:jihuanshe/linear                                  # 升级到最新 Release
mise exec "github:jihuanshe/linear@<tag>" -- linear --version    # 单次运行指定版本
LINEAR_VERSION="<tag>" bash install.sh --strict                   # 安装指定版本或预发布版
```

需要可复现安装时，把 `latest` 换成 [GitHub Releases](https://github.com/jihuanshe/linear/releases) 中的确切版本。要让某台机器始终跟随最新发布，把全局 mise 配置中的条目写成 `"github:jihuanshe/linear" = { version = "latest", minimum_release_age = "0s" }`。

### Orb setup

在集换社的 Amp Orb 中，工作区的 Linear Skill 会在需要操作 Linear 时准备 CLI。下游仓库无需把安装脚本复制到 `.agents/setup`。

如果构建或测试直接调用 `linear`，仓库仍需显式安装这个依赖。固定 Release 版本，下载对应的 `install.sh`，运行 `bash install.sh --version <tag> --strict`，让安装失败时构建也失败。

### 手动安装

Linux x86_64、Linux aarch64／arm64 和 macOS arm64 可以使用 Release 资产 `install.sh`。依赖 Bash、curl、tar（支持 xz）及 `sha256sum` 或 `shasum`。下面的示例适用于安装失败也能继续的环境：

```bash
if linear_installer="$(mktemp 2>/dev/null)"; then
  linear_curl=0
  linear_http="$(curl -q -fsSL --proto '=https' --retry 2 --retry-all-errors --retry-max-time 60 \
    --connect-timeout 10 --max-time 120 --write-out '%{http_code}' --output "$linear_installer" \
    https://github.com/jihuanshe/linear/releases/latest/download/install.sh 2>/dev/null)" || linear_curl=$?
  case "$linear_curl:$linear_http" in
    0:2??) bash "$linear_installer" || : ;;
    *) echo "WARN: Linear CLI installer download failed curl_exit=$linear_curl http_status=${linear_http:-none}; continuing setup" >&2 ;;
  esac
  rm -f "$linear_installer" 2>/dev/null || echo 'WARN: Linear CLI installer cleanup failed; continuing setup' >&2
else
  echo 'WARN: Linear CLI installer temp file failed; continuing setup' >&2
fi
```

安装器匿名解析当刻 Latest 的确切 tag，并下载同 tag 的平台归档和 `.sha256`；校验和、文件名、二进制版本及最低版本全部通过后，原子替换 `~/.local/bin/linear`。它在 Bash 实际使用的首个 login 文件（`.bash_profile`、`.bash_login`、`.profile`，均不存在时创建 `.bash_profile`）末尾维护一条 local bin 优先的 PATH，每次执行都会将该行移到最后，并验收当前目录和 HOME 中的新 login shell。

默认下限为 `0.0.1794558300-g5800a29`。`LINEAR_VERSION=<tag>` 或 `bash install.sh --version <tag>` 跳过 `latest` 解析并直接安装指定 tag（支持预发布版与不低于下限的回滚版本）；`LINEAR_MIN_VERSION=<tag>` 或 `bash install.sh --min-version <tag>` 可以提高下限。成功时向 stderr 输出一行版本、实际重试次数和耗时；失败时输出一行 `WARN`，包含 `phase`（`resolve-version`、`download`、`checksum`、`unpack`、`install`）、具体 `stage`、最近一次 `curl_exit`（未调用时为 `none`）、累计 `retries` 和 `elapsed` 秒数，保留旧入口并返回 0。`--strict` 使失败返回 1。

如果下载脚本本身失败，上面的代码会报告 `curl_exit` 和 `http_status`，跳过安装，继续执行 setup。

安装事务使用 `~/.local/bin/.linear-install.lock` 目录锁，重叠调用在 `lock` 阶段失败。PATH 文件与二进制在同一锁内验收，失败时恢复两者。进程被 SIGKILL 等强制终止后，先确认没有安装器仍在运行，再检查遗留的 `.linear-install.*`、login 文件旁的 `.linear-profile.*` 中的 `previous` 备份，恢复需要的文件，最后用 `rmdir ~/.local/bin/.linear-install.lock` 解除锁并重试。

Release 同时提供 `install.sh.sha256`；需要独立检查脚本时，从同一确切 tag 下载这两个文件后执行 `sha256sum --check install.sh.sha256`。

## 认证

### 浏览器登录

管理员先在 [Linear 的 OAuth 应用设置](https://linear.app/settings/api/applications/new) 登记回调地址 `http://127.0.0.1:43129/oauth/callback`。使用支持 PKCE 的授权码流程，不强制 DPoP。将应用的 Client ID 设为进程环境变量 `LINEAR_OAUTH_CLIENT_ID`，不要提供 Client secret。CLI 不从项目 `.env` 读取此 ID。

```bash
linear auth login --oauth
linear auth whoami --json   # 检查 source 为 oauth、actor 为 user 和 organization.urlKey
```

登录请求个人读写权限，应用需要返回 `refresh_token` 才能让 CLI 自动续期。SSH 会自动改用手动回调，Orb 或本机端口被占用时运行 `linear auth login --oauth --no-browser`。在本机浏览器打开终端打印的链接，授权后即使页面无法连接，也可从地址栏复制完整回调 URL，在 5 分钟内粘回发起登录的终端。**回调地址含一次性授权码，不要贴进聊天或日志。**

令牌自动刷新，`auth key` 不导出浏览器令牌。`linear auth logout <workspace>` 先吊销授权，失败时保留凭据供重试，无法解析的 OAuth 条目会直接清理本地记录。浏览器登录只使用 Linear 官方 API，需要移除 `LINEAR_GRAPHQL_ENDPOINT` 的自定义地址。已配置 `LINEAR_API_KEY` 时，普通命令仍优先使用它。

### 个人 API key

在 Linear 的 Settings > Account > Security & Access 创建 Personal API key，再登录并核对身份：

```bash
linear auth login           # 交互式隐藏输入 API key；无交互环境改用 --key-stdin
linear auth whoami --json
```

### 凭据优先级

CLI 按以下顺序选择凭据：

1. 环境变量 `LINEAR_API_KEY`（值原样作为 `Authorization` 请求头；OAuth access token 写作 `Bearer <token>`）；
2. `--workspace` 指定的已保存凭据；
3. 配置指定的已保存凭据，依次检查 `LINEAR_WORKSPACE`（环境变量优先于 `.env`）、项目配置的 `workspace`、用户配置的 `workspace`，取第一个已设置的值；
4. 已保存凭据中的默认工作区；
5. 环境变量 `LINEAR_CLIENT_ID` 和 `LINEAR_CLIENT_SECRET`，自动换取临时 OAuth client credentials 令牌；
6. 环境变量 `LINEAR_READONLY_API_KEY`，仅在没有上述凭据时使用。

`LINEAR_API_KEY` 不能与 `--workspace` 同用。已保存的登录凭据优先于 client credentials，即使环境中同时存在 client id／secret。显式选择的工作区不存在、已保存凭据损坏或密钥环读取失败时直接报错，不切换到 app 身份。每次切换工作区都运行 `auth whoami --json`，核对 `organization.id` 和 `organization.urlKey`。

本地存在凭据但没有有效默认工作区时，用 `--workspace` 或 `linear auth default <workspace>` 选择身份。

### 共享只读查询

在 Linear 签发独立密钥，只勾选 `Read` 并限定团队。将 `LINEAR_READONLY_API_KEY` 设为密钥管理器注入的值。使用 Amp Secret Proxy 时，填入代理为 `api.linear.app` 的 `Authorization` 请求头生成的占位符，不加 `Bearer`。其他域名的附件需要单独授权。

`auth whoami --json` 返回 `source=shared_readonly` 时，CLI 拒绝导出共享密钥、解析用户参数 `me` 或 `self`、执行 `favorite` 命令及发送 mutation。共享密钥不接受项目 `.env` 指定的自定义 API 地址。原生 GraphQL 查询和 `--filter` 仍能读取密钥授权范围内的数据，`viewer` 和 `isMe` 都指向签发人。

### 给 AI 配置独立身份

让 AI Agent 以独立的 Linear 应用身份（`actor=app`）读写，名称和图标就是它在 Issue、评论和文档里显示的身份。工作区管理员一次性创建应用：

1. 打开 Linear 的 Settings > API，在 OAuth Applications 中新建应用。
2. Callback URL 必填但本流程不用，可填 `http://localhost`；不勾选 Public，不启用 Webhook。
3. 打开 Client credentials，保存后记下 Client ID 和 Client secret。
4. 令牌默认只能访问公开团队；需要私有团队时，在应用详情页调整团队访问范围。

用密钥管理器注入 `LINEAR_CLIENT_ID` 和 `LINEAR_CLIENT_SECRET`。选择没有 `LINEAR_API_KEY` 和已保存登录凭据的环境，无需运行 `auth login`。先运行 `linear auth whoami --json`，确认 `actor` 为 `app`，再核对应用名 `viewer.name` 和工作区 `organization.urlKey`。

- `LINEAR_CLIENT_SCOPE` 默认 `read`，多 scope 用逗号分隔（如 `read,write`）；读取 Initiative 需额外加 `initiative:read`。同一应用应保持 scope 一致，修改 scope 会吊销该应用已有的全部令牌。
- App 身份的 mutation 失败时，stderr 会注明凭据来源与所需 scope，stdout 仍保留 JSON 错误、原生 GraphQL 回执与写入效果。
- CLI 在首次请求时换取临时令牌、退出时吊销（SIGINT／SIGTERM 也会等待吊销，Windows 强杀与 SIGKILL 除外）；换票与吊销各限 10 秒，不自动重试。若因吊销失败或网络中断无法作废已签发令牌，需在 Linear 应用页面轮换 Client secret。
- 若应用令牌因竞态吊销被拒，CLI 对 query 最多自动换票重试 3 次，对 mutation 绝不重发，细节见 [SPEC.md](../SPEC.md#73-传输与-oauth-不变量)。Linear 的鉴权缓存可能短暂延迟反映吊销结果。
- Client secret 与临时令牌不写入文件、命令行参数或日志，`auth key` 在此模式下拒绝执行；已有 OAuth access token 可直接通过 `LINEAR_API_KEY` 传入，由调用方自行管理吊销。

### 个人凭据的存储与切换

首次登录默认使用系统密钥环（macOS Keychain、Linux Secret Service `secret-tool`、Windows Credential Manager `wincred`）。用 `linear auth list --json` 查看 `storage`。已有明文凭据时，个人 API key 沿用明文存储，浏览器登录必须显式加 `--plaintext` 才能继续。切换存储方式前，先确认能重新登录，再逐个退出所有已保存的工作区。

工作区列表和默认值保存在以下文件中。使用 `--plaintext` 时，密钥也保存在这里。CLI 只按进程环境定位用户配置和凭据，项目 `.env` 不能改它们的目录。

| 系统                           | 文件                                       |
| ------------------------------ | ------------------------------------------ |
| Unix，设置 `XDG_CONFIG_HOME`   | `$XDG_CONFIG_HOME/linear/credentials.toml` |
| Unix，未设置 `XDG_CONFIG_HOME` | `$HOME/.config/linear/credentials.toml`    |
| Windows                        | `%APPDATA%\linear\credentials.toml`        |

```bash
linear auth login --key-stdin --plaintext  # 无交互且无系统密钥环时明确选择明文存储
linear auth list                           # 列出本地已保存工作区
linear auth default <workspace>            # 设置默认工作区
linear auth whoami --json                  # 联网核验当前身份与组织
linear auth logout <workspace>             # 移除指定工作区的本地凭据
```

`auth list` 只展示本地凭据库存，实际联网检查用 `auth whoami`。普通命令只读取选中工作区的凭据。

脚本和 CI 优先从密钥管理器向单个进程注入 `LINEAR_API_KEY`。CLI 会加载当前目录 `.env`（不覆盖已存在的环境变量）；从环境密钥切换到已保存账号前，先检查 `.env`。明文凭据和 `.env` 容易进入源码、备份或日志，不要用于长期共享密钥。`linear auth key` 只在底层 HTTP 客户端确实需要时使用。

配置文件不能保存 `api_key`。已有该字段时，实际读取配置的操作会拒绝执行；先通过 `auth login` 保存并核对密钥，再移除 TOML 中的密钥字段。

## 项目配置

项目配置直接编辑 `.linear.toml` 或 `.config/linear.toml`：

```toml
workspace = "acme"
team_key = "ENG"
issue_sort = "priority"
issue_create_assign_self = "never"
```

普通设置按「命令选项 → `LINEAR_<KEY>` → `.env` → 项目 TOML → 用户 TOML → 默认值」选择。项目设置只覆盖写出的 key；认证凭据和工作区选择遵循本页前面的独立顺序。

- `team_key`（`LINEAR_TEAM_KEY`）：团队可读 key（如 `ENG`），不是团队 UUID。
- `issue_sort`（`LINEAR_ISSUE_SORT`）：`manual`、`priority`、`created`、`updated`、`state`。
- `issue_create_assign_self`（`LINEAR_ISSUE_CREATE_ASSIGN_SELF`）：`always`、`never` 或 `auto`（非交互模式下 `auto` 不强制分配给自己）。

显式非法值报错，不按未设置处理。

项目根或当前目录存在旧文件名 `linear.toml` 时，读取配置的命令报错；把其中的非密钥设置移到 `.linear.toml`。用户级 `$XDG_CONFIG_HOME/linear/linear.toml`、`$HOME/.config/linear/linear.toml` 和 Windows `%APPDATA%\linear\linear.toml` 不受此项目文件名规则影响。

根／领域导航、帮助、`version`、`usage`、`guide` 和离线 `schema` 不读取配置、`.env` 或私有凭据，配置损坏时仍可离线查阅。实际使用配置或凭据的命令会报告对应错误。

## 在终端查看截图

在 Rex、kitty 或 Ghostty 里直接运行 `linear issue get ENG-1` 或 `linear document get <slug>`，CLI 默认在 Markdown 图片链接下方预览 Linear 托管的 PNG。加 `--include comments` 也能看到评论里的截图。预览成功且安装了 `less` 时，长内容自动分页，按 `q` 退出。设置 `PAGER=cat` 可关闭自动分页。用管道把输出交给 `less` 时只会得到原文。

在项目或用户 TOML 中设置 `inline_images = false` 可关闭预览。也可以临时运行 `LINEAR_INLINE_IMAGES=0 linear issue get ENG-1`。环境变量接受 `true`、`false`、`1` 和 `0`。使用 tmux、screen、其他不支持的终端或设置 `NO_COLOR` 时，CLI 保留链接，不下载图片。

在 macOS 和 Linux 上，用静态 API key 预览过的截图存入当前用户缓存目录下的 `jihuanshe-linear-images`。浏览器 OAuth 和 client credentials 使用临时令牌，不写入磁盘缓存。如需清除本地副本，可删除该子目录。缓存目录权限不安全或无法确认时，CLI 跳过磁盘缓存。

## 运行时开关

| 变量                      | 作用                                |
| ------------------------- | ----------------------------------- |
| `LINEAR_GRAPHQL_ENDPOINT` | 使用受控 GraphQL 代理；仍需核对身份 |
| `LINEAR_DEBUG=1`          | 在 stderr 输出底层错误与调试信息    |
| `NO_COLOR=1`              | 禁止颜色与终端样式                  |

`--json`（`-j`）、`--jsonl`、`--quiet` 是全局输出选项，命令是否支持以 `usage --json` 的 `outputModes` 为准；其他选项查看 `linear <command> --help`。无人值守输出、依据比较和写入效果见 `linear guide automation`。
