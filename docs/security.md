---
title: 安全模型
description: ssh-skill 的安全设计、威胁模型、加密方案和审计机制
doc_type: explanation
last_updated: 2026-12-02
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
- Windows 上 `0600` 不是 ACL 语义：新建文件的访问控制依赖目录的继承 ACL，已有文件的访问控制取决于其 ACL。请自行确保配置目录和文件仅允许可信用户访问。

### 写入与发布

- `servers.json.age` 使用 `os.WriteFile` 直接截断并覆盖；写入中断、磁盘空间不足或其他写入失败可能损坏原有 vault，不保证原子性或崩溃恢复。修改已有配置前应备份 vault 和对应密钥；两者合在一起可以解密凭证，须放在仓库外受限的位置，不上传、不放入聊天。Unix 上限制备份目录为 0700、文件为 0600；Windows 上检查 ACL，仅允许可信用户访问。
- 首次生成 `.vault-key` 先检查文件是否存在再写入，没有多进程互斥；并发首次初始化可能生成不同密钥或覆盖密钥，导致已有数据无法解密。首次 key 创建不只发生在 `vault init`，其他加载配置的命令也可能触发；使用者须串行化首次使用，以及同一 vault 的读取和修改，避免读取不完整数据或丢失更新。
- 不对 ACL、扩展属性、flags、压缩、链接等特殊元数据做额外检查、保护或保证；操作结果由操作系统和文件系统决定。现有文件可写时，更新不要求通过临时文件替换。
- 密钥和 vault 的数据格式与旧版一致；持有匹配密钥时可读取旧密文并继续修改，无需迁移。密钥缺失时无法解密旧数据，应优先恢复匹配的备份。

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

`ssh-skill` 的核心安全机制之一：**AI agent 只能连接预配置的服务器**。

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

## 主机密钥校验

### TOFU 策略

主机密钥校验由 `internal/ssh` 的连接路径统一执行，**直连与跳板机均生效**：

1. **首次连接**：目标主机（以及跳板机）的公钥不在固定文件中 → 自动信任，并把 `knownhosts.Line` 追加到 `<config>/servers.json.age.known_hosts`。
2. **后续连接**：命中已固定公钥 → 正常建立连接。
3. **密钥变更或被 revoke**：立即拒绝，返回 `host_key_mismatch`。该错误被分类为不可重试，`--verbose`/`--json` 会显示 `error_kind=host_key_mismatch`，审计记录同样带该 `error_kind`。

具体落点与实现：

| 项 | 值 |
|----|----|
| 固定文件路径 | `<vault 文件路径>.known_hosts`，默认 `~/.ssh-skill/servers.json.age.known_hosts` |
| 文件权限 | 创建文件时请求 `0600`、创建父目录时请求 `0700`；已有权限不重设，Windows 依赖 ACL |
| 直连 | 目标主机公钥写入固定文件 |
| 跳板机 | 跳板机使用同一 host key 回调与同一文件，跳板机条目独立固定 |
| 并发首次连接 | 无进程锁；每次握手前重新读取固定文件再追加，并发首次连接可能写出重复条目（幂等，不影响校验） |
| 显式关闭 | 只有 `ServerConfig.KnownHostsPath` 为空时才退化为 `ssh.InsecureIgnoreHostKey()`（仅离线/嵌入式场景，默认 CLI 路径总会派生该路径） |

`KnownHostsPath` 是进程内字段，标注 `json:"-"`，**不会写进 vault**；每次命令由 CLI 依据 vault 路径重新派生，因此移动或重命名 vault 文件会得到一份新的固定文件（等同于重新 TOFU）。

### 服务端重建/换密钥后的处理

服务端重装或轮换主机密钥后，连接会以 `host_key_mismatch` 失败——这是预期行为，不是 bug。确认变更合理后，删除 `known_hosts` 中对应条目（或整个文件）再连接一次即可重新固定。**删除前请先带外核对新指纹**，否则等于放弃 MITM 防护。操作步骤见 [`guides.md#服务端重建密钥后重新固定主机`](./guides.md#服务端重建密钥后重新固定主机)。

## 审计日志

**`exec`、`upload`、`download`、`test` 都会写入审计日志**；`add` / `remove` / `list` / `vault init` 不写。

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
| `ssh-skill add --password <pwd>` | 密码经 vault 加密后存入 `servers.json.age`。`--password` 出现在 **argv** 上，**会**进入 shell 历史与进程列表（`ps`）；工具不阻止该泄露，由用户自行选择密钥认证或 agent 认证 |
| `ssh-skill list` | 列：`ID`、`HOST`（`host:port`）、`NAME`、`AUTH` — **不显示密码** |
| 环境变量 | **不**从环境变量读取密码（防止 `.env` 文件或 CI 变量泄露） |
| `SSH_AUTH_SOCK` | 仅在 `exec` / `test` / `upload` / `download` 的连接阶段、且认证方式为 `agent` 时读取；`add` 不读取 |
| 进程内存 | 解密后明文在进程生命周期内存在于内存；**无**显式内存清零（scrub）；进程退出后由 OS 回收，**不**保证「立即释放」 |

## 安全检查清单

- [ ] Unix 上检查配置目录权限为 0700、密钥、vault、`known_hosts` 与审计日志权限为 0600；Windows 上检查目录和各文件的 ACL，仅允许可信用户访问
- [ ] 首次连接后核对 `servers.json.age.known_hosts` 中的指纹
- [ ] 不在版本控制中提交 `.vault-key`、`servers.json.age` 或 `known_hosts`
- [ ] 定期检查 `audit.log` 中是否有异常命令，以及 `error_kind=host_key_mismatch` 记录
- [ ] 定期安全备份配套的 `.vault-key` 和 `servers.json.age`（密钥丢失后无法解密，vault 损坏也需要恢复备份）

## 相关文档

- [`cli-reference.md`](./cli-reference.md) — 命令参数参考
- [`guides.md`](./guides.md) — 弱网排障、主机密钥变更处理
- [`getting-started.md`](./getting-started.md) — 首次初始化 vault
- 总索引：[`index.md`](./index.md)
