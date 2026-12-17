---
title: CLI 命令参考
description: ssh-skill 全部 CLI 子命令、参数和用法参考
doc_type: reference
last_updated: 2026-12-17
audience: [所有开发者, 日常使用者]
---

# CLI 命令参考

`ssh-skill` 是单一二进制，通过子命令路由。所有命令以 `ssh-skill <subcommand> [flags]` 形式调用。

## 全局约定

- **没有全局 flag**：`--server` 以及 `--verbose`、`--json`、`--timeout` 等都由各子命令自己的 `flag.FlagSet` 注册，因此只对注册了它的命令有效（例如 `add` 没有 `--server`，`exec` 没有 `--local`）。
- `--server`：引用已配置服务器的 ID（通过 `ssh-skill add --id` 指定）。
- 所有服务器配置和凭证存储在 `~/.ssh-skill/`（可通过 `SSH_SKILL_CONFIG_DIR` 环境变量覆盖）。
- 每个子命令都支持 `-h` / `--help`：只打印用法并以退出码 `0` 结束，**不读写任何文件、不建立连接**（`vault init --help` 不会初始化）。
- 未知 flag 或多余的位置参数直接报错退出（退出码非 `0`），不会执行该命令的正文。
- `exec`、`upload`、`download`、`test`（含独立网关的 `jumpserver test` / `jumpserver exec`）在目标解析成功并进入对应操作后尝试追加审计，即使操作失败；参数、配置加载或目标解析失败不写。`add`、`remove`、`list`、`vault init`、`jumpserver add`、`jumpserver list`、`jumpserver remove`、`jumpserver assets`、`jumpserver accounts` 不写。
- 联网命令的 `--json` 用于报告目标解析和操作结果：目标查找或解密失败时没有 `result`。帮助仍输出文本；参数校验或配置加载失败时，stdout 没有 JSON，错误写入 stderr。`jumpserver` 各子命令的 `--json` 输出本地/远程结果对象，不输出密码/凭据字段。
- 所有超时类 flag 在连接前校验，非法值直接报错退出，不会打开连接。

## 命令总览

| 命令 | 用途 | 需要 Vault |
|------|------|-----------|
| `vault init` | 初始化加密保险库 | — |
| `jumpserver` | 管理独立 JumpServer 网关并动态查询/执行目标 | ✅ |
| `add` | 添加服务器配置 | ✅ |
| `remove` | 删除服务器配置 | ✅ |
| `list` | 列出所有已配置服务器 | ✅ |
| `exec` | 在远程服务器执行命令 | ✅ |
| `upload` | 上传文件到远程服务器 | ✅ |
| `download` | 从远程服务器下载文件 | ✅ |
| `test` | 测试 SSH 连接 | ✅ |

---

## vault init

初始化加密保险库，创建 `~/.ssh-skill/` 目录和加密密钥。

```bash
ssh-skill vault init
```

`ssh-skill vault init --help`（或 `-h`）只打印用法并退出，不创建、不改写任何文件。

**行为**：
- 已有密钥与 vault 匹配且写入成功时，保留密钥和服务器配置，但会重新加密并覆盖 vault，并非只读操作。
- 密钥不存在时生成 32 字节随机 AES-256 密钥（`.vault-key`，创建时请求权限 0600；Windows 访问控制依赖 ACL）。
- `.vault-key` 存在但长度不是 32 字节时，命令报错退出，不会自动替换该文件。
- 配置文件不存在时创建空加密配置文件；已存在则解密加载后重新加密写回（内容保留，密文字节会因新 salt 变化）。
- 若 `.vault-key` 缺失但 `servers.json.age` 仍存在，命令会先生成新密钥，随后因无法解密旧文件而失败；这不是恢复手段。保留现有文件并优先恢复匹配备份；只有确认放弃原数据后才重置重建。
- 成功输出中的 `Vault key and empty configuration file created.` 是固定文案，即使已有服务器配置也会打印；以相邻的 `Servers:` 数量为准。
- 首次创建 key 没有多进程互斥，其他加载配置的命令也可能创建 key；必须串行化同一配置目录的首次使用和 vault 的读写。
- vault 直接覆盖写入，中断或写入失败可能损坏文件；并发修改也可能丢失更新。特殊文件元数据不作保证，详见 [`security.md`](./security.md#写入与发布)。
- **共享配置目录的旧版二进制风险**：旧版二进制不认识 `jumpserver` / `jumpservers` 字段；若它执行会保存 vault 的命令（`add`/`remove`/`vault init`/`jumpserver add`/`jumpserver remove` 等），会按旧结构重新加密写回并静默丢失 JumpServer 字段。共享同一配置目录的所有二进制/skill 须同步升级；修改前备份 `.vault-key` 与 `servers.json.age`；旧版只读命令不写回。当前不提供 vault 版本迁移/转换代码。

> 配置目录可通过 `SSH_SKILL_CONFIG_DIR` 环境变量覆盖，**不接受命令行 flag**（这是有意设计，避免每个命令都要重复解析 config-dir flag）。

**如需完全重置**（会丢失已有凭证与配置）：删除整个配置目录后重新初始化。

---

## jumpserver

管理独立 JumpServer 网关并动态查询/执行目标。旧单资产模式（`add --jumpserver-asset/--jumpserver-system-user`）保持原有用法；独立网关只保存网关登录信息，不绑定资产，也不出现在普通 `list` 中。两类条目共享同一加密 Vault；旧版二进制保存 Vault 时会丢弃不认识的字段（见 [`vault init`](#vault-init)）。

### 网关管理（add / list / remove）

```bash
ssh-skill jumpserver add --id <id> --host <host> --user <login> \
  --auth-type password [--password-stdin] [--port 2222] [--name <name>] \
  [--api-url https://<host>[:port]]

ssh-skill jumpserver add --id <id> --from-server <legacy-jumpserver-id> \
  [--name <name>] [--api-url https://<host>[:port]]

ssh-skill jumpserver list [--json]
ssh-skill jumpserver remove --id <id>
```

- `--host` / `--port` / `--user` 是 KoKo 网关地址与 JumpServer 登录账号；`--port` 默认 `2222`。`--user` 必须是纯 JumpServer 登录名，不接受 `login@system@asset` 复合用户名。`--auth-type` 仅支持 `password`；`--password-stdin` 读取一行密码，非终端必须使用，终端省略该 flag 时会无回显提示。密码加密存入 Vault。
- `--api-url` 可选，**只在 `jumpserver add` 指定**，要求与 `--host` 同主机的受信 HTTPS origin（`https://<host>[:port]`），不允许凭据、路径、query 或 fragment；它只供 `jumpserver accounts` 使用的 JumpServer v2.28 当前用户授权接口，不影响 `assets`/`test`/`exec`。`accounts` 等其它 `jumpserver` 子命令不接受 `--api-url`。
- `--from-server <旧单资产 JumpServer ID>` 从旧记录复制 KoKo 主机/端口、登录用户和加密密码字段（不复制明文）；旧记录保留不变，两者不绑定、不自动同步。只能使用密码认证、非 Bastion、纯登录名的旧单资产 JumpServer 记录，且不能与 `--host` 等连接参数同时使用。
- `jumpserver list` 只列出本地网关摘要（`--json` 输出通用 JSON 信封，`result` 为本地摘要数组，元素包含 `id`/`name`/`host`/`port`/`user`/`auth_type` 与可选 `api_url`，不显示加密密码/凭据字段或旧单资产目标）；`jumpserver remove --id` 只删除对应网关条目，不影响普通服务器或旧单资产记录。网关条目与服务器条目分开存储，普通 `add`/`remove`/`list`/`--server` 不读写网关条目；网关 ID 在网关条目内唯一。

### assets

```bash
ssh-skill jumpserver assets --id <gateway> [--search <部分名称或IP>] \
  [--timeout <秒>] [--connect-timeout <秒>] [--verbose] [--json]
```

使用网关保存的登录账号经普通 SSH 用户名登录 KoKo 做只读菜单查询，自动翻页完整解析所有页。输出只包含资产 `name` 和 `ip`；`--search` 按名称或 IP 的子串过滤，**不区分大小写**。不选择任何资产、不触发自动登录，也不写入 Vault 或磁盘；未配置 `--api-url` 不影响此命令。`--timeout` 默认 `30` 秒；资产发现为单次尝试且最多 `30` 秒（见下方超时说明）。

### accounts

```bash
ssh-skill jumpserver accounts --id <gateway> --asset <完整名称、IP或UUID> [--json]
```

仅在网关于 `jumpserver add` 配置了同主机受信 HTTPS `--api-url` 时可用（未配置会报 `config_invalid`，不会回退到 SSH/选资产），通过 JumpServer v2.28 当前用户授权接口查询账号；按完整名称、IP 或 UUID 匹配授权资产，歧义时要求改用 UUID。只返回 `protocol=ssh` 且 `actions` 含 `connect` 或 `all` 的账号，输出/JSON 仅投影 `id`/`name`/`username`/`protocol`，不返回密码等原始字段；不支持 MFA，也不会为了读取账号而选择资产或触发自动登录。API 请求内部最多 30 秒。

### test / exec

```bash
ssh-skill jumpserver test --id <gateway> --asset <完整名称或IP> --user <系统账号> \
  [--json] [--verbose] [--timeout <秒>] [--connect-timeout <秒>]

ssh-skill jumpserver exec --id <gateway> --asset <完整名称或IP> --user <系统账号> \
  --command <cmd> [--json] [--verbose] [--timeout <秒>] [--connect-timeout <秒>]
```

每次调用实时查询 KoKo 资产，要求 `--asset` 与某个资产的**完整名称或 IP** 唯一匹配（不接受子串/前缀，匹配区分大小写），再按解析出的 IP 和显式指定的目标系统账号 `--user` 执行；账号权限由 KoKo 核验。`--user` 是目标系统账号，不是网关登录账号。无匹配或有多个匹配时直接失败：不猜测、不切换连接路径、不自动连接其他资产。如果用户已明确指定目标资产与系统账号，直接使用，无需反复确认；只有目标或权限身份不清时才先询问用户；不要做探测性试登。未配置 `--api-url` 不影响 `test`/`exec`。

动态路径沿用旧 JumpServer PTY 路径的约束与输出语义：目标 shell 需为 POSIX sh，命令非交互，拒绝除 LF 外的 ASCII C0 控制字符与 DEL 且 wrapper 每物理行有保守上限 `3584` 字节；`--verbose` / `--json` / 退出码语义见旧 JumpServer 的 [`exec`](#exec) / [`test`](#test) 说明；不支持 `upload`/`download`。

**超时**：`--timeout` 正数为整个操作预算，包含 KoKo 资产发现与后续执行；发现阶段只尝试一次（不重试）且最多 30 秒，发现耗尽预算时不会进入执行。`--timeout 0` 仍将发现限制在 30 秒内；`--connect-timeout` 控制单次连接尝试，默认 30 秒。默认 `--timeout`：`assets` 为 `30`，`exec` 为 `30`，`test` 为 `0`（后续 probe 保留旧 JumpServer 默认 30 秒上限）。

**审计**：动态 `jumpserver test`/`exec` 在进入执行后才写审计（发现/解析失败不写），`action` 仍为 `test`/`exec`；`server_id` 为 `jumpserver:<gatewayID>:<hex(SHA256(canonicalIP + "\x00" + systemUser)[:12])>`（canonicalIP 为 `net.IP.String()`），`jumpserver exec` 的 `command` 固定为 `[redacted]`，不记录明文资产或系统用户。旧 `--server`/旧单资产入口的审计保持原格式（使用服务器 ID，`exec` 的 `command` 仍为明文命令）。`jumpserver add`/`list`/`remove`/`assets`/`accounts` 不写审计（详见 [`security.md`](./security.md#审计日志)）。

---

## add

添加服务器配置。密码经 AES-256-GCM 加密后存储。

```bash
ssh-skill add [flags]
```

**必需标志**：

| 标志 | 类型 | 说明 |
|------|------|------|
| `--id` | string | 服务器唯一标识（后续命令引用） |
| `--host` | string | 主机名或 IP 地址 |
| `--auth-type` | string | 认证方式：`password`、`key`、`agent` |

**可选标志**：

| 标志 | 类型 | 默认 | 说明 |
|------|------|------|------|
| `--name` | string | 空 | 人类可读名称 |
| `--port` | int | `22`（JumpServer 模式未显式传入时为 `2222`） | SSH 端口；普通模式未显式传入时为 `22`；JumpServer 模式未显式传入时默认 `2222`，显式非零端口保留 |
| `--user` | string | `root` | SSH 登录用户名（JumpServer 模式下为 JumpServer 登录用户名） |
| `--password` | string | — | 旧密码录入方式（兼容保留）。密码加密后存储；值会出现在 argv、shell 历史与进程列表（`ps`）中，建议改用 `--password-stdin` 或终端提示 |
| `--password-stdin` | bool | `false` | 从 stdin 读取一行密码（去掉末尾 `\n`/`\r\n`，空值报错）。与 `--password` 同时给出报错；只能与 `--auth-type password` 一起使用；非终端不输出提示，终端下用无回显读取（提示写 stderr）。任何错误/帮助/标准输出/日志均不输出密码 |
| `--key-path` | string | — | 私钥路径（auth-type=key 时必需，支持 `~` 展开） |
| `--jumpserver-asset` | string | — | JumpServer 目标资产 IP 或 UUID（启用 JumpServer SSH 网关模式） |
| `--jumpserver-system-user` | string | — | JumpServer 目标系统用户名或 UUID |

> 注：当前实现不暴露 `--key-passphrase`、`--bastion-id`、`--config-dir` 等 flag，也不读取 `SSH_AUTH_SOCK`（agent 认证只在连接阶段读取）。CLI 也没有 bastion 配置入口；vault 内的 `Bastion` 字段只能由测试或其他内部代码写入，当前没有受支持的用户命令可添加跳板机。

**密码录入**：
- `--auth-type password` 且未提供 `--password`/`--password-stdin` 时：stdin 是终端则向 stderr 提示并无回显读取密码；stdin 不是终端则保持旧错误 `--password is required for auth-type=password`。
- `--password-stdin` 与 `--password` 同时给出会报错且不写 vault；与非 `password` 认证类型同时给出也会报错。管道输入一行（去掉末尾 `\n`/`\r\n`）；终端下提示写 stderr 且无回显。旧 `--password <secret>` 用法仍按原方式工作，但密码会进入 argv/历史/`ps`，有新泄露风险。
- 自动化示例（密码不出现在命令行/日志）：

```bash
# protected stdin file (0600, outside the repo)
ssh-skill add --id my-server --host 10.0.0.1 --user root \
  --auth-type password --password-stdin < /path/to/my-server.pwd

# secret manager pipe (placeholder command)
secret-tool lookup service ssh-skill id my-server | \
  ssh-skill add --id my-server --host 10.0.0.1 --user root \
    --auth-type password --password-stdin
```

本地 vault 只加密保存 vault 字段：密码/凭据字段属于 vault；私钥文件本身不被 `ssh-skill` 加密或拷贝，私钥路径在加密 vault 内以明文字符串保存；agent 认证不保存密码。同机同用户可读 `.vault-key` 和 `servers.json.age` 者可以解密。JumpServer 模式下保存的是 **JumpServer 登录密码**，不是目标资产密码。

**JumpServer SSH 网关模式**：`--jumpserver-asset` 与 `--jumpserver-system-user` 必须同时提供或同时省略；只给一个会报错且不写 vault。启用后，`--host`、`--port`、`--user` 和 `--auth-*` 描述的是 **JumpServer 网关（KoKo）地址与 JumpServer 登录账号**，密码仍由 vault 加密存储；不保存目标资产密码（由 JumpServer 管理）。JumpServer 模式下未显式传入 `--port` 时默认使用 `2222`；显式传入 `--port 0` 也在保存时归一化为 `2222`（避免显示/审计 `host:0`），显式非零 `--port` 保留用户值。旧/手工 vault 中 JumpServer 的 `Port=0` 在连接、`list`/`test` 显示与审计中也会按 `2222` 处理。`add` 会用 `loginUser@systemUser@asset`（字段含 `@` 时退回 `#`；无法选分隔符时报错）提前校验用户名格式；资产和系统用户既可以是 IP/用户名，也可以是一对 UUID。

```bash
# JumpServer 网关（KoKo，默认端口 2222）；建议从受保护 stdin 或终端提示录入登录密码
ssh-skill add --id jump-web --name "JumpServer Web" \
  --host jumpserver.example.com \
  --user alice --auth-type password --password-stdin \
  --jumpserver-system-user ops --jumpserver-asset 10.0.0.10 < /path/to/jumpserver-login.pwd

# 旧 --password 用法仍兼容，但密码会进入 argv/历史/ps
ssh-skill add --id jump-web --host jumpserver.example.com \
  --user alice --auth-type password --password <jumpserver-login-password> \
  --jumpserver-system-user ops --jumpserver-asset 10.0.0.10
```

> JumpServer 模式与 vault 中的 `Bastion` 配置互斥：同时存在时连接返回 `config_invalid`。
> 当前 JumpServer 直连仅使用 `ssh.Password`；若该账号依赖 SSO、强制 MFA/登录确认（`keyboard-interactive`）或网关禁用密码认证，本地密码直连可能失败，当前未实现 `keyboard-interactive`/MFA 交互。浏览器 connection token 验证只证明 KoKo PTY 链路，不等于密码直连已现场验证。
> 旧单资产模式保持兼容；独立网关（不绑定资产）使用 [`jumpserver`](#jumpserver) 命令，`jumpserver add --from-server <旧单资产 ID>` 可复制其登录凭据但不会修改或同步旧记录。

---

## remove

删除服务器配置。

```bash
ssh-skill remove --id <server-id>
```

**必需标志**：

| 标志 | 类型 | 说明 |
|------|------|------|
| `--id` | string | 要删除的服务器 ID |

---

## list

列出所有已配置的服务器（不含密码）。

```bash
ssh-skill list
```

输出表格列：`ID`、`HOST`（`host:port`）、`NAME`、`AUTH`（认证类型；配置了私钥路径时显示 `key:<path>`）。

没有任何 JumpServer 条目时输出保持旧格式，不增加列；存在任意 JumpServer 条目时增加 `MODE` 与 `TARGET` 两列：普通条目为 `ssh` / `-`，JumpServer 条目为 `jumpserver` / `asset=<asset> system_user=<system_user>`。普通 `list` 只显示 `add` 添加的服务器条目（含旧单资产 JumpServer）；独立网关不在这里展示，使用 [`jumpserver list`](#jumpserver)。示例（列宽对齐，值以占位符展示）：

```text
ID                   HOST                           NAME                      AUTH       MODE         TARGET
--------------------------------------------------------------------------------------------------------------------------------------
prod                 10.0.0.1:22                    Production                agent      ssh          -
jump-web             jumpserver.example.com:2222    JumpServer Web            password   jumpserver   asset=10.0.0.10 system_user=ops
```

---

## exec

在远程服务器执行命令。

审批仅当经 Claude Code skill / Bash 权限策略调用时出现；裸 CLI 二进制直接运行时无审批。

```bash
ssh-skill exec --server <id> --command <cmd> [flags]
```

**必需标志**：

| 标志 | 类型 | 说明 |
|------|------|------|
| `--server` | string | 目标服务器 ID |
| `--command` | string | 要执行的命令 |

**可选标志**：

| 标志 | 类型 | 默认 | 范围 | 说明 |
|------|------|------|------|------|
| `--timeout` | int（秒） | `30` | `>= 0` | **全会话总超时**，覆盖拨号 + 握手 + 命令执行；`0` 表示不设总超时（仍受 `--connect-timeout` 约束） |
| `--connect-timeout` | int（秒） | `30` | `>= 0` | 单次连接尝试的拨号 + 握手超时；`0` 回退默认 30s |
| `--verbose` | bool | `false` | — | 向 stderr 打印一行阶段耗时与重试次数 |
| `--json` | bool | `false` | — | 向 stdout 打印单个 JSON 对象 |

`--verbose` 的行格式：

```text
[ssh-skill] exec stage=<stage> dial=<n>ms kex=<n>ms auth=<n>ms session=<n>ms total=<n>ms retries=<n> error_kind=<kind>
```

`--json` 报告结果时，stdout 输出一个对象：`{ "ok": bool, "error"?: string, "error_kind"?: string, "diagnostics"?: {...}, "result"?: {...} }`；stderr 不输出远端内容、进度或耗时信息。远端 stderr 在 `result.stderr` 中，耗时在 `diagnostics` 中。

**退出码**（方案 B）：

| 进程退出码 | 含义 |
|-----------|------|
| `0` | 客户端成功完成 SSH 会话（**含**远程命令非零退出） |
| `1` | 客户端/配置/连接/会话失败（按前述规则用 JSON 或 stderr 报告） |

远程命令的退出码写入审计日志 `audit.log` 的 `exit_code` 字段，**不会**透传为进程退出码。不要依赖进程状态判断远程成功与否；也不要把 `255`/`-1` 当作本工具的进程退出码语义。

**JumpServer 模式行为**：

- JumpServer 的 KoKo 只支持要求 PTY 的交互式 shell，不支持非 PTY exec。`exec` 会建立标准 SSH 连接（登录用户名为 `loginUser@systemUser@asset` 或 `#` 分隔形式），请求 `xterm` PTY 并发送 POSIX shell wrapper（通常一行；命令含换行时 wrapper 会跨多行）：先用命令替换准备 stderr 临时文件（仅在创建临时文件路径的命令替换子 shell 中执行 `umask 077`：正常 `mktemp /tmp/ssh-skill.XXXXXX` 创建 `0600` 文件；失败回退 `/tmp/ssh-skill-$$.err`，在 `umask 077` + `set -C`（noclobber）下创建且不覆盖预置文件/符号链接；父 shell 不修改 umask，用户命令继承原始 umask）。**只有准备成功**才输出 BEGIN、在子 shell `( eval <quoted command> )` 中执行命令、把 stderr 重定向到该临时文件并输出 `OUT_END:<rc>`、ERR_BEGIN、清理、DONE；**两种方式都失败时不执行任何用户命令**，只输出新的 `PREP_FAIL` 与 `DONE` 标记。客户端收到完整 PREP_FAIL 返回 `ErrJumpServerPrepare`（`protocol_error`、不可重试），`ExitCode=-1`、stdout/stderr 为空、诊断 `stage=session` 且 `error_message` 为固定安全文本（不含命令或原始输出）。wrapper 用随机 nonce 与 `printf` 格式串参数隐藏完整标记，避免 PTY 回显误触发。
- **命令输入边界**：`exec` 在建立连接前校验命令：拒绝除 `\n`（LF）外的 ASCII C0 控制字符（字节 `< 0x20`，包括 Tab 0x09、CR 0x0D、ETX 0x03、EOT 0x04、ESC 0x1B）和 DEL（0x7F），错误包装 `config_invalid` 并包含字节偏移与字符类别，不含命令明文；同时用固定长度 nonce 生成 wrapper，逐物理行检查长度，任一物理行超过保守上限 **3584 字节**即返回 `config_invalid`，提示拆分命令，不拨号、不执行。多行命令（LF）受支持，但每个物理行都必须在上限内；不声称支持 4KiB+ 单行命令或任意控制字符（实测 PTY canonical 输入在约 4096 字节附近失败，3584 留有保守余量）。
- 命令输出中的 CRLF 规范化为 LF；stdout/stderr 被分别提取，远程非零退出码（包括子 shell 内 `exit N` 捕获的退出码）同样写入 `ExitCode` 且 `err=nil`（沿用方案 B 退出码语义）。
- 命令在子 shell 中执行：`exit`/`exec`、变量/函数赋值、`cd`/PATH/重定向等只影响该子 shell，wrapper 仍会输出标记并捕获退出码；wrapper 在远端 shell 本身提前关闭（如资产/系统用户不匹配、登录会话失败）、读取输出失败或完成标记解析失败时失败。限制：目标资产的登录 shell 需为 POSIX sh（支持 `eval`、`mktemp`、`cat`、`rm`）；只适合非交互命令，交互式读取 stdin 可能超时失败；命令看到的是 TTY，输出可能包含终端换行/提示符影响；SFTP 路径和文件操作不适用；会话/连接提前中断时远程临时文件可能残留。
- 错误诊断：连接超时、会话总超时、keepalive、重试、主机密钥 TOFU（针对 JumpServer 网关）与普通服务器一致。若读取到 EOF 且缺少完成标记，或完成标记解析失败，返回 `ErrSessionClosed`（`protocol_error`、不可重试）；非 EOF 读取/传输错误用 `%w` 保留原错误分类（如网络断线）并附元数据。错误、`--verbose`/`--json` 诊断与 `audit.log` 的 `error_message` **只包含安全元数据**（例如 `bytes_read=N markers=begin:...,out_end:...,err_begin:...,done:...,prep_fail:...`），不包含原始 PTY 输出/命令输出；正常成功时的 stdout/stderr/退出码输出保持原行为。`audit.log` 仍为明文并记录 `exec` 命令；旧单资产 JumpServer 的 `asset`/`system_user`/`mode` 不写入审计，`server_host` 为网关 `host:port`；独立网关动态执行见 [`jumpserver`](#jumpserver) 的审计说明。

---

## upload

上传本地文件到远程服务器（SFTP）。

```bash
ssh-skill upload --server <id> --local <path> --remote <path> [flags]
```

**必需标志**：

| 标志 | 类型 | 说明 |
|------|------|------|
| `--server` | string | 目标服务器 ID |
| `--local` | string | 本地文件路径 |
| `--remote` | string | 远程目标路径 |

**可选标志**（`download` 相同）：

| 标志 | 类型 | 默认 | 范围 | 说明 |
|------|------|------|------|------|
| `--connect-timeout` | int（秒） | `30` | `>= 0` | 单次连接尝试的拨号 + 握手超时；`0` 回退默认 30s |
| `--timeout` | int（秒） | `0` | `>= 0` | 整个传输（含所有重试）的总超时；`0` 表示不额外设限（仅调用方取消与停滞检测生效） |
| `--verbose` | bool | `false` | — | 向 stderr 打印阶段耗时与重试次数 |
| `--json` | bool | `false` | — | 向 stdout 打印 JSON；同时关闭进度条 |

SFTP 包长（32768 字节）、单文件并发请求数（16）与停滞检测阈值（30s）是 `internal/ssh` 的固定默认值，**没有对外 flag**；包长 ≤ 32768 时使用受检的 `MaxPacket`。

**可靠性语义**：

- 失败自动重试整传，**最多 3 次尝试（初试 + 最多 2 次重试）**；重试间隔为固定 500ms，每次重连从 0 重传。错误信息带真实尝试序号，例如 `upload attempt 2/3: ...`。
- 上传是**原子替换**：先写远端同目录的固定临时路径 `<remote>.ssh-skill-tmp`，`Truncate` 修正并发写尾部空洞并做一次 `Stat` 大小校验后再 `PosixRename` 覆盖，服务端不支持 POSIX rename 时才回退到 `Rename`；rename 失败即报错，不删除远端原有目标文件，临时文件尽力清理。
- 永久错误不重试：本地文件不存在/是目录、权限拒绝、大小校验失败、服务端 SFTP 状态码表示的不支持或无效文件名等。
- 停滞超过内部 30s 阈值视为失败并中止本次尝试，不做无意义重试。
- 进度条只写 stderr；`--json` 时不渲染。
- **JumpServer 模式明确不支持文件传输**：`upload` / `download` 在本地预检和任何连接之前直接失败，返回 `file transfer is not supported for JumpServer connections`（`error_kind=config_invalid`），不拨号、不重试、不创建本地文件。

---

## download

从远程服务器下载文件（SFTP）。

```bash
ssh-skill download --server <id> --remote <path> --local <path> [flags]
```

**必需标志**：

| 标志 | 类型 | 说明 |
|------|------|------|
| `--server` | string | 目标服务器 ID |
| `--remote` | string | 远程文件路径 |
| `--local` | string | 本地目标路径 |

**可选标志**：与 `upload` 完全一致（见上表）。

**可靠性语义**：与 `upload` 相同的重试上限与 `attempt N/M` 错误前缀；下载先写本地临时文件，校验字节数与文件大小一致、`Sync` 落盘后再 `os.Rename` 覆盖目标，失败不会留下半截文件。

---

## test

测试与服务器的 SSH 连接。验证认证、加密、网络连通性和主机密钥固定状态。

```bash
ssh-skill test --server <id> [flags]
```

**必需标志**：

| 标志 | 类型 | 说明 |
|------|------|------|
| `--server` | string | 目标服务器 ID |

**可选标志**：

| 标志 | 类型 | 默认 | 范围 | 说明 |
|------|------|------|------|------|
| `--connect-timeout` | int（秒） | `30` | `>= 0` | 单次连接尝试的拨号 + 握手超时；`0` 回退默认 30s |
| `--timeout` | int（秒） | `0` | `>= 0` | 整个 `test` 操作的总超时；普通服务器 `0` 表示只有连接超时生效；JumpServer 模式下 `0` 仍对连接成功后的 shell probe 使用固定默认 30s 上限，`>0` 作为连接重试 + probe 的总预算 |
| `--verbose` | bool | `false` | — | 向 stderr 打印阶段耗时与重试次数 |
| `--json` | bool | `false` | — | 向 stdout 打印 JSON |

**输出**：

- 成功：`Connection to <id> (<user>@<host>:<port>) OK — <N>ms`
- 失败：`Connection to <id> (<user>@<host>:<port>) FAILED: <原因>`

JumpServer 条目在括号中包含模式与目标：`Connection to <id> (jumpserver <user>@<host>:<port> -> asset=<asset>, system_user=<system_user>) OK — <N>ms`（失败同理）。`--json` 时输出 `TestResult` 与 `diagnostics`，不再打印这两行文本；JumpServer 的 `TestResult` 额外包含可选的 `mode`（`jumpserver`）、`target_asset`、`target_system_user` 字段，普通服务器 JSON 输出不含这些字段。

`<host>:<port>` 由 `net.JoinHostPort` 生成，IPv6 字面量会自动加方括号，例如 `Connection to web (root@[::1]:22) OK — 12ms`。

`test` 与 `exec` 使用完全相同的认证、加密、重试与主机密钥校验路径。

**JumpServer 模式行为**：`test` 不能只验证 JumpServer 网关账号密码，会通过 `internal/ssh` 的专用 `TestJumpServer` 走同一 PTY marker/解析/准备失败路径，在目标资产 shell 中执行 POSIX 无操作探测命令 `:`；只有探测以退出码 `0` 完成才报告 `OK`，`Diagnostics` 与耗时来自该次探测（包含连接 + shell probe）。超时解耦语义：

- `--timeout > 0`：作为整个 `test`（连接重试 + shell probe）的总预算。
- `--timeout == 0`：用户总预算不设上限；连接成功后的 shell probe 使用固定默认上限（`DefaultTimeout`/30s，可由服务选项覆盖），避免无限等待。
- `--connect-timeout` 仍只控制每次连接尝试的 dial + handshake（`0` 回退 30s），连接重试沿用常规 `ConnectOptions`；不再用 `--connect-timeout` 替换整个 probe 总预算。
- probe 超时返回 `ErrCommandTimeout`（`error_kind=network_timeout`，与 `exec` 一致）；调用方取消为 `canceled`；探测命令非零退出（`:` 正常不会发生）返回明确的不可重试错误 `ErrJumpServerProbe`（`protocol_error`）；准备失败为 `ErrJumpServerPrepare`（`protocol_error`）。

> JumpServer 模式下命令在子 shell 中执行，`exit`/`exec`/变量/`cd`/PATH 变化只影响该子 shell，退出码会被捕获；wrapper 在远端 shell 本身提前关闭（如资产/系统用户不匹配、登录会话失败）、读取输出失败或完成标记解析失败时失败。普通服务器模式的 `test` 语义与文本/JSON 输出不变。旧单资产 JumpServer 的审计记录仍只有既有字段：`server_host` 是网关地址，不写入 `asset`/`system_user`/`mode`、密码或原始 PTY 输出；独立网关动态 `test` 的审计见 [`jumpserver`](#jumpserver)。非交互命令、POSIX sh、TTY 行为、控制字符/行长限制及临时文件残留限制见 `exec` 的 JumpServer 模式说明。

---

## 相关文档

- 总索引：[`index.md`](./index.md)
- [`getting-started.md`](./getting-started.md) — 首次安装和使用教程
- [`security.md`](./security.md) — 加密、凭证存储与主机密钥校验
- [`guides.md`](./guides.md) — 弱网排障与部署
