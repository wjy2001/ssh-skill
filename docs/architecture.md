---
title: 项目架构
description: ssh-skill 的分层架构、内部包结构和数据流
doc_type: explanation
last_updated: 2026-12-02
audience: [维护者, 贡献者, AI Agent]
---

# 项目架构

本文档描述 `ssh-skill` 的分层架构、内部包职责和数据流。

## 分层结构

文档层名统一为：**UI → CLI → Service → Config → Types**（与包映射见下；不再单独强调 Repo 层）。

```
UI 层：Claude Code（AI agent）—— Bash / skill 调用 ssh-skill CLI
    │
CLI 层（Runtime）：ssh-skill 单一二进制（子命令路由）
    │  命令：list / add / remove / exec / upload / download / test / vault
    ▼
Service 层：
    ├── SSH 连接管理（connect / exec / upload / download / keepalive / known_hosts）— internal/ssh
    ├── 凭证加密/解密（AES-256-GCM + Argon2id）— internal/vault
    └── 审计日志（JSONL 格式）— internal/audit
    │
Config 层：
    └── SSH_SKILL_CONFIG_DIR 环境变量解析，默认 ~/.ssh-skill/ — internal/config
    │
Types 层：
    └── 共享类型与 Schema — internal/types（只依赖标准库）
```

### 包与层映射

| 层 | 包 | 说明 |
|----|-----|------|
| CLI / Runtime | `internal/cli` | 子命令、flag 注册与校验、路径装配、输出渲染、调用 service |
| Service | `internal/ssh`, `internal/vault`, `internal/audit` | 业务能力；路径、密钥、领域对象由调用方传入 |
| Config | `internal/config` | 配置目录与文件路径解析 |
| Types | `internal/types` | 共享类型；**只 import 标准库 `time`** |

### Types 层清单

`internal/types` 同时充当 CLI 与 Service 之间的契约层，暴露以下结构（`go/internal/types/types.go`）：

| 类型 | 用途 |
|------|------|
| `ServerConfig` | vault 中的服务器实体：`ID`、`Name`、`Host`、`Port`、`User`、`Auth`、可选 `Bastion`、`Tags` |
| `BastionConfig` | 跳板机配置：独立 `Host`/`Port`/`User`/`Auth` |
| `AuthConfig` / `AuthMethod` | 认证方式（`password`/`key`/`agent`）与对应凭证字段 |
| `Vault` | 加密容器：`Version` + `Servers` |
| `ExecResult` | 命令结果：stdout/stderr、远程 `ExitCode`、`DurationMs`、`Diagnostics` |
| `FileTransferResult` | 传输结果：`Path`、`SizeBytes`、`DurationMs`、`Diagnostics` |
| `TestResult` | 连接测试结果：`OK`、`DurationMs`、`Diagnostics` |
| `ProgressCallback` | 传输进度回调 `func(transferred, total int64, elapsed time.Duration)` |
| `AuditEntry` | 单条审计记录（JSONL 一行） |
| `ErrorKind` | 失败分类：`network_timeout`、`network_disconnected`、`auth_failed`、`host_key_mismatch`、`config_invalid`、`protocol_error`、`canceled`、`unknown` |
| `StageTimings` | 分阶段耗时：`DialMs`、`KexMs`、`AuthMs`、`SessionMs`、`TotalMs` |
| `DiagnosticInfo` | 结构化诊断：`Stage`、`ErrorKind`、`ErrorMessage`、`RetryCount`、`Timings` |

两点约定：

- `types` 是叶节点，**只依赖标准库**，不 import 本仓库其他包，也不 import `golang.org/x/crypto`。
- `ServerConfig.KnownHostsPath` 标注为 `json:"-"`，**不会序列化进 vault**；它由 CLI 依据 vault 文件路径派生（`<vault 路径>.known_hosts`），只在进程内传递给 `internal/ssh`。

弱网相关的三个调参结构属于 Service 而不是 Types：`ssh.KeepAliveConfig`（`Interval`/`Timeout`/`MaxFailures`）、`ssh.RetryConfig`（`MaxAttempts`/`BaseDelay`/`MaxDelay`）、`ssh.SFTPConfig`（`PacketSize`/`MaxConcurrent`/`StallTimeout`），均定义在 `internal/ssh`。

## 依赖规则

采用 **Option A（config 为 Runtime 横切）**：

- **CLI 可直接 import `config`**，用于解析 `SSH_SKILL_CONFIG_DIR` 与 vault/audit 路径（横切初始化）。
- **Service 包（`ssh` / `vault` / `audit`）以路径或参数接收依赖**，不 import `config`。
- **“禁止跨层”** 在本项目中的含义是：CLI **不得** 直接 import `golang.org/x/crypto/ssh` 等底层库；应通过 `internal/ssh` 使用。CLI **可以** 使用 `internal/ssh`、`internal/vault`、`internal/audit`、`internal/config`、`internal/types`。
- 共享类型只能存放在 Types 层。
- 实践中的包依赖链：

```text
cli → {ssh, vault, audit, config, types}
ssh / vault / audit → types   （不 import config）
config → （仅标准库 / 环境）
types → （仅标准库 time）
```

## 目录结构

```
ssh-skill/
├── go/                           # Go 模块
│   ├── go.mod                    # 模块定义（module ssh-skill）
│   ├── go.sum                    # 依赖校验锁文件
│   ├── cmd/ssh-skill/
│   │   └── main.go               # 单一入口；出错时先打印错误到 stderr 再 os.Exit(1)
│   └── internal/
│       ├── types/
│       │   └── types.go          # 共享类型定义（只依赖标准库）
│       ├── config/
│       │   └── config.go         # 配置路径解析
│       ├── vault/
│       │   ├── vault.go          # AES-256-GCM 加解密
│       │   ├── keygen.go         # EnsureKey / 随机密钥
│       │   └── storage.go        # vault 加密保存和读取
│       ├── ssh/
│       │   ├── client.go         # 连接、认证、跳板机、TOFU known_hosts、重试与诊断
│       │   ├── errors.go         # 哨兵错误 + ClassifyError/IsRetryable 分类器
│       │   ├── exec.go           # 远程命令执行（含分阶段耗时与超时中止）
│       │   ├── keepalive.go      # keepalive 看门狗（15s 探测）
│       │   ├── sftp.go           # SFTP 客户端 + 原子替换上传/下载 + 大小校验
│       │   └── transfer.go       # 传输入口（重试、停滞看门狗、诊断聚合）
│       ├── audit/
│       │   └── audit.go          # JSONL 审计日志写入
│       └── cli/
│           ├── root.go           # 根命令定义、Load/Save、审计 best-effort 写入
│           ├── add.go            # add 子命令
│           ├── remove.go         # remove 子命令
│           ├── list.go           # list 子命令
│           ├── exec.go           # exec 子命令（解密后 cfg 直传 ssh.Exec；写 audit）
│           ├── upload.go         # upload 子命令（写 audit）
│           ├── download.go       # download 子命令（写 audit）
│           ├── test.go           # test 子命令（写 audit）
│           ├── vault.go          # vault 子命令组
│           ├── helpers.go        # resolveServer、--verbose/--json 输出与传输 flag 绑定
│           └── progress.go       # 传输进度条渲染
├── .claude/skills/ssh-skill/       # Claude Code 技能定义
│   ├── SKILL.md                  # 技能描述、安全规则、工作流
│   └── bin/                      # 预编译二进制（已签入仓库分发）
├── .agents/skills/ssh-skill/       # Codex 分发副本（与 .claude 同步）
├── install/                        # Agent 安装提示词（PROMPT.md）
├── scripts/                      # 跨平台构建脚本
└── docs/                         # 项目文档（你在读的）
```

## 弱网与可靠性设计

一期改造的核心：把“连接 → 握手 → 会话/传输”每一段都做成可超时、可观测、可重试的结构。

### 超时分层

| 超时 | 默认值 | 覆盖范围 | 来源 |
|------|--------|----------|------|
| `--connect-timeout` | 30s | 单次尝试的 TCP 拨号 + SSH 握手（kex + 认证） | `exec` / `test` / `upload` / `download` |
| `exec --timeout` | 30s | 整个会话：拨号 + 握手 + 命令执行；`0` 表示不设总超时（仍受连接超时约束） | `exec` |
| `test --timeout` | 0（不额外设限） | 整个 `test` 操作；`0` 表示只有连接超时生效 | `test` |
| 传输 `--timeout` | 0（不额外设限） | 整个传输（含所有重试尝试） | `upload` / `download` |
| 传输停滞检测 | 30s（无 flag） | 连续无字节进展超过该时长即中止本次尝试 | `internal/ssh` 的 `SFTPConfig.StallTimeout` |

`0` 在 `--connect-timeout` 上不表示“禁用”，而是回退到默认值 30s；只有 `--timeout` 的 `0` 表示“不额外增加超时”。实现上，阻塞式调用（`NewSession`、`session.Start`、`sftp.NewClient`、传输循环）都由 `sessionGuard` / 看门狗在 ctx 到期时关闭连接来解除阻塞，避免超时只写在参数里却卡死进程。

### Keepalive 看门狗

`internal/ssh/keepalive.go` 在连接建立后启动后台探测：

- 间隔 15s（`DefaultKeepAliveInterval`），单次探测等待 5s（`DefaultKeepAliveTimeout`），连续 3 次失败（`DefaultKeepAliveMaxFailures`）即判定链路不可用。
- 探测请求是 `keepalive@openssh.com`；同一时刻最多只有一个等待应答的探测在飞，避免 `x/crypto` 的全局请求锁被堆叠的 goroutine 占满。
- 探测对象是**最外层链路**：有跳板机时探测跳板机，否则探测直连连接，因为 NAT/防火墙的空闲计时看的是最外层 TCP。
- 判定失败或收到立即的传输错误时，关闭连接、关闭 `Client.done`，正在等待的 `session.Wait()` / 传输循环随之解除阻塞，并把错误分类为 `network_timeout`。

### 连接重试与指数退避

`internal/ssh/client.go` 默认 `MaxAttempts=3`（初试 + 最多 2 次重试），退避为 `BaseDelay(500ms) * 2^(n-1)`，上限 `MaxDelay(10s)`，并带 ±25% 抖动。

- 只有 `ClassifyError` 判定为可重试的错误才重试：网络超时、连接断开类（`io.EOF`、`ECONNRESET`、`EPIPE`、`ENETUNREACH` 等）。
- 认证失败、配置错误、主机密钥不匹配、`context.Canceled`、调用方 deadline 一律**不重试**。
- 每次尝试都有独立的连接超时预算，且重试循环会检查外层 ctx，取消后不再发起新尝试。
- 失败时返回非 nil 的 `*DiagnosticInfo`，包含失败 `Stage`、`ErrorKind`、`ErrorMessage`、`RetryCount` 和各阶段耗时。

### SFTP 传输：32KB 默认包、原子替换与大小校验

- 默认 `PacketSize=32768`（SFTP 协议要求所有服务端支持的最大包长），`MaxConcurrent=16`，`StallTimeout=30s`。包长 ≤ 32768 时用受检的 `MaxPacket`，显式配置更大值时才用 `MaxPacketUnchecked`。这三个值没有对外 CLI flag。
- 读写都用 `pkg/sftp` 的并发读写（`UseConcurrentReads` / `UseConcurrentWrites` + `MaxConcurrentRequestsPerFile`），摊薄高延迟 RTT；上传路径的本地读缓冲为 256KB，下载由 `remoteFile.WriteTo` 驱动并发读。
- **上传从不在目标路径上直接写**：数据先写入同目录的固定临时路径 `<remote>.ssh-skill-tmp`，`Truncate` 修正并发写留下的尾部空洞，做**一次** `Stat` 校验远端大小与本地大小一致，再用 `PosixRename` 原子替换；服务端不支持 POSIX rename 时回退到标准 `Rename`，两层 rename 都失败即报错。失败时目标文件保持原样，临时文件尽力删除。
- **下载同样先写本地临时文件**（`.ssh-skill-tmp-*`）：`Sync` 落盘后 `Stat` 确认大小与远端一致，最后 `os.Rename` 覆盖目标，失败不会留下半截目标文件。
- 传输重试为**最多 3 次尝试**（初试 + 最多 2 次重试），错误信息带真实的 `attempt N/M`；重试间隔为固定的 `BaseDelay`（500ms），每次尝试重新连接并整传。尝试内部只拨号一次，即端到端最多 3 次拨号，不存在连接重试与传输重试相乘。临时路径固定，下一次尝试会覆盖同一路径，不会累积孤儿文件。
- 永久错误（本地文件不存在、路径是目录、权限拒绝、大小校验失败、SFTP 状态码表示的不支持/无效文件名等）**不重试**。停滞看门狗触发的 `ErrTransferStall` 属于不可重试失败，直接中止。

### 主机密钥 TOFU（含跳板机）

- 校验文件是 `<vault 路径>.known_hosts`，即默认 `~/.ssh-skill/servers.json.age.known_hosts`；创建时目录请求 0700、文件请求 0600，已有权限不重设，Windows 依赖 ACL。首次连接时自动创建。
- 首次见到某主机时自动信任并追加固定该公钥；后续连接若密钥变化或被 revoke，立即拒绝，错误分类为 `host_key_mismatch` 且不重试。
- 直连与跳板机使用**同一个** host key 回调与同一个文件；跳板机与目标机各自独立留条目。
- 每次握手前重新读取固定文件，因此同一进程内先追加的条目会在后续连接中生效；没有进程锁或降级路径，并发首次连接可能写出重复条目（幂等，不影响校验结果）。
- 只有 `KnownHostsPath` 为空时才退化为 `ssh.InsecureIgnoreHostKey()`（离线/嵌入式场景的显式选择）；默认 CLI 路径总会派生该路径，不会走到这一分支。

## 数据流

### 命令执行流程（exec）

```
用户 / AI Agent
    │
    │ ssh-skill exec --server X --command "uptime" [--timeout 30] [--verbose] [--json]
    ▼
cli/exec.go
    │ resolveServer() → 从 vault 加载服务器 + AES-256-GCM 解密密码/跳板机密码（in-memory plaintext）
    │   同时派生 KnownHostsPath（vault 路径 + ".known_hosts"）
    ▼
ssh/exec.go
    │ 接收已解密的 cfg，不再二次查找 vault
    │ Timeout 覆盖 Connect + Session 全流程；0 表示不设总超时
    ▼
ssh/client.go
    │ ConnectWithDiagnostics() → 拨号、握手、认证（含重试与阶段耗时）
    │   返回 *Client 包装类型，持有 bastion 引用并启动 keepalive 看门狗
    ▼
ssh/exec.go
    │ session.Start(command) + Wait() → 收集 stdout/stderr、远程 exit_code、duration
    │   errors.As(*ssh.ExitError) 将远程退出码写入 ExecResult.ExitCode
    │   远程非零退出对 CLI 返回 err=nil（会话本身成功完成）
    ▼
cli/exec.go + audit/audit.go
    │ 构建 AuditEntry（action="exec"、exit_code、stdout_len/stderr_len、error_kind、retry_count）
    │ best-effort 追加到 audit.log
    ▼
stdout: "14:32:15 up 30 days, ..."
stderr: 远程 stderr；--verbose 时额外打印一行阶段耗时
进程退出码：0（客户端成功完成会话，即使远程命令非零）
            1（连接/配置/客户端错误；main 先把错误信息打印到 stderr 再 os.Exit(1)）
```

`--verbose` 在 stderr 打印一行：`[ssh-skill] exec stage=... dial=...ms kex=...ms auth=...ms session=...ms total=...ms retries=N error_kind=...`。

`--json` 在 stdout 打印单个 JSON 对象（`ok`、`error`、`error_kind`、`diagnostics`、`result`），此时 stderr 不再输出非结构化文本。

**进程退出码 vs 远程退出码**（方案 B）：

| 情况 | 进程 `os.Exit` | 审计 `exit_code` |
|------|----------------|------------------|
| 远程命令成功 | 0 | 0 |
| 远程命令非零 | **0**（会话完成） | 远程真实码 |
| 连接/配置/客户端失败 | 1 | -1 |

远程退出码**不会**透传到进程 `os.Exit`；只出现在 `ExecResult` / 审计字段中。

### 连接测试流程（test）

```
cli/test.go
    │ resolveServer() → 解密 cfg
    ▼
ssh.ConnectWithDiagnostics(ctx, cfg, {ConnectTimeout})
    │ 成功：client.Close()；失败：取 DiagnosticInfo
    ▼
cli/test.go
    │ 构建 TestResult{OK, DurationMs, Diagnostics}
    │ 写审计（action="test"，成功 exit_code=0，失败 -1）
    ▼
stdout: Connection to <id> (<user>@<host>:<port>) OK — <N>ms
stderr: Connection to <id> (<user>@<host>:<port>) FAILED: <原因>（--verbose 时另有阶段耗时行）
```

`hostPort()` 用 `net.JoinHostPort` 拼接，IPv6 字面量会自动加方括号（如 `[::1]:22`），不会产生 `::1:22` 这种歧义写法。

### 文件传输流程

```
ssh-skill upload --server X --local ./app.tar.gz --remote /tmp/
    │
    ▼
cli/upload.go → resolveServer() → 解密 cfg
    │   （download 对应 cli/download.go，同一模式）
    │   --connect-timeout / --timeout （SFTP 包长、并发与停滞阈值是内部固定默认值）
    ▼
ssh/transfer.go → 最多 3 次尝试（初试 + 最多 2 次重试，失败信息带 attempt N/M）
    │   每次尝试：ConnectWithDiagnostics → newSFTPClient → runTransferSession
    │   停滞看门狗按 stallTimeout/4 的节奏采样（10ms~250ms 之间夹紧）
    │   不可重试错误（永久错误、停滞、调用方取消）直接结束
    ▼
ssh/sftp.go → SFTP 客户端（github.com/pkg/sftp）
    │   并发读写 + MaxConcurrentRequestsPerFile(16) + 包长 32KB（内部默认，无 CLI flag）
    │   上传：临时文件 → Truncate → Stat 大小校验 → PosixRename/Rename 原子替换
    │   下载：本地临时文件 → 字节数+Stat 校验 → Sync → os.Rename 覆盖
    │   progressReader/progressWriter 每 100ms 触发回调，成功后在替换完成后补一次 100% 回调
    ▼
cli/progress.go → 渲染进度条到 stderr（--json 时关闭进度条）
    ▼
cli/upload.go → 写审计（action="upload"/"download"、path、duration_ms、error_kind、retry_count）
```

> 传输入口是 `cli/upload.go` / `cli/download.go`，**不是** `cli/exec.go`。当前 `exec` / `upload` / `download` / `test` 都写 audit；`add` / `remove` / `list` / `vault init` 不写。

## 外部依赖

| 依赖 | 用途 | 所属层 |
|------|------|--------|
| `golang.org/x/crypto` | SSH 客户端、`ssh/agent`、`ssh/knownhosts`、AES-256-GCM、Argon2id | Service（经 `internal/ssh` / `internal/vault`） |
| `github.com/pkg/sftp` | SFTP 文件传输（并发读写、POSIX rename 扩展） | Service（`internal/ssh`） |
| `golang.org/x/sys` | `x/crypto` 的间接依赖 | 间接 |

## 相关文档

- [`security.md`](./security.md) — 加密、凭证存储与主机密钥校验
- [`cli-reference.md`](./cli-reference.md) — CLI 命令与全部 flag
- [`guides.md`](./guides.md) — 弱网排障与部署
- 总索引：[`index.md`](./index.md)
