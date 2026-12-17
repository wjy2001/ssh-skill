---
title: 安全模型
description: ssh-skill 的安全设计、威胁模型、加密方案和审计机制
doc_type: explanation
last_updated: 2026-12-17
audience: [所有开发者, 安全审计者]
---

# 安全模型

本文档描述 `ssh-skill` 的安全设计：它防什么、不防什么，以及加密、主机密钥校验和审计的实现方式。

## 威胁模型

### 防御范围

`ssh-skill` 设计用于防御**被动凭证泄露**和**后续主机身份伪装**：

- 凭证出现在聊天历史、日志文件或环境变量中
- 配置文件被非授权用户读取
- AI agent 在执行时无意中暴露凭证
- 已连接过的主机在后续连接中被中间人冒充（主机密钥被固定后密钥变更立即拒绝）

### 不防御范围

以下场景超出设计范围：

- **首次连接时的主动 MITM**：采用 TOFU（trust on first use），第一次连接会自动信任并固定对方公钥。如果第一次连接就被劫持，错误的公钥会被固定下来。这是 TOFU 的固有窗口，需要带外核对指纹（例如与服务端管理员确认）来消除。
- **主动攻击**：攻击者通过 Bash 命令直接读取 vault key 文件（`~/.ssh-skill/.vault-key`）或改写 `known_hosts` 文件
- **内存转储**：运行中的进程内存被 dump
- **内核级攻击**：rootkit、内核模块
- **物理访问**：攻击者拥有机器的物理访问权

> 如果你需要更强的主动防御，应在操作系统层面加固（SELinux、文件完整性监控、外部主机密钥钉扎），而非依赖应用层加密。当前版本聚焦"被动凭证泄露""AI 幻觉连接未授权服务器"和"已固定主机的密钥变更"三类威胁。

## Vault 加密存储

### 存储结构

```
~/.ssh-skill/
├── .vault-key                    # 32 字节随机 AES-256 密钥
├── servers.json.age              # 加密的服务器配置（AES-256-GCM）
├── servers.json.age.known_hosts  # TOFU 固定的主机公钥（明文）
└── audit.log                     # JSONL 审计日志（明文）
```

- 创建目录时请求 `0700`，创建密钥、vault、`known_hosts` 和审计文件时请求 `0600`；已有文件和目录的权限不会重新设置，Unix 权限也受 umask 影响。
- 配置文件格式：JSON → AES-256-GCM 加密 → 二进制（`.age` 后缀仅命名约定）。
- 加密范围仅覆盖 vault（`servers.json.age`）中的字段。`ssh-skill` 不加密、不复制私钥文件本身；`AuthConfig.PrivateKeyPath` 作为路径字符串放在加密 vault 内（随 vault 整体加密，解密后为明文路径）。`agent` 认证只保存选择，不保存密码。同机同用户可读取 `.vault-key` 与 `servers.json.age` 的人即可解密 vault 内全部内容。
- Windows 上 `0600` 不是 ACL 语义：新建文件的访问控制依赖目录的继承 ACL，已有文件的访问控制取决于其 ACL。请自行确保配置目录和文件仅允许可信用户访问。

### 写入与发布

- `servers.json.age` 使用 `os.WriteFile` 直接截断并覆盖；写入中断、磁盘空间不足或其他写入失败可能损坏原有 vault，不保证原子性或崩溃恢复。修改已有配置前应备份 vault 和对应密钥；两者合在一起可以解密凭证，须放在仓库外受限的位置，不上传、不放入聊天。Unix 上限制备份目录为 0700、文件为 0600；Windows 上检查 ACL，仅允许可信用户访问。
- 首次生成 `.vault-key` 先检查文件是否存在再写入，没有多进程互斥；并发首次初始化可能生成不同密钥或覆盖密钥，导致已有数据无法解密。首次 key 创建不只发生在 `vault init`，其他加载配置的命令也可能触发；使用者须串行化首次使用，以及同一 vault 的读取和修改，避免读取不完整数据或丢失更新。
- 不对 ACL、扩展属性、flags、压缩、链接等特殊元数据做额外检查、保护或保证；操作结果由操作系统和文件系统决定。现有文件可写时，更新不要求通过临时文件替换。
- 密钥和 vault 的数据格式与旧版一致；持有匹配密钥时可读取旧密文并继续修改，无需迁移。密钥缺失时无法解密旧数据，应优先恢复匹配的备份。
- **共享配置目录必须同步升级二进制/skill**：不认识 `jumpserver` / `jumpservers` 字段的旧版二进制读取 vault 后，若执行会保存 vault 的命令（`add`、`remove`、`vault init`、`jumpserver add`、`jumpserver remove` 等），会按旧结构重新加密写回，**静默丢失**已有的 JumpServer 字段（旧单资产 `jumpserver` 与独立网关 `jumpservers`，以及旧版不认识的任何新字段）。修改配置前先备份匹配的 `.vault-key` 与 `servers.json.age`；共享同一配置目录的所有 `ssh-skill` 二进制与 skill 应一起升级。旧版二进制的只读命令（如 `list`）、以及不触发保存的失败命令不会写回 vault，但无法替代升级。当前不提供 vault 版本迁移/转换代码。

这些是基于当前源码的行为说明，并非跨文件系统保证；特殊元数据和中断恢复未作全面实测。SFTP 传输的临时文件替换机制不适用于 vault。

### 加密方案

```
随机 32 字节 vault key（.vault-key，CSPRNG）
        │
        ▼  每次 Encrypt：Argon2id(vault key, 随机 salt)
派生密钥 ──► AES-256-GCM
        ├── Nonce：每次加密随机生成（12 字节），前置到密文
        ├── 认证标签：16 字节 GCM 认证标签
        └── Salt：每次加密随机，与密文一起存储
```

**要点**：
- Argon2id 作用在**随机 32 字节 vault key** 上，**不是**用户登录口令的 KDF。
- 审计日志与 `known_hosts` 为明文，**不**经 Argon2id / AES 加密。
- 参数：`time=3, memory=64MB, threads=4`（对应 `vault.go` 中 `argonTime=3, argonMemory=64*1024, argonThreads=4`）。

**密钥生命周期**：
1. 首次 `vault init`：`crypto/rand` 生成 32 字节密钥 → 写入 `.vault-key`
2. 每次加密 `servers.json.age`：读取 vault key → Argon2id(key, 随机 salt) 派生 → AES-256-GCM
3. 每次解密：从密文取 salt → 同样派生 → AES-256-GCM 解密
4. 没有密钥轮换机制（按需可手动删除 `.vault-key` 和 `servers.json.age` 重建）

## 目标校验

普通服务器与旧单资产 JumpServer 的核心安全机制之一：**AI agent 只能连接预配置的服务器**；独立 JumpServer 网关使用下述实时 KoKo/API 授权与唯一匹配，不把动态目标写入 Vault。

### 校验流程

```
AI agent 发起: ssh-skill exec --server X --command "rm -rf /"
                    │
                    ▼
           查找 X 是否在 servers.json.age 中
                    │
          ┌─────────┴─────────┐
          ▼                   ▼
       找到了                未找到
          │                   │
          ▼                   ▼
     解密凭证 → SSH 连接   拒绝执行（无审计条目）
```

**为什么重要**：防止 AI 幻觉出新主机名并发起连接，也防止 prompt injection 试图让 agent 连接未授权服务器。

### 独立 JumpServer 网关的动态目标

普通 `--server` 命令与旧单资产 JumpServer 仍只能使用 Vault 中的预配置条目。独立网关模式使用新的授权边界：

- `jumpserver add` 只把网关登录信息（以及可选同主机受信 HTTPS `--api-url`，仅在该子命令指定）加密存入 Vault（`jumpservers` 字段），不保存资产、账号或目标绑定；`--from-server <旧单资产 ID>` 复制旧记录的 KoKo 地址/端口、登录用户与加密密码字段，旧记录保留且不自动同步。
- `jumpserver assets` 以配置的 JumpServer 登录账号经普通 SSH 用户名登录 KoKo 做只读菜单查询，自动翻页完整解析，只返回资产 `name`/`ip`；`--search` 按名称或 IP 子串过滤且不区分大小写；不选择资产、不触发自动登录、不写磁盘或 Vault。
- `jumpserver test` / `jumpserver exec` 每次调用实时查询 KoKo 资产，要求 `--asset` 与唯一资产完整名称或 IP 匹配后，再按解析出的 IP 和显式 `--user` 系统账号执行；账号权限由 KoKo 核验。无匹配或歧义直接失败，不猜测、不切换路径、不自动连接其他资产。未配置 `--api-url` 不影响 `assets`/`test`/`exec`。用户已明确指定目标资产和系统账号时直接使用，无需反复确认；目标或权限身份不清时先询问，不探测性试登。
- `jumpserver accounts` 只在网关通过 `jumpserver add` 配置了同主机受信 HTTPS `--api-url` 时调用 JumpServer v2.28 当前用户授权接口；支持完整名称、IP 或 UUID 指定资产，仅返回 `protocol=ssh` 且权限动作含 `connect` 或 `all` 的账号（仅投影 ID/名称/用户名/协议），不返回密码等原始字段；不支持 MFA，也不会通过选择资产触发自动登录。
- 不同 JumpServer 登录身份可能拥有不同资产权限。

### JumpServer 网关模式的凭据与主机密钥

- **vault 内容**：`JumpServer` 模式下 `--host`/`--port`/`--user`/`--auth-*` 是 JumpServer 网关（KoKo）地址和 JumpServer 登录凭据；vault 加密保存的是 JumpServer 登录密码/私钥路径或 agent 选择，**不保存也不接触目标资产密码**（目标认证由 JumpServer 管理）。`--jumpserver-asset` 与 `--jumpserver-system-user` 作为配置数据存入 vault（加密文件内），会出现在 SSH 登录用户名 `loginUser@systemUser@asset` 中，不属于密码凭据。加密只覆盖 vault 字段；私钥文件本身不被加密或拷贝，私钥路径在加密 vault 内以明文字符串保存（文件整体加密）；agent 不保存密码。
- **独立网关凭据与动态目标**：`jumpserver add` 仅保存 KoKo 地址/端口、JumpServer 登录账号/加密密码及可选同主机受信 HTTPS `--api-url`（存放在 `jumpservers`；`--api-url` 只在 `add` 指定），不保存资产或账号列表；`--from-server` 只复制旧单资产记录的 KoKo 地址/端口、登录用户与加密密码字段，不修改/同步旧记录。`jumpserver assets` 的只读结果和 `jumpserver accounts` 的授权查询结果均不落盘；`accounts` 仅返回授权 SSH 账号的 `id`/`name`/`username`/`protocol` 投影，不返回原始 API 字段。
- **本地密码直连边界**：当前 JumpServer 认证仅使用 `ssh.Password`。如果该 JumpServer 账号依赖 SSO、强制 MFA/登录确认（`keyboard-interactive`）或网关禁用了密码认证，本地保存密码后直连仍可能失败；当前未实现 `keyboard-interactive`/MFA 交互。浏览器 connection token 验证只证明 KoKo PTY 链路可用，不等于密码直连已现场验证；遇到失败不要猜测原因，要求用户在私密环境自行验证。
- **主机密钥 TOFU**：固定的是 JumpServer 网关（KoKo）的主机密钥（与直连/跳板机共用同一 `<vault>.known_hosts`）；旧单资产与独立网关均固定网关主机密钥，目标资产不做本地 host key 校验。
- **命令校验**：`exec` 在拨号前校验命令，拒绝除 `\n`（LF）外所有 ASCII C0 控制字符（含 Tab、CR、ETX、EOT、ESC 等）和 DEL（0x7F），并逐物理行检查生成的 wrapper 长度（保守上限 3584 字节），超限或非法控制字符返回 `config_invalid`，不建立连接、不执行命令；错误只包含字节偏移/字符类别，不含命令明文。多行命令（LF）受支持，但每个物理行都受上限约束；不支持 4KiB+ 单行命令或任意控制字符。
- **PTY stderr 临时文件与准备失败**：JumpServer PTY 会把命令 stdout/stderr 合并在同一终端流中；wrapper 仅在创建临时文件路径的命令替换子 shell 中执行 `umask 077`（正常 `mktemp /tmp/ssh-skill.XXXXXX` 创建 `0600` 文件；失败回退 `/tmp/ssh-skill-$$.err`，在子 shell 的 `umask 077` + `set -C`（noclobber）下创建 `0600` 文件，不覆盖预置文件/符号链接），父 shell 不修改 umask，用户命令继承原始 umask。**两种方式都失败时 wrapper 不执行任何用户命令**，只输出 `PREP_FAIL` 与 `DONE` 标记；客户端返回 `ErrJumpServerPrepare`（`protocol_error`、不可重试），`ExitCode=-1`、stdout/stderr 为空、诊断 `stage=session` 且 `error_message` 为固定安全文本。命令结束后尝试 `cat` 并 `rm -f`（路径为空时跳过，不会对 `/dev/null` 执行删除）；该文件位于目标资产临时目录，只应包含当前命令的错误输出，但会话/连接提前中断时仍可能残留，需按目标机临时目录清理策略处理。命令在子 shell 中执行，wrapper 用 `crypto/rand` 随机 nonce 标记分离输出，避免命令输出偶然命中标记。
- **错误信息只含安全元数据**：读取到 EOF 但缺少完成标记或完成标记解析失败时返回 `ErrSessionClosed`（`protocol_error`，不可重试）；非 EOF 读取/传输错误保留原错误分类并附元数据。错误、诊断、`--verbose`/`--json` 输出与 `audit.log` 的 `error_message` 只包含安全元数据（例如 `bytes_read=N markers=begin:...,out_end:...,err_begin:...,done:...,prep_fail:...`），**不包含原始 PTY 输出或命令输出/回显**；正常成功时的 stdout/stderr/退出码输出不变。`audit.log` 仍为明文并记录 `exec` 命令本身；旧单资产 JumpServer 的 `asset`/`system_user`/`mode` 不写入审计，`server_host` 记录网关地址；独立网关动态执行使用哈希 `server_id`、`command=[redacted]` 且不记录明文资产/系统用户；动态目标执行失败的错误/诊断只返回安全分类与元数据，不暴露资产/系统用户或原始 PTY 输出，见下文「审计日志」。
- **传输限制**：JumpServer 模式明确不支持 SFTP `upload`/`download`，服务层在本地预检和拨号前返回 `config_invalid`，不会尝试连接网关。

## 主机密钥校验

### TOFU 策略

主机密钥校验由 `internal/ssh` 的连接路径统一执行，**直连、跳板机与 JumpServer 网关均生效**：

1. **首次连接**：目标主机（以及跳板机、JumpServer 网关）的公钥不在固定文件中 → 自动信任，并把 `knownhosts.Line` 追加到 `<config>/servers.json.age.known_hosts`。
2. **后续连接**：命中已固定公钥 → 正常建立连接。
3. **密钥变更或被 revoke**：立即拒绝，返回 `host_key_mismatch`。该错误被分类为不可重试，`--verbose`/`--json` 会显示 `error_kind=host_key_mismatch`，审计记录同样带该 `error_kind`。

具体落点与实现：

| 项 | 值 |
|----|----|
| 固定文件路径 | `<vault 文件路径>.known_hosts`，默认 `~/.ssh-skill/servers.json.age.known_hosts` |
| 文件权限 | 创建文件时请求 `0600`、创建父目录时请求 `0700`；已有权限不重设，Windows 依赖 ACL |
| 直连 | 目标主机公钥写入固定文件 |
| 跳板机 | 跳板机使用同一 host key 回调与同一文件，跳板机条目独立固定 |
| JumpServer 网关 | 固定 JumpServer 网关（KoKo）的主机公钥，同一文件独立留条目 |
| 并发首次连接 | 无进程锁；每次握手前重新读取固定文件再追加，并发首次连接可能写出重复条目（幂等，不影响校验） |
| 显式关闭 | 只有 `ServerConfig.KnownHostsPath` 为空时才退化为 `ssh.InsecureIgnoreHostKey()`（仅离线/嵌入式场景，默认 CLI 路径总会派生该路径） |

`KnownHostsPath` 是进程内字段，标注 `json:"-"`，**不会写进 vault**；每次命令由 CLI 依据 vault 路径重新派生，因此移动或重命名 vault 文件会得到一份新的固定文件（等同于重新 TOFU）。

### 服务端重建/换密钥后的处理

服务端重装或轮换主机密钥后，连接会以 `host_key_mismatch` 失败——这是预期行为，不是 bug。确认变更合理后，删除 `known_hosts` 中对应条目（或整个文件）再连接一次即可重新固定。**删除前请先带外核对新指纹**，否则等于放弃 MITM 防护。操作步骤见 [`guides.md#服务端重建密钥后重新固定主机`](./guides.md#服务端重建密钥后重新固定主机)。

## 审计日志

**`exec`、`upload`、`download`、`test`（含独立网关的 `jumpserver test` / `jumpserver exec`）都会写入审计日志**；`add` / `remove` / `list` / `vault init` / `jumpserver add` / `jumpserver list` / `jumpserver remove` / `jumpserver assets` / `jumpserver accounts` 不写。

审计目录在子命令初始化（`audit.NewLogger`）时创建；`audit.log` 文件本身在**首次写入审计记录**时创建。`exec` / `upload` / `download` / `test` 会为实际发起的操作尽力追加一条记录（写入失败只在 stderr 告警，不改变命令退出码）；`--server` 指向未知 ID 这类在解析服务器阶段就失败的请求不会产生审计条目。

### 日志条目结构

```json
{
  "timestamp": "2026-11-20T15:30:00Z",
  "action": "exec",
  "server_id": "my-server",
  "server_host": "10.0.0.1:22",
  "command": "uptime",
  "exit_code": 0,
  "stdout_len": 41,
  "stderr_len": 0,
  "duration_ms": 1234
}
```

成功记录的 `error_kind` / `error_message` / `retry_count` 标注了 `omitempty`，因此零值不会出现在 JSONL 行里；失败记录才带这些字段。

独立网关的动态 `jumpserver test` / `jumpserver exec` 在目标解析成功并进入执行后写审计（发现/解析失败不写），继续使用 `action` 值 `test` / `exec`，`server_id` 为 `jumpserver:<gatewayID>:<hex(SHA256(canonicalIP + "\x00" + systemUser)[:12])>`（canonicalIP 为 `net.IP.String()` 形式），`jumpserver exec` 的 `command` 固定为 `[redacted]`，不记录明文资产名/IP 或系统用户；`server_host` 记录网关 `host:port`。旧 `--server`/旧单资产入口保持原样：`server_id` 为服务器 ID，`exec` 的 `command` 仍记录明文命令（旧单资产 JumpServer 仍不写 asset/system_user/mode）。

字段对应 `go/internal/types/types.go` 中的 `AuditEntry`：

| 字段 | 说明 |
|------|------|
| `action` | `exec` / `upload` / `download` / `test` |
| `command` | 仅 `exec` 记录 |
| `path` | 仅 `upload` / `download` 记录（远端路径） |
| `exit_code` | `exec` 为远程退出码；`test` 成功 0、失败 -1 |
| `stdout_len` / `stderr_len` | `exec` 输出长度，**不记录内容**，避免日志膨胀 |
| `duration_ms` | 操作总耗时 |
| `error_kind` | 失败分类（`network_timeout`、`auth_failed`、`host_key_mismatch`、`config_invalid` 等） |
| `error_message` | 失败原因文本 |
| `retry_count` | 已执行的重试次数（`0` 表示初试即成功或未重试） |

**特性**：
- 追加写入，不覆盖历史记录
- 明文存储（审计日志不加密，便于 `grep` 和外部工具消费）
- 并发安全（多个 `ssh-skill` 进程可同时写入；进程内由互斥锁串行化）
- 日志文件无自动轮换或大小限制（可通过外部 logrotate 管理）

## 凭证处理规则

| 场景 | 行为 |
|------|------|
| `ssh-skill add --password <pwd>` | 旧用法兼容：密码经 vault 加密后存入 `servers.json.age`。`--password` 出现在 **argv** 上，**会**进入 shell 历史与进程列表（`ps`）；工具不阻止该泄露，建议改用 `--password-stdin` 或终端无回显提示（或选择 key/agent 认证） |
| `ssh-skill add --password-stdin` | 从 stdin 读取一行（去掉末尾 `\n`/`\r\n`，空值报错）；与 `--password` 同时给出报错，且只能用于 `--auth-type password`。非终端不输出提示、不回显；若 stdin 是终端则用 `x/term` 无回显读取（提示写 stderr）。自动化示例：受保护文件重定向 `ssh-skill add ... --password-stdin < /path/to/protected-secret` 或 secret manager 管道 `secretexport | ssh-skill add ... --password-stdin`；不要把密码放进命令行参数或日志/聊天 |
| `ssh-skill add --auth-type password`（未给 `--password`/`--password-stdin`） | 若 stdin 是终端，提示并无回显读取；若 stdin 不是终端，保持旧错误 `--password is required for auth-type=password`。旧 `--password <secret>` 用法不变 |
| JumpServer 模式凭据 | vault 保存的是 JumpServer **登录**密码/key/agent，不是目标资产密码；加密范围仅 vault 字段，私钥文件本身不被加密/拷贝，私钥路径在加密 vault 内以明文存储（文件整体加密）；agent 不保存密码。同用户可读 `.vault-key` + vault 者可解密。当前仅用 `ssh.Password`，依赖 SSO/MFA（`keyboard-interactive`）或禁用密码认证的账号本地直连可能失败；`--jumpserver-asset` 与 `--jumpserver-system-user` 为配置数据 |
| 独立 JumpServer 网关凭据 | `jumpserver add` 将登录密码加密存入 Vault（`--password-stdin` 或终端无回显；非终端必须 stdin），只保存网关登录信息与可选同主机受信 HTTPS `--api-url`，不保存资产/账号；`--from-server` 复制旧单资产 JumpServer 记录的 KoKo 地址/端口、登录用户与加密密码字段，旧记录保留且不自动同步 |
| `ssh-skill list` | 列：`ID`、`HOST`（`host:port`）、`NAME`、`AUTH` — **不显示密码**；存在 JumpServer 条目时额外显示 `MODE`、`TARGET` 列（`ssh`/`-` 或 `jumpserver`/`asset=... system_user=...`）；独立网关不在普通 `list` 中，`jumpserver list` 只显示本地网关摘要且不显示受保护凭据 |
| 环境变量 | **不**从环境变量读取密码（防止 `.env` 文件或 CI 变量泄露） |
| `SSH_AUTH_SOCK` | 仅在 `exec` / `test` / `upload` / `download` 的连接阶段、且认证方式为 `agent` 时读取；`add` 不读取 |
| 进程内存 | 解密后明文在进程生命周期内存在于内存；**无**显式内存清零（scrub）；`--password-stdin`/无回显读取的临时 byte slice 会尽量清零，但字符串副本与 `--password` argv 无法保证立即释放；进程退出后由 OS 回收，**不**保证「立即释放」 |

## 安全检查清单

- [ ] Unix 上检查配置目录权限为 0700、密钥、vault、`known_hosts` 与审计日志权限为 0600；Windows 上检查目录和各文件的 ACL，仅允许可信用户访问
- [ ] 首次连接后核对 `servers.json.age.known_hosts` 中的指纹
- [ ] 不在版本控制中提交 `.vault-key`、`servers.json.age` 或 `known_hosts`
- [ ] 定期检查 `audit.log` 中是否有异常命令，以及 `error_kind=host_key_mismatch` 记录
- [ ] 定期安全备份配套的 `.vault-key` 和 `servers.json.age`（密钥丢失后无法解密，vault 损坏也需要恢复备份）；共享配置目录的旧版二进制/skill 须同步升级，避免写回时静默丢失 `jumpserver`/`jumpservers` 字段
- [ ] 添加密码时优先使用 `--password-stdin` 或终端无回显提示，避免 `--password` 进入 argv/历史/`ps`；自动化不要把密码写进命令行或日志

## 相关文档

- [`cli-reference.md`](./cli-reference.md) — 命令参数参考
- [`guides.md`](./guides.md) — 弱网排障、主机密钥变更处理
- [`getting-started.md`](./getting-started.md) — 首次初始化 vault
- 总索引：[`index.md`](./index.md)
