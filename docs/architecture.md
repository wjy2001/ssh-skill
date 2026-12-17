---
title: 项目架构
description: ssh-skill 的分层架构、内部包结构和数据流
doc_type: explanation
last_updated: 2026-12-17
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
    │  命令：jumpserver / list / add / remove / exec / upload / download / test / vault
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
| `ServerConfig` | vault 中的服务器实体：`ID`、`Name`、`Host`、`Port`、`User`、`Auth`、可选 `Bastion`、可选 `JumpServer`、`Tags` |
| `BastionConfig` | 跳板机配置：独立 `Host`/`Port`/`User`/`Auth` |
| `JumpServerConfig` | JumpServer SSH 网关直连目标：`Asset`（资产 IP 或 UUID）与 `SystemUser`（系统用户名或 UUID） |
| `JumpServerEntry` | 独立 JumpServer 网关登录：`ID`、`Name`、`Host`、`Port`、`User`、`Auth`、可选 `APIURL`；不绑定资产 |
| `JumpServerAsset` | KoKo 只读资产投影：`name`、`ip` |
| `JumpServerAccount` | JumpServer 当前用户授权 SSH 账号投影：`id`、`name`、`username`、`protocol` |
| `AuthConfig` / `AuthMethod` | 认证方式（`password`/`key`/`agent`）与对应凭证字段 |
| `Vault` | 加密容器：`Version` + `Servers` + 可选 `JumpServers`（JSON `jumpservers`，独立网关条目） |
| `ExecResult` | 命令结果：stdout/stderr、远程 `ExitCode`、`DurationMs`、`Diagnostics` |
| `FileTransferResult` | 传输结果：`Path`、`SizeBytes`、`DurationMs`、`Diagnostics` |
| `TestResult` | 连接测试结果：`OK`、`DurationMs`、`Diagnostics`；JumpServer 条目额外带可选 `Mode`/`TargetAsset`/`TargetSystemUser`（普通服务器省略） |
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
- **Service 包（`ssh` / `jumpserver` / `vault` / `audit`）以路径或参数接收依赖**，不 import `config`。
- **“禁止跨层”** 在本项目中的含义是：CLI **不得** 直接 import `golang.org/x/crypto/ssh` 等底层库；应通过 `internal/ssh` 使用。CLI **可以** 使用 `internal/ssh`、`internal/jumpserver`、`internal/vault`、`internal/audit`、`internal/config`、`internal/types`，并可 import `golang.org/x/term`，仅用于 `add` 的终端检测与无回显密码读取（`--password-stdin` / 交互提示）。
- 共享类型只能存放在 Types 层。
- 实践中的包依赖链：

```text
cli → {ssh, jumpserver, vault, audit, config, types}
ssh / jumpserver / vault / audit → types   （不 import config）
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
│       │   ├── types.go          # 共享类型定义（只依赖标准库）
│       │   ├── jumpserver_asset.go
│       │   └── jumpserver_account.go
│       ├── config/
│       │   └── config.go         # 一次解析配置目录并派生密钥、vault、审计路径
│       ├── vault/
│       │   ├── vault.go          # AES-256-GCM 加解密
│       │   ├── keygen.go         # EnsureKey / 随机密钥
│       │   └── storage.go        # vault 加密保存和读取
│       ├── jumpserver/
│       │   └── accounts.go       # v2.28 当前用户授权 API（同主机受信 HTTPS、无 MFA、仅 connect/all SSH 账号投影）
│       ├── ssh/
│       │   ├── client.go         # 连接、认证、跳板机、JumpServer 网关用户名/端口、TOFU known_hosts、重试与诊断
│       │   ├── errors.go         # 哨兵错误 + ClassifyError/IsRetryable 分类器
│       │   ├── exec.go           # 远程命令执行（含分阶段耗时与超时中止）
│       │   ├── jumpserver.go     # JumpServer 直连用户名格式化、PTY wrapper/标记协议与 exec 会话
│       │   ├── jumpserver_discovery.go # KoKo 只读菜单查询/翻页解析与资产唯一匹配
│       │   ├── jumpserver_validation.go
│       │   ├── keepalive.go      # keepalive 看门狗（15s 探测）
│       │   ├── sftp.go           # SFTP 客户端 + 原子替换上传/下载 + 大小校验
│       │   └── transfer.go       # 传输入口（重试、停滞看门狗、诊断聚合；拒绝 JumpServer 传输）
│       ├── audit/
│       │   └── audit.go          # JSONL 审计日志写入
│       └── cli/
│           ├── root.go           # 根命令定义、Load/Save、审计 best-effort 写入
│           ├── jumpserver.go     # jumpserver 子命令组（网关管理及动态查询/执行）
│           ├── jumpserver_remote.go # assets/accounts/test/exec 编排、目标哈希与审计
│           ├── add.go            # add 子命令
│           ├── remove.go         # remove 子命令
│           ├── list.go           # list 子命令
│           ├── exec.go           # exec 子命令（解密后 cfg 直传 ssh.ExecWithOptions；写 audit）
│           ├── upload.go         # upload 子命令（写 audit）
│           ├── download.go       # download 子命令（写 audit）
│           ├── test.go           # test 子命令（写 audit）
│           ├── vault.go          # vault 子命令组
│           ├── helpers.go        # 联网目标准备、公共审计字段、--verbose/--json 输出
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
| `--connect-timeout` | 30s | 单次尝试的 TCP 拨号 + SSH 握手（kex + 认证） | `exec` / `test` / `upload` / `download` / `jumpserver test` / `jumpserver exec` |
| `exec --timeout` | 30s | 整个会话：拨号 + 握手 + 命令执行；`0` 表示不设总超时（仍受连接超时约束） | `exec` |
| `test --timeout` | 0（不额外设限） | 整个 `test` 操作；`0` 表示只有连接超时生效；JumpServer 模式 `0` 仍对连接成功后的 shell probe 使用固定默认 30s 上限，`>0` 是连接重试 + probe 总预算 | `test` |
| `jumpserver` `--timeout` | assets/exec 30s，test 0 | 整个动态操作预算（含 KoKo 资产发现）；发现单次尝试且最多 30s，预算耗尽不进入执行；`0` 时发现仍最多 30s | `jumpserver assets` / `test` / `exec` |
| 传输 `--timeout` | 0（不额外设限） | 整个传输（含所有重试尝试） | `upload` / `download` |
| 传输停滞检测 | 30s（无 flag） | 连续无字节进展超过该时长即中止本次尝试 | `internal/ssh` 的 `SFTPConfig.StallTimeout` |

`0` 在 `--connect-timeout` 上不表示“禁用”，而是回退到默认值 30s；只有 `--timeout` 的 `0` 表示“不额外增加超时”。实现上，阻塞式调用（`NewSession`、`session.Start`、`sftp.NewClient`、传输循环）都由 `sessionGuard` / 看门狗在 ctx 到期时关闭连接来解除阻塞，避免超时只写在参数里却卡死进程。

### 密码录入与 JumpServer 边界

- `cli` 可 import `golang.org/x/term`，仅用于 `add` 的终端检测与无回显密码读取（`--password-stdin` / 交互提示）；`cli` 仍不得 import `golang.org/x/crypto/ssh`。
- JumpServer 模式的命令输入校验、wrapper 准备失败（`PREP_FAIL`→`ErrJumpServerPrepare`）、安全元数据错误（不输出原始 PTY 输出/命令输出）、`test` 超时解耦（`TestJumpServer`）与 `list`/`test` 展示字段详见下文「JumpServer SSH 网关模式」、`docs/cli-reference.md` 与 `docs/security.md`。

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
- 读写都用 `pkg/sftp` 的并发读写（`UseConcurrentReads` / `UseConcurrentWrites` + `MaxConcurrentRequestsPerFile`），摊薄高延迟 RTT。上传通过 `remoteFile.ReadFrom` 读取带文件大小的进度 reader，下载通过 `remoteFile.WriteTo` 写入本地临时文件。
- **上传从不在目标路径上直接写**：数据先写入同目录的固定临时路径 `<remote>.ssh-skill-tmp`，`Truncate` 修正并发写留下的尾部空洞，做**一次** `Stat` 校验远端大小与本地大小一致，再用 `PosixRename` 原子替换；服务端不支持 POSIX rename 时回退到标准 `Rename`，两层 rename 都失败即报错。失败时目标文件保持原样，临时文件尽力删除。
- **下载同样先写本地临时文件**（`.ssh-skill-tmp-*`）：`Sync` 落盘后 `Stat` 确认大小与远端一致，最后 `os.Rename` 覆盖目标，失败不会留下半截目标文件。
- 传输重试为**最多 3 次尝试**（初试 + 最多 2 次重试），错误信息带真实的 `attempt N/M`；重试间隔为固定的 `BaseDelay`（500ms），每次尝试重新连接并整传。尝试内部只拨号一次，即端到端最多 3 次拨号，不存在连接重试与传输重试相乘。临时路径固定，下一次尝试会覆盖同一路径，不会累积孤儿文件。
- 永久错误（本地文件不存在、路径是目录、权限拒绝、大小校验失败、SFTP 状态码表示的不支持/无效文件名等）**不重试**。停滞看门狗触发的 `ErrTransferStall` 属于不可重试失败，直接中止。

### 主机密钥 TOFU（含跳板机与 JumpServer 网关）

- 校验文件是 `<vault 路径>.known_hosts`，即默认 `~/.ssh-skill/servers.json.age.known_hosts`；创建时目录请求 0700、文件请求 0600，已有权限不重设，Windows 依赖 ACL。首次连接时自动创建。
- 首次见到某主机时自动信任并追加固定该公钥；后续连接若密钥变化或被 revoke，立即拒绝，错误分类为 `host_key_mismatch` 且不重试。
- 直连、跳板机与 JumpServer 网关使用**同一个** host key 回调与同一个文件，各自独立留条目。JumpServer 模式下固定的是 JumpServer 网关（KoKo）的主机密钥，目标资产密钥由 JumpServer 管理。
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
    │ prepareRemote() → 加载 vault，按 ID 查找服务器并解密目标和跳板机密码（仅在内存中）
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

目标解析或操作由 `--json` 报告时，stdout 打印单个 JSON 对象，stderr 为空；参数校验和配置加载失败仍由主入口写入 stderr。目标解析失败不生成操作结果，也不写审计。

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
    │ prepareRemote() → 加载并解密目标配置
    │ JumpServer 条目调用 ssh.TestJumpServer（连接 + PTY `:` probe，含模式/目标字段）；
    │ 普通服务器调用 ssh.ConnectWithDiagnostics(ctx, cfg, {ConnectTimeout})
    ▼
ssh.ConnectWithDiagnostics / ssh.TestJumpServer
    │ 成功：client.Close()；失败：取 DiagnosticInfo
    ▼
cli/test.go
    │ 构建 TestResult{OK, DurationMs, Diagnostics}（JumpServer 额外含 Mode/TargetAsset/TargetSystemUser）
    │ 写审计（action="test"，成功 exit_code=0，失败 -1；不含 asset/system_user、密码、原始 PTY 输出）
    ▼
stdout: Connection to <id> (<user>@<host>:<port>) OK — <N>ms
stderr: Connection to <id> (<user>@<host>:<port>) FAILED: <原因>（--verbose 时另有阶段耗时行）
```

`hostPort()` 用 `net.JoinHostPort` 拼接，IPv6 字面量会自动加方括号（如 `[::1]:22`），不会产生 `::1:22` 这种歧义写法。JumpServer 条目文本输出在括号内显示 `jumpserver <user>@<host>:<port> -> asset=<asset>, system_user=<system_user>`。

### JumpServer SSH 网关模式

JumpServer v2.28.2 的 Luna Web CLI（浏览器 WebSocket 终端）与标准 SSH 网关（KoKo，默认端口 2222）访问同一资产。KoKo 的 SSH 会话只支持要求 PTY 的交互式 shell（普通非 PTY exec 会被拒绝），因此 `internal/ssh` 对 `ServerConfig.JumpServer != nil` 的配置走单独路径：

- **连接**：`client.go` 校验 `Bastion` 与 `JumpServer` 互斥（同时存在返回 `config_invalid`）；用 `FormatJumpServerUsername(loginUser, systemUser, asset)` 把 SSH 登录用户名拼成 `loginUser@systemUser@asset`（某段含 `@` 时三段都不含 `#` 才退回 `#`，否则报 `config_invalid`）；连接端口通过 `ssh.EffectivePort` 解析（JumpServer 且 `Port == 0` 时使用 `DefaultJumpServerPort`，即 2222；该值也用于 `list`/`test` 显示与审计 `ServerHost`，避免旧配置显示 `host:0`）。其余认证（密码/key/agent）、host key TOFU、keepalive、重试和诊断与普通直连一致；vault 里保存的是 JumpServer 登录凭据，不保存目标资产密码。
- **执行**：`exec.go` 在拨号前调用 `validateJumpServerCommand`：拒绝除 `\n`（LF）外的 ASCII C0 控制字符（`<0x20`，含 Tab/CR/ETX/EOT/ESC）与 DEL（`0x7F`），并用固定长度占位 nonce 生成 wrapper 逐物理行检查长度（保守上限 3584 字节），超限提示拆分命令；错误包装 `ErrConfigInvalid`，包含字节偏移/字符类别而不含命令明文，且不建立连接。连接成功后交由 `jumpserver.go` 的 `execJumpServerSession`：请求 `xterm` PTY、启动登录 shell，向 stdin 写入 POSIX sh wrapper（通常一行，命令含 LF 时可跨多行）：先准备临时 stderr 文件（仅在创建临时文件路径的命令替换子 shell 中执行 `umask 077`：正常 `mktemp /tmp/ssh-skill.XXXXXX` 创建 `0600`，失败回退 `/tmp/ssh-skill-$$.err` 并在 `set -C` noclobber 下创建；父 shell 不改 umask，用户命令继承原始 umask）。只有准备成功才输出 BEGIN、在子 shell `( eval <quoted command> )` 中执行（`exit`/`exec`/变量/`cd`/PATH/重定向等只影响该子 shell）、把 stderr 写入临时文件、输出 `OUT_END:<exit_code>`/ERR_BEGIN、`cat`+`rm -f` 清理并输出 DONE；准备失败时不执行任何用户命令，只输出 `PREP_FAIL`+DONE。wrapper 用 `printf` 的 `%s` 参数拼接 nonce，避免 PTY 回显命令行包含完整标记而误触发解析。读取端解析原始 PTY 输出（含 `\r\n`、banner、提示序列），识别完整 PREP_FAIL；解析成功时提取 stdout/stderr/退出码并做 CRLF→LF 规范化，远程非零退出（含子 shell 内 `exit N` 捕获的退出码）仍返回 `err=nil`、写入真实 `ExitCode`。PREP_FAIL 返回 `ErrJumpServerPrepare`（`protocol_error`、不可重试，`ExitCode=-1`、stdout/stderr 空、`stage=session`、固定安全错误文本，不执行/不重放命令）；超时/取消复用 `contextCause` + `SIGKILL`/关闭连接解除阻塞；keepalive 断线返回 `client.Err()`/`ErrConnectFailed`；读取 EOF 且缺少 DONE 或完成标记解析失败返回 `ErrSessionClosed`（`protocol_error`、不可重试），错误、诊断、JSON 与审计只含安全元数据（`bytes_read=N markers=begin:...,out_end:...,err_begin:...,done:...,prep_fail:...`），**不含原始 PTY 输出/命令输出**；非 EOF 读取/传输错误用 `%w` 保留原错误分类并附元数据。会话/连接提前中断时远程临时文件可能残留。
- **测试探测**：`cli/test.go` 对 JumpServer 目标调用 `ssh.TestJumpServer`，在目标资产 shell 中通过同一 PTY marker/解析/准备失败路径执行 POSIX 无操作探测命令 `:`，`OK` 仅在探测退出码为 0 时为真。`--timeout > 0` 是整个 test（连接重试 + shell probe）总预算；`--timeout == 0` 用户总预算不限，但连接成功后 probe 使用固定默认上限 `DefaultTimeout`（30s，可由 `JumpServerTestOptions.ProbeTimeout` 覆盖）；`--connect-timeout` 仍只控制每次连接尝试的 dial+handshake，重试沿用 `ConnectOptions`。probe 超时返回 `ErrCommandTimeout`（`network_timeout`，与 exec 一致），调用方取消为 `canceled`；probe 非零退出（`:` 不应发生）返回 `ErrJumpServerProbe`（`protocol_error`、不可重试）。`Diagnostics` 来自该次探测，`DurationMs` 含 connect + session；`TestResult` 仅 JumpServer 设置 `Mode="jumpserver"`、`TargetAsset`、`TargetSystemUser`，`list`/`test` 据此展示，审计条目保持原字段（`server_host` 为网关）。
- **文件传输**：`transfer.go` 在完成结果初始化后、任何本地预检和拨号之前检查 `cfg.JumpServer != nil`，立即返回包装 `ErrConfigInvalid` 的 `file transfer is not supported for JumpServer connections`（`config_invalid`），不拨号、不重试、不创建文件。
- **限制**：目标资产 shell 需为 POSIX sh（`eval`/`mktemp`/`cat`/`rm`），只支持非交互命令（交互式读取 stdin 可能超时）；命令看到的是 TTY；不支持 4KiB+ 单行命令与任意控制字符（每物理行保守上限 3584 字节）；SFTP 路径与文件传输不适用；wrapper 在远端 shell 本身提前关闭（如资产/系统用户不匹配、登录会话失败）、读取输出失败或完成标记解析失败时失败；PTY 临时文件仅用于分离 stdout/stderr，命令结束后尝试清理，会话/连接提前中断时可能残留。本地密码直连仅使用 `ssh.Password`；SSO/强制 MFA/登录确认（`keyboard-interactive`）或网关禁用密码认证时可能失败，当前未实现 keyboard-interactive/MFA。

### 独立 JumpServer 网关（动态目标）

与旧的单资产 `ServerConfig.JumpServer` 路径并存：`jumpserver add/list/remove` 只管理单独的 `Vault.JumpServers`（JSON `jumpservers`），不参与普通 `list` 或 `--server` 解析；旧单资产条目继续走原路径。`jumpserver add` 保存 KoKo 地址、JumpServer 登录密码（仅支持 password）及可选同主机受信 HTTPS `--api-url`，不保存资产/账号；`--from-server <旧单资产 ID>` 仅复制旧记录的 KoKo 地址/端口、登录用户和加密密码字段，旧记录保留且不同步。

- `jumpserver assets` 通过配置的纯 SSH 用户名登录 KoKo 做只读菜单查询并自动翻页完整解析，只输出资产 `name`/`ip`；`--search` 按名称或 IP 子串过滤且不区分大小写；不选择资产、不触发自动登录、不写盘。
- `jumpserver accounts` 仅使用 `jumpserver add --api-url` 配置的同主机受信 HTTPS origin 调用 JumpServer v2.28 当前用户授权接口，按完整名称/IP/UUID 匹配授权资产，只返回 `protocol=ssh` 且 actions 含 `connect` 或 `all` 的账号投影（`id`/`name`/`username`/`protocol`）；不支持 MFA，不选资产避免自动登录。
- `jumpserver test` / `jumpserver exec` 每次实时查询 KoKo 资产，要求 `--asset` 唯一匹配完整名称或 IP（非子串）后按解析出的 IP 和显式 `--user` 系统账号执行；无匹配/歧义直接失败，不猜测、不切换路径、不自动连接其他资产；用户已明确指定目标身份时直接执行，目标/权限身份不清时先询问，不探测性试登。未配置 `--api-url` 不影响 `assets`/`test`/`exec`。
- 超时：`assets`/`test`/`exec` 的 `--timeout > 0` 是整个操作预算，包含 KoKo 资产发现；发现阶段单次尝试（不重试）、最多 30 秒，预算耗尽则不进入执行。`--timeout 0` 仍将发现限制在 30 秒；默认 `assets=30`、`exec=30`、`test=0`（后续 probe 保留旧默认上限）。
- 动态执行的 PTY 协议、诊断/错误元数据沿用旧 JumpServer 路径；`upload`/`download` 不支持。`jumpserver test`/`exec` 进入执行后才写审计（发现/解析失败不写），action 为 `test`/`exec`，`server_id=jumpserver:<gatewayID>:<hex(SHA256(canonicalIP + "\x00" + systemUser)[:12])>`，exec `command=[redacted]`，不写明文资产/系统用户；旧 `--server`/旧单资产入口仍用原服务器 ID 与明文 `exec` 命令。`jumpserver add`/`list`/`remove`/`assets`/`accounts` 不写审计。参数细节见 [`cli-reference.md`](./cli-reference.md#jumpserver)，安全边界见 [`security.md`](./security.md#独立-jumpserver-网关的动态目标)。

### 文件传输流程

```
ssh-skill upload --server X --local ./app.tar.gz --remote /tmp/
    │
    ▼
cli/upload.go / cli/download.go → runTransferCommand() → prepareRemote()
    │   上传与下载共用目标解析、进度、报告和审计流程
    │   --connect-timeout / --timeout （SFTP 包长、并发与停滞阈值是内部固定默认值）
    ▼
ssh/transfer.go → 最多 3 次尝试（初试 + 最多 2 次重试，失败信息带 attempt N/M）
    │   每次尝试负责 ConnectWithDiagnostics → newSFTPClient → runTransferSession 并释放连接
    │   外层根据本次错误、剩余次数和总超时决定是否重新连接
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

> 传输入口是 `cli/upload.go` / `cli/download.go`，**不是** `cli/exec.go`。当前 `exec` / `upload` / `download` / `test` 都写 audit（独立网关的 `jumpserver test` / `jumpserver exec` 也写 `test`/`exec` 审计）；`add` / `remove` / `list` / `vault init` / `jumpserver add` / `jumpserver list` / `jumpserver remove` / `jumpserver assets` / `jumpserver accounts` 不写。

## 外部依赖

| 依赖 | 用途 | 所属层 |
|------|------|--------|
| `golang.org/x/crypto` | SSH 客户端、`ssh/agent`、`ssh/knownhosts`、AES-256-GCM、Argon2id | Service（经 `internal/ssh` / `internal/vault`） |
| `github.com/pkg/sftp` | SFTP 文件传输（并发读写、POSIX rename 扩展） | Service（`internal/ssh`） |
| `golang.org/x/term` | 终端检测与无回显密码读取（`add --password-stdin` / TTY 提示） | CLI（`internal/cli/add.go`） |
| `golang.org/x/sys` | `x/crypto` / `x/term` 的间接依赖（vault 在 Linux 上也使用 `unix` 调用） | 间接 + Service |

## 相关文档

- [`security.md`](./security.md) — 加密、凭证存储与主机密钥校验
- [`cli-reference.md`](./cli-reference.md) — CLI 命令与全部 flag
- [`guides.md`](./guides.md) — 弱网排障与部署
- 总索引：[`index.md`](./index.md)
