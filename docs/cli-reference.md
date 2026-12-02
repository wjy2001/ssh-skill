---
title: CLI 命令参考
description: ssh-skill 全部 CLI 子命令、参数和用法参考
doc_type: reference
last_updated: 2026-12-02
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
- `exec`、`upload`、`download`、`test` 会写入审计日志；`add`、`remove`、`list`、`vault init` 不写。
- 所有超时类 flag 在连接前校验，非法值直接报错退出，不会打开连接。

## 命令总览

| 命令 | 用途 | 需要 Vault |
|------|------|-----------|
| `vault init` | 初始化加密保险库 | — |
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

> 配置目录可通过 `SSH_SKILL_CONFIG_DIR` 环境变量覆盖，**不接受命令行 flag**（这是有意设计，避免每个命令都要重复解析 config-dir flag）。

**如需完全重置**（会丢失已有凭证与配置）：删除整个配置目录后重新初始化。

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
| `--port` | int | `22` | SSH 端口 |
| `--user` | string | `root` | SSH 登录用户名 |
| `--password` | string | — | 密码（auth-type=password 时必需，加密后存储） |
| `--key-path` | string | — | 私钥路径（auth-type=key 时必需，支持 `~` 展开） |

> 注：当前实现不暴露 `--key-passphrase`、`--bastion-id`、`--config-dir` 等 flag，也不读取 `SSH_AUTH_SOCK`（agent 认证只在连接阶段读取）。CLI 也没有 bastion 配置入口；vault 内的 `Bastion` 字段只能由测试或其他内部代码写入，当前没有受支持的用户命令可添加跳板机。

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

`--json` 的输出是一个对象：`{ "ok": bool, "error"?: string, "error_kind"?: string, "diagnostics"?: {...}, "result"?: {...} }`；此时 stderr 不输出非结构化文本，进度/耗时信息只出现在 `diagnostics` 里。

**退出码**（方案 B）：

| 进程退出码 | 含义 |
|-----------|------|
| `0` | 客户端成功完成 SSH 会话（**含**远程命令非零退出） |
| `1` | 客户端/配置/连接/会话建立失败（失败原因先打印到 stderr 再退出码 1） |

远程命令的退出码写入审计日志 `audit.log` 的 `exit_code` 字段，**不会**透传为进程退出码。不要依赖进程状态判断远程成功与否；也不要把 `255`/`-1` 当作本工具的进程退出码语义。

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
| `--timeout` | int（秒） | `0` | `>= 0` | 整个 `test` 操作的总超时；`0` 表示只有连接超时生效 |
| `--verbose` | bool | `false` | — | 向 stderr 打印阶段耗时与重试次数 |
| `--json` | bool | `false` | — | 向 stdout 打印 JSON |

**输出**：

- 成功：`Connection to <id> (<user>@<host>:<port>) OK — <N>ms`
- 失败：`Connection to <id> (<user>@<host>:<port>) FAILED: <原因>`

`<host>:<port>` 由 `net.JoinHostPort` 生成，IPv6 字面量会自动加方括号，例如 `Connection to web (root@[::1]:22) OK — 12ms`。`--json` 时输出 `TestResult` 与 `diagnostics`，不再打印这两行文本。

`test` 与 `exec` 使用完全相同的认证、加密、重试与主机密钥校验路径。

---

## 相关文档

- 总索引：[`index.md`](./index.md)
- [`getting-started.md`](./getting-started.md) — 首次安装和使用教程
- [`security.md`](./security.md) — 加密、凭证存储与主机密钥校验
- [`guides.md`](./guides.md) — 弱网排障与部署
