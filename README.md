# ssh-skill

Secure SSH remote operations for AI agents (Claude Code / Codex).

`ssh-skill` is a single Go binary that provides a secure command channel between AI agents and remote servers. It encrypts credentials locally, validates target servers before execution, pins host keys on first use, and audits `exec`, `upload`, `download` and `test` operations.

## Features

- **Secure credential storage**: AES-256-GCM encrypted vault, auto-generated key
- **Safe password entry**: `add --password-stdin` (pipe/protected stdin; no echo on a TTY) or interactive no-echo prompt; the legacy `--password` flag still works but exposes the password in argv/history/`ps`
- **Target validation**: Regular server commands and legacy single-asset JumpServer entries target pre-configured records; independent JumpServer gateways query and authorize assets live through KoKo on every dynamic command
- **Host key pinning (TOFU)**: The first connection auto-trusts and pins the host key to `servers.json.age.known_hosts` (direct, bastion, and JumpServer gateway); a later key change is rejected instead of silently accepted
- **Multi-auth support**: Password, SSH key, and SSH agent authentication
- **JumpServer SSH gateway**: Configure a JumpServer (KoKo) direct-login target with `--jumpserver-asset` and `--jumpserver-system-user`; `exec` and `test` run through a PTY shell probe/output-marker protocol (POSIX sh target, non-interactive commands only). The vault stores the JumpServer login credential (not the target asset password); direct login currently uses `ssh.Password` only. `upload`/`download` are not supported in JumpServer mode and fail before connecting
- **Independent JumpServer gateway**: `jumpserver add/list/remove` manage gateway logins (including `--from-server` copying the stored gateway login from a legacy single-asset record); `jumpserver assets` searches names/IPs case-insensitively; `jumpserver accounts` returns only authorized SSH accounts with `connect`/`all` permissions via a same-host trusted HTTPS `--api-url` configured on `add`; `jumpserver test/exec --id <gateway> --asset <full exact name or IP> --user <system account>` resolve a unique asset per call and never store assets/accounts in the vault. When the user has already specified the target identity, proceed without re-confirming; ask first only if target or permission identity is unclear, and do not perform exploratory trial logins. See [`docs/cli-reference.md`](./docs/cli-reference.md#jumpserver)
- **Reliable transfer**: Upload/download retry the whole transfer for up to 3 attempts (initial + 2 retries); SFTP uses 32KB packets and 16 concurrent requests per file, with stall detection and atomic replace plus size verification
- **Weak-network diagnostics**: `--verbose` stage timings (dial/kex/auth/session), `--json` structured diagnostics, and tunable `--connect-timeout` / `--timeout`
- **Git Bash compatibility**: The bundled launcher preserves remote POSIX paths in `--remote` and `--command` when it invokes the native Windows binary, while retaining normal conversion for local `--local /c/...` paths.
- **Audit logging**: `exec`, `upload`, `download`, and `test` (including independent-gateway `jumpserver test`/`jumpserver exec`) append JSONL records to `~/.ssh-skill/audit.log` with `action`, `server_id`, `duration_ms`, `error_kind`, `error_message`, and `retry_count`; dynamic JumpServer execution writes after execution begins with actions `test`/`exec`, `server_id=jumpserver:<gatewayID>:<hex(SHA256(canonicalIP + "\x00" + systemUser)[:12])>`, and `command=[redacted]` for `exec` — never plaintext asset/system user (legacy `--server` audit keeps its server ID and plaintext `exec` command); config/query commands (`add`/`remove`/`list`/`vault`/`jumpserver add`/`list`/`remove`/`assets`/`accounts`) are not audited
- **CLI-first**: Usable with or without AI — `ssh-skill exec` works directly in your terminal
- **Local storage**: Configuration and credentials are stored in `~/.ssh-skill/` by default; protect any backups separately

## Install with Claude Code / Codex (recommended)

**你不需要先手动 clone 本仓库，也不应下载全量源码。**

README 只保留最短安装入口与 agent 短提示词；完整安装说明见 [`docs/getting-started.md`](./docs/getting-started.md)。Agent 安装读取独立入口 [`install/PROMPT.md`](./install/PROMPT.md)，raw 地址稳定（agent 每次装都会拉最新版）：

`https://raw.githubusercontent.com/wjy2001/ssh-skill/master/install/PROMPT.md`

这样以后只更新 `install/PROMPT.md` / 安装脚本 / getting-started 即可；用户复制的短提示词不用改。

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

仓库对公众仍可读；约束的是 **agent 安装路径只取 skill、launcher 与当前平台二进制**，不把源码树装进用户机器。

## Manual Installation

若你更想自己装，而不让 agent 装：

```bash
git clone https://github.com/wjy2001/ssh-skill.git
cd ssh-skill

# Linux / macOS
mkdir -p ~/.claude/skills/ssh-skill
cp -r .claude/skills/ssh-skill/SKILL.md .claude/skills/ssh-skill/bin ~/.claude/skills/ssh-skill/

# Windows (PowerShell)
New-Item -ItemType Directory -Force -Path $env:USERPROFILE\.claude\skills\ssh-skill
Copy-Item .claude\skills\ssh-skill\SKILL.md, .claude\skills\ssh-skill\bin $env:USERPROFILE\.claude\skills\ssh-skill\ -Recurse -Force
```

验证安装、从源码构建与首次配置的完整步骤见 [`docs/getting-started.md`](./docs/getting-started.md)。

仓库提供 Windows/Linux/macOS amd64 预编译二进制；本次仅 Windows 实机运行验证，其他平台未实机运行验证。

## Quick Start

```bash
# 1. Initialize the vault (creates ~/.ssh-skill/)
ssh-skill vault init

# 2. Add a server (recommended: read the password from protected stdin or the TTY prompt)
ssh-skill add --id my-server --name "My Server" --host 10.0.0.1 --user root \
  --auth-type password --password-stdin < /path/to/protected.pwd
# Legacy (still works, but exposes the password in argv/history/ps):
# ssh-skill add --id my-server --name "My Server" --host 10.0.0.1 --user root --auth-type password --password <password>

# 3. Execute a command
ssh-skill exec --server my-server --command "uptime"

# 4. Upload a file
ssh-skill upload --server my-server --local ./app.tar.gz --remote /tmp/app.tar.gz

# 5. List all servers
ssh-skill list
```

JumpServer SSH gateway (KoKo, default port 2222; the saved password is the JumpServer login credential, not the asset password):

```bash
# Prefer protected stdin (or omit --password-stdin to be prompted with no echo on a TTY)
ssh-skill add --id jump-web --host jumpserver.example.com \
  --user alice --auth-type password --password-stdin \
  --jumpserver-system-user ops --jumpserver-asset 10.0.0.10 < /path/to/jumpserver-login.pwd

ssh-skill test --server jump-web
ssh-skill exec --server jump-web --command "hostname"
```

Legacy `--password <secret>` still works but leaks via argv/history/`ps`. `list` keeps its legacy columns when no JumpServer entry exists and adds `MODE`/`TARGET` columns when any exists; `test` text/JSON shows `jumpserver` mode and `asset=... system_user=...` without adding them to audit. In JumpServer mode `upload` and `download` return a `config_invalid` unsupported error without dialing; `exec`/`test` require a POSIX sh target shell and are for non-interactive commands. Commands run in a subshell, so `exit`/`exec`, variables, and directory/PATH changes only affect that subshell and the exit code is captured; the wrapper fails if the remote shell itself closes early (e.g. asset/system-user mismatch or login failure), output reading fails, or completion marker parsing fails, and interactive stdin can still time out. If the target shell cannot create its temporary stderr file (both `mktemp` and the noclobber fallback fail), no user command is executed and the client returns `ErrJumpServerPrepare` (`protocol_error`). Session-close and marker-parse errors report only safe metadata (`bytes_read=... markers=...`), never raw PTY output or command output; prepare failure uses fixed safe text, and timeout errors keep the existing exec timeout format. `exec` rejects ASCII C0 controls other than LF and DEL and wrapper lines over the conservative 3584-byte PTY limit before connecting; multi-line commands are supported. The remote stderr temp file is created with `mktemp` (fallback path under `umask 077` + noclobber, `0600`; user commands inherit the original umask) and is cleaned up after the command, but may remain if the session/connection drops early. Direct password login uses only `ssh.Password`; accounts requiring SSO, mandatory MFA/login confirmation (`keyboard-interactive`), or gateways with password auth disabled may still fail locally (no keyboard-interactive/MFA is implemented; a browser connection token only proves the KoKo PTY path, not password direct login). See [`docs/cli-reference.md`](./docs/cli-reference.md).

Independent JumpServer gateway (can run against an existing legacy record via `--from-server`, or add a gateway login; assets/accounts are live and never stored):

```bash
ssh-skill jumpserver add --id gw --host jumpserver.example.com --user alice \
  --auth-type password --password-stdin [--api-url https://jumpserver.example.com]
ssh-skill jumpserver add --id gw --from-server <legacy-jms-id>
ssh-skill jumpserver assets --id gw --search <partial-name-or-ip>
ssh-skill jumpserver accounts --id gw --asset <full-name-or-IP-or-UUID>
ssh-skill jumpserver test --id gw --asset <full-name-or-IP> --user <system-account>
ssh-skill jumpserver exec --id gw --asset <full-name-or-IP> --user <system-account> --command "hostname"
ssh-skill jumpserver list
ssh-skill jumpserver remove --id gw
```

`--from-server` copies the stored gateway login (host/port/user/encrypted password) only; the old single-asset record remains and is not synced. Dynamic `jumpserver test/exec` resolve a unique asset match live on every call and fail on ambiguity without guessing or connecting another asset. Full parameters and limits: [`docs/cli-reference.md`](./docs/cli-reference.md#jumpserver); security boundary: [`docs/security.md`](./docs/security.md#独立-jumpserver-网关的动态目标).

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

`jumpserver test` and `jumpserver exec` accept the same `--connect-timeout` / `--timeout` / `--verbose` / `--json` flags.

SFTP packet size (32KB), per-file concurrency (16) and the 30s stall detector are fixed internal defaults, not flags. The client runs a keepalive watchdog (15s probes, 3 consecutive failures tear the connection down), retries retryable connection failures with exponential backoff (up to 3 attempts, 500ms base, 10s cap, ±25% jitter), and writes transfers to a temporary file that is size-verified and atomically renamed over the destination. Permanent errors and stalls are not retried.

## Claude Code / Codex Integration

推荐分发方式：

1. 用户复制 README **短提示词**（稳定、少改）
2. Agent 读取最新 [`install/PROMPT.md`](./install/PROMPT.md)
3. 只下载 skill + launcher + 当前平台二进制 → 装到全局 skills 目录

安装完成后，直接用自然语言即可，例如：

```text
帮我在 my-server 上检查磁盘使用情况
把 app.tar.gz 上传到生产服务器
列出所有已配置的服务器
```

技能本体位于仓库 `.claude/skills/ssh-skill/`（`SKILL.md` + 预编译 `bin/`）。全局安装后，Claude Code / 兼容 skill 机制的 agent 在处理 SSH 任务时应优先走该技能。

## Security Model

- **Threat model**: Defends against passive credential leakage (environment variables, chat history, plaintext config files) and AI hallucination attacks (connecting to unauthorized servers). Regular servers and legacy single-asset JumpServer entries require pre-configured vault records; independent JumpServer gateways authorize assets live through KoKo on each command without storing assets or accounts. Host keys use TOFU: the first connection auto-trusts and pins the key to `~/.ssh-skill/servers.json.age.known_hosts` (direct, bastion and JumpServer gateway hosts), and a later key change is rejected with `host_key_mismatch`. A MITM on the very first connection is not prevented (verify the fingerprint out of band), and neither is an active attack where an attacker reads the vault key file via Bash. See [`docs/security.md`](./docs/security.md) for the full model.
- **Encryption**: AES-256-GCM. A random 32-byte vault key is generated on first run; Argon2id (time=3, memory=64MB, threads=4) stretches that key with a per-encryption salt. This is not an end-user passphrase KDF. Encryption covers vault fields only: private key files are not encrypted or copied by ssh-skill (the key path is stored as plaintext inside the encrypted vault), agent auth stores no password, and anyone who can read `.vault-key` and the vault as the same user can decrypt it. Both JumpServer modes store the JumpServer login password, not the target asset password; independent gateways never store assets or accounts.
- **Password entry**: Prefer `--password-stdin` (scripted) or the TTY prompt (no echo, stderr prompt); never put passwords in command lines, logs, chats, or audit files. `--password` remains compatible for `add` but can appear in argv, shell history, and `ps`; automated input should use a protected stdin file (0600) or a secret manager pipe. `jumpserver add` accepts password input via `--password-stdin` or the TTY no-echo prompt.
- **Storage**: New files in `~/.ssh-skill/`, including the vault, audit log, and TOFU `servers.json.age.known_hosts`, request 0600 permissions where supported; existing permissions are not reset. On Windows, access depends on ACLs, including directory inheritance for new files. Vault writes directly overwrite the file and interruption can corrupt it; serialize first use and vault reads and writes, and back up the matching key and vault. Existing ciphertext and keys remain compatible; special file metadata has no additional protection. Shared config directories must upgrade all binaries/skills together: older binaries do not know the `jumpserver`/`jumpservers` fields and silently drop them when they save the vault (back up `.vault-key` and `servers.json.age` first; read-only commands do not write; no vault migration code). See [`docs/security.md`](./docs/security.md).
- **Audit**: `exec`, `upload`, `download`, and `test` (including independent-gateway `jumpserver test`/`jumpserver exec`) are logged with `action`, `server_id`, `server_host`, duration, `error_kind`, `error_message`, and `retry_count` (plus `command`/`exit_code` for exec and `path` for transfers). Legacy `--server`/single-asset JumpServer audit keeps its server ID and plaintext `exec` command (legacy JumpServer still omits `asset`/`system_user`/`mode`). Dynamic `jumpserver test`/`exec` write only after execution begins with actions `test`/`exec`, `server_id=jumpserver:<gatewayID>:<hex(SHA256(canonicalIP + "\x00" + systemUser)[:12])>`, and `command=[redacted]` for `exec`, never logging plaintext asset or system user. JumpServer session-close/parse errors contain only safe metadata (never raw PTY output; prepare failure uses fixed safe text; timeout errors follow the existing exec format). Config and query commands (`add`/`remove`/`list`/`vault`/`jumpserver add`/`list`/`remove`/`assets`/`accounts`) are not audited. See [`docs/security.md`](./docs/security.md#审计日志).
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
| `ssh-skill jumpserver ...` | Manage JumpServer gateways and run dynamic assets/accounts/test/exec (see [`docs/cli-reference.md`](./docs/cli-reference.md#jumpserver)) |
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
├── .agents/skills/ssh-skill/       # Codex skill distribution (mirrors .claude)
├── install/                        # Agent installation prompt (PROMPT.md)
├── scripts/                      # Cross-platform build scripts (build.sh, build.ps1)
└── docs/                         # Project documentation
```

## Requirements

- Go 1.18+
- Target servers must run standard OpenSSH

## License

[Project License]
