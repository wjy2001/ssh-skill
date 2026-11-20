# ssh-skill

Secure SSH remote operations for AI agents (Claude Code / Codex).

`ssh-skill` is a single Go binary that provides a secure command channel between AI agents and remote servers. It encrypts credentials locally, validates target servers before execution, pins host keys on first use, and audits `exec`, `upload`, `download` and `test` operations.

## Features

- **Secure credential storage**: AES-256-GCM encrypted vault, auto-generated key
- **Target validation**: Commands can only target pre-configured servers (prevents AI hallucination)
- **Host key pinning (TOFU)**: The first connection auto-trusts and pins the host key to `servers.json.age.known_hosts` (direct and bastion); a later key change is rejected instead of silently accepted
- **Multi-auth support**: Password, SSH key, and SSH agent authentication
- **Reliable transfer**: Upload/download retry the whole transfer for up to 3 attempts (initial + 2 retries); SFTP uses 32KB packets and 16 concurrent requests per file, with stall detection and atomic replace plus size verification
- **Weak-network diagnostics**: `--verbose` stage timings (dial/kex/auth/session), `--json` structured diagnostics, and tunable `--connect-timeout` / `--timeout`
- **Git Bash compatibility**: The bundled launcher preserves remote POSIX paths in `--remote` and `--command` when it invokes the native Windows binary, while retaining normal conversion for local `--local /c/...` paths.
- **Audit logging**: `exec`, `upload`, `download`, and `test` append JSONL records to `~/.ssh-skill/audit.log` with `action`, `server_id`, `duration_ms`, `error_kind`, `error_message`, and `retry_count`; config commands (`add`/`remove`/`list`/`vault`) are not audited
- **CLI-first**: Usable with or without AI — `ssh-skill exec` works directly in your terminal
- **Local only**: All configuration and credentials stored in `~/.ssh-skill/`, never leave your machine

## Install with Claude Code / Codex (recommended)

**你不需要先手动 clone 本仓库，也不应下载全量源码。**

安装说明**不写死在 README 里**，而是放在仓库文件：

- 权威安装指令：[`install/PROMPT.md`](./install/PROMPT.md)
- 稳定 raw 地址（agent 每次装都会拉最新版）：
  `https://raw.githubusercontent.com/wjy2001/ssh-skill/master/install/PROMPT.md`

这样以后只更新 `install/PROMPT.md` / 安装脚本即可；用户复制的短提示词不用改。

### 一键安装提示词（复制即用 · 短提示词）

```text
请帮我安装 ssh-skill。

只做这一件事：
1. 读取并严格按下面文件的最新内容执行（禁止凭记忆安装）：
   https://raw.githubusercontent.com/wjy2001/ssh-skill/master/install/PROMPT.md
2. 除该文件明确允许的下载外，禁止 git clone / zipball / 全量仓库
3. 安装完成后按该文件要求汇报
```

### 为什么拆成「短提示词 + PROMPT.md」

| 内容 | 是否常变 | 用户是否要改复制文本 |
|------|----------|----------------------|
| README 短提示词 | 几乎不变 | 否（复制一次即可） |
| `install/PROMPT.md` | 可随时更新 | 否（agent 每次读最新） |
| `scripts/install-skill.*` | 可随时更新 | 否 |

### 为什么这样更省流量

| 方式 | 大约下载 | 是否暴露全仓库到本机 |
|------|----------|----------------------|
| `git clone` 全量 | 全仓库 | 是 |
| 短提示词 → `PROMPT.md` → 安装脚本 | 几 KB 指令 + launcher + **1 个**平台二进制（约 6MB） | 否（只取 skill 文件） |

仓库对公众仍可读；约束的是 **agent 安装路径只取 skill 与二进制**，不把源码树装进用户机器。

### 安装后首次配置提示词（可选）

安装完成后，若要继续让 agent 初始化并添加服务器，可再发：

```text
ssh-skill 已安装。请帮我完成首次配置：
1. 执行 vault init（幂等，不要清空已有配置）
2. 询问我服务器信息（id / host / user / auth-type / password 或 key-path）后再 add
3. 用 test 验证连通性
4. 不要在聊天中回显明文密码
```

### Agent 安装后的标准落点

| 平台 | 全局技能路径 |
|------|----------------|
| Linux / macOS | `~/.claude/skills/ssh-skill/` |
| Windows | `%USERPROFILE%\.claude\skills\ssh-skill\` |

目录结构应为：

```text
~/.claude/skills/ssh-skill/
├── SKILL.md
└── bin/
    ├── ssh-skill                       # launcher（平台无关，统一入口）
    ├── ssh-skill-linux-amd64           # Linux x86-64
    ├── ssh-skill-darwin-amd64          # macOS x86-64
    └── ssh-skill-windows-amd64.exe     # Windows x86-64
```

> `bin/ssh-skill` 是平台无关 launcher，`SKILL.md` 一律调用它，由它按当前 OS 自动选择后面的真实二进制。每个平台实际只需 launcher + 该平台对应二进制。

## Manual Installation

若你更想自己装，而不是让 agent 装：

### Use the pre-built binary

```bash
git clone https://github.com/wjy2001/ssh-skill.git
cd ssh-skill

# Linux / macOS / Windows(Git Bash)——launcher 自动选择当前平台二进制
.claude/skills/ssh-skill/bin/ssh-skill --version

# Windows (PowerShell) 请用完整二进制名：
.\.claude\skills\ssh-skill\bin\ssh-skill-windows-amd64.exe --version
```

### Install the skill globally

```bash
# Linux / macOS
mkdir -p ~/.claude/skills/ssh-skill
cp -r .claude/skills/ssh-skill/SKILL.md .claude/skills/ssh-skill/bin ~/.claude/skills/ssh-skill/

# Windows (PowerShell)
New-Item -ItemType Directory -Force -Path $env:USERPROFILE\.claude\skills\ssh-skill
Copy-Item .claude\skills\ssh-skill\SKILL.md, .claude\skills\ssh-skill\bin $env:USERPROFILE\.claude\skills\ssh-skill\ -Recurse -Force
```

### Build from source (optional)

仅在需要改代码或预编译二进制不可用时：

```bash
# Linux / macOS
./scripts/build.sh          # 构建当前平台，输出带 <os>-<arch> 后缀（如 ssh-skill-linux-amd64）

# Windows (PowerShell)
.\scripts\build.ps1         # 输出 ssh-skill-windows-amd64.exe
```

构建脚本会同步到 Codex 分发副本 `.agents/skills/ssh-skill/bin/`，且不会覆盖 `bin/ssh-skill` launcher。或手动：

```bash
cd go
GOOS=linux GOARCH=amd64 go build -o ../.claude/skills/ssh-skill/bin/ssh-skill-linux-amd64 ./cmd/ssh-skill/
```

需要 Go 1.18+。

## Quick Start

```bash
# 1. Initialize the vault (creates ~/.ssh-skill/)
ssh-skill vault init

# 2. Add a server
ssh-skill add --id my-server --name "My Server" --host 10.0.0.1 --user root --auth-type password --password <password>

# 3. Execute a command
ssh-skill exec --server my-server --command "uptime"

# 4. Upload a file
ssh-skill upload --server my-server --local ./app.tar.gz --remote /tmp/app.tar.gz

# 5. List all servers
ssh-skill list
```

## Weak-Network Diagnostics

```bash
# Stage timings on stderr: dial/kex/auth/session/total, retries, error_kind
ssh-skill test --server my-server --verbose

# One JSON object on stdout for scripts and agents
ssh-skill exec --server my-server --command "uptime" --json

# Relax the timeouts on a lossy link
ssh-skill upload --server my-server --local ./big.iso --remote /opt/big.iso \
  --connect-timeout 60 --timeout 1800
```

| Flag | Default | Applies to | Notes |
|------|---------|------------|-------|
| `--connect-timeout` | 30s | exec / test / upload / download | Dial + handshake per attempt; `0` falls back to 30s |
| `--timeout` | 30s (exec), 0 (test/transfer) | exec / test / upload / download | exec: whole session (dial + handshake + command); `0` means no total session timeout |
| `--verbose` / `--json` | off | exec / test / upload / download | Human-readable stage timings vs. one structured JSON document |

SFTP packet size (32KB), per-file concurrency (16) and the 30s stall detector are fixed internal defaults, not flags. The client runs a keepalive watchdog (15s probes, 3 consecutive failures tear the connection down), retries retryable connection failures with exponential backoff (up to 3 attempts, 500ms base, 10s cap, ±25% jitter), and writes transfers to a temporary file that is size-verified and atomically renamed over the destination. Permanent errors and stalls are not retried.

## Claude Code / Codex Integration

推荐分发方式：

1. 用户复制 README **短提示词**（稳定、少改）
2. Agent 读取最新 [`install/PROMPT.md`](./install/PROMPT.md)
3. 只下载 skill + 当前平台二进制 → 装到全局 skills 目录

安装完成后，直接用自然语言即可，例如：

```text
帮我在 my-server 上检查磁盘使用情况
把 app.tar.gz 上传到生产服务器
列出所有已配置的服务器
```

技能本体位于仓库 `.claude/skills/ssh-skill/`（`SKILL.md` + 预编译 `bin/`）。全局安装后，Claude Code / 兼容 skill 机制的 agent 在处理 SSH 任务时应优先走该技能。

## Security Model

- **Threat model**: Defends against passive credential leakage (environment variables, chat history, plaintext config files) and AI hallucination attacks (connecting to unauthorized servers). Host keys use TOFU: the first connection auto-trusts and pins the key to `~/.ssh-skill/servers.json.age.known_hosts` (both direct and bastion hosts), and a later key change is rejected with `host_key_mismatch`. A MITM on the very first connection is not prevented (verify the fingerprint out of band), and neither is an active attack where an attacker reads the vault key file via Bash. See [`docs/security.md`](./docs/security.md) for the full model.
- **Encryption**: AES-256-GCM. A random 32-byte vault key is generated on first run; Argon2id (time=3, memory=64MB, threads=4) stretches that key with a per-encryption salt. This is not an end-user passphrase KDF.
- **Storage**: All data in `~/.ssh-skill/` with 0600 file permissions, including the vault, audit log, and the TOFU `servers.json.age.known_hosts` file.
- **Audit**: `exec`, `upload`, `download`, and `test` are logged with `action`, `server_id`, `server_host`, duration, `error_kind`, `error_message`, and `retry_count` (plus `command`/`exit_code` for exec and `path` for transfers). Config commands (`add`/`remove`/`list`/`vault`) are not audited today.
- **Process exit codes**: `0` means the client completed the session (the remote command may still have returned non-zero — see audit `exit_code`); `1` means a client, connection, or configuration error.

## Commands

| Command | Description |
|---------|------------|
| `ssh-skill list` | List all configured servers |
| `ssh-skill add` | Add a server configuration |
| `ssh-skill remove --id <id>` | Remove a server configuration |
| `ssh-skill exec --server <id> --command <cmd>` | Execute a command |
| `ssh-skill upload --server <id> --local <p> --remote <p>` | Upload a file |
| `ssh-skill download --server <id> --remote <p> --local <p>` | Download a file |
| `ssh-skill test --server <id>` | Test SSH connection |
| `ssh-skill vault init` | Initialize vault and key |
| `ssh-skill --version, -V` | Print version |

## Project Structure

```
ssh-skill/
├── go/                           # Go module
│   ├── cmd/ssh-skill/main.go       # Entry point
│   └── internal/
│       ├── types/                # Shared data types
│       ├── config/               # Configuration resolution
│       ├── vault/                # AES-256-GCM encryption + key management
│       ├── ssh/                  # Connection (retry/keepalive/TOFU known_hosts), exec, atomic SFTP transfer
│       ├── audit/                # JSONL audit logging
│       └── cli/                  # CLI subcommands
├── .claude/skills/ssh-skill/       # Claude Code skill (SKILL.md + checked-in bin/)
├── scripts/                      # Cross-platform build scripts (build.sh, build.ps1)
└── docs/                         # Project documentation
```

## Requirements

- Go 1.18+
- Target servers must run standard OpenSSH

## License

[Project License]
