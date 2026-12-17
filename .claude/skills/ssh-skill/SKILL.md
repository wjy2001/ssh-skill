---
name: ssh-skill
description: |
  Secure SSH remote server operations through the platform-specific ssh-skill CLI
  entrypoint: `${CLAUDE_SKILL_DIR}\bin\ssh-skill-windows-amd64.exe` in Windows
  PowerShell/cmd, `${CLAUDE_SKILL_DIR}/bin/ssh-skill` in Linux/macOS/Git Bash.
  Execute commands, upload/download files, manage server configurations, and query
  or run commands through configured JumpServer gateways with encrypted credential
  storage. When invoked through this skill or controlled Bash,
  Claude Code's permission dialog gates approval; the bare ssh-skill binary has no
  built-in approval gate.
---

# SSH Remote Operations

## Platform Entrypoint (read first)

`bin/ssh-skill` is a POSIX bash launcher, not a Windows executable.

| Shell | Entry |
|-------|-------|
| Linux / macOS (amd64 prebuilt, or source-built) | `${CLAUDE_SKILL_DIR}/bin/ssh-skill` |
| Git Bash on Windows (uses the Windows binary) | `${CLAUDE_SKILL_DIR}/bin/ssh-skill` |
| Windows PowerShell | `${CLAUDE_SKILL_DIR}\bin\ssh-skill-windows-amd64.exe` |
| Windows cmd | `${CLAUDE_SKILL_DIR}\bin\ssh-skill-windows-amd64.exe` |

PowerShell needs its call operator before a quoted path: `& "${CLAUDE_SKILL_DIR}\bin\ssh-skill-windows-amd64.exe" list`.
cmd uses the quoted path directly: `"${CLAUDE_SKILL_DIR}\bin\ssh-skill-windows-amd64.exe" list`.

On Windows PowerShell/cmd, never invoke the extensionless `bin/ssh-skill`: Windows treats
it as a document and opens the "choose an app" dialog. Every command below writes
`<entrypoint>` where the current shell's entry above goes. `<entrypoint>` is a non-literal
placeholder: resolve it to the entry path above (expanding the skill directory to its
absolute path for the current host) before running a command; do not pass the literal
text `<entrypoint>` to a shell.

WSL uses a Linux userspace and needs `ssh-skill-linux-amd64`; the Windows installer
does not install that binary, so WSL is not covered by the default Windows install.

Prebuilt binaries are amd64 only. On ARM64, build from source and invoke the resulting
`ssh-skill-<os>-arm64[.exe]` binary directly; the `bin/ssh-skill` launcher selects the
amd64 names and cannot choose an arm64 binary.

Bundled amd64 prebuilt binaries cover Windows, Linux and macOS. The independent
`jumpserver` gateway commands were run-tested on Windows only; the other platforms
were not run-tested.

Use `<entrypoint>` to operate on remote servers via SSH. All server credentials are stored locally
in an encrypted vault (`~/.ssh-skill/servers.json.age`).

## Safety Rules

1. **Approval required (skill context)**: When this skill or controlled Bash invokes `<entrypoint>`, Claude Code's permission dialog gates approval. Running the bare `ssh-skill` binary outside Claude Code has no approval gate.
2. **Targets and credentials**: Regular servers and legacy single-asset JumpServer entries must be added before `<entrypoint> --server`/`exec --server`/`test --server` can use them. Independent JumpServer gateways are added once with `<entrypoint> jumpserver add`; their assets and accounts are authorized live by JumpServer on each command and never stored in the vault—ask the user when target or system account details are missing or ambiguous, and never guess. Prefer `--password-stdin` (protected stdin file or secret-manager pipe; no echo on a TTY) or the TTY no-echo prompt for password auth; do not put passwords in argv, logs, or chat. `add` help/errors/outputs/logs never contain the password; temporary stdin byte slices are zeroed best-effort (legacy `--password` argv cannot be).
3. **Credentials never leave the machine**: All password fields stored in the vault are AES-256-GCM encrypted on disk. Encryption covers vault fields only: private key files are not encrypted or copied by ssh-skill (the key path is stored as plaintext inside the encrypted vault), agent auth stores no password, and anyone who can read `.vault-key` and `servers.json.age` as the same user can decrypt them. For both JumpServer modes the vault stores the JumpServer login credential, not the target asset password; independent gateways never store assets or accounts. Never ask users to paste passwords into chat/logs or pass them on command lines; prefer `<entrypoint> add ... --password-stdin` (protected stdin file or secret manager pipe; no echo on a TTY) or the interactive no-echo prompt (the same input options apply to `jumpserver add`). Legacy `--password` still works for `add` but leaks via argv, shell history, and `ps`.
4. **Legacy single-asset JumpServer mode**: If the server was added with `--jumpserver-asset` and `--jumpserver-system-user`, `<entrypoint> exec` and `<entrypoint> test` use the JumpServer (KoKo) SSH gateway's PTY shell; the vault stores the JumpServer login credential, not the target asset password. Direct password login currently uses only `ssh.Password`; accounts requiring SSO, mandatory MFA/login confirmation (`keyboard-interactive`), or gateways with password auth disabled may fail (no keyboard-interactive/MFA support; a browser connection token only proves the KoKo PTY path, not password direct login —ask the user to verify privately, do not guess). `upload` and `download` are not supported in this mode and fail without connecting. The target shell must be POSIX sh (`eval`/`mktemp`/`cat`/`rm` support); commands must be non-interactive (interactive stdin can time out). `exec` rejects ASCII C0 controls other than LF (including Tab, CR, ETX, EOT, ESC) and DEL (0x7F), and rejects any generated wrapper physical line over the conservative 3584-byte PTY limit before connecting (`config_invalid`, no connection, no claim of 4KiB+ single-line support); multi-line commands are supported. Commands run in a subshell, so `exit`/`exec`, variables, and directory/PATH changes only affect that subshell and the exit code is captured. The wrapper prepares a remote stderr temp file via `mktemp` (fallback path under `umask 077` + noclobber, `0600`; user commands inherit the original umask); if both fail it does **not** execute the user command and returns `ErrJumpServerPrepare` (`protocol_error`). Session close/parse failures return `ErrSessionClosed` (`protocol_error`) with only safe metadata (`bytes_read=... markers=...`); errors, diagnostics, JSON, and `audit.log` never include raw PTY output or command output. The temp file is cleaned up after the command but may remain if the session/connection drops early. `test` probes the asset shell with `:`, uses `--timeout > 0` as the total connect+probe budget, uses a fixed default 30s probe cap after connect when `--timeout 0`, and keeps `--connect-timeout` per connection attempt; timeouts are `network_timeout`.
5. **Independent JumpServer gateways (`jumpserver` commands)**: `<entrypoint> jumpserver add/list/remove` manage local gateway logins separately from `--server` entries; ordinary `list` still shows only server entries (including legacy single-asset JumpServer servers) and never independent gateways. Gateways default to KoKo port `2222`, use password authentication with a plain JumpServer login user (not a composite `user@system@asset`), and may store an optional same-host trusted HTTPS `--api-url` specified only on `jumpserver add`. `jumpserver add --from-server <legacy-jms-id>` copies the stored KoKo host/port, login user, and encrypted password from an existing password-authenticated single-asset JumpServer server; the old server stays unchanged and the two are not synced. `jumpserver assets --id <gw> [--search <partial name or IP>]` logs in to KoKo as the configured SSH user for a read-only menu query across all pages; only asset name and IP are surfaced, `--search` matches a name or IP substring case-insensitively, no asset is selected, and nothing is written to the vault or disk. `jumpserver accounts --id <gw> --asset <full name, IP, or UUID>` requires the gateway's same-host trusted HTTPS `--api-url` and uses the JumpServer v2.28 current-user authorization API; it does not support MFA, never selects an asset or triggers auto-login, and returns only SSH accounts whose actions include `connect` or `all` (projection: ID/name/username/protocol). `jumpserver test/exec --id <gw> --asset <full exact name or IP> --user <explicit system user>` queries KoKo live on every call, requires one unique asset match, then connects by resolved IP as that user; KoKo verifies the account's permission. `--api-url` is not needed for `assets`/`test`/`exec`. Do not guess between ambiguous matches, switch connection paths, or auto-connect another asset. If the user has already explicitly specified the target asset and system account, proceed without re-confirming; ask the user first only when the target or permission identity is unclear, and do not perform exploratory trial logins. SSH login identities can have different asset permissions. These dynamic commands keep the legacy JumpServer limits (POSIX sh target, non-interactive commands, C0/DEL and 3584-byte wrapper-line checks, no upload/download). `assets`/`test`/`exec` accept `--json`/`--verbose`/`--timeout`/`--connect-timeout`: a positive `--timeout` is the whole budget including asset discovery; discovery runs once, is bounded to 30 seconds, and expires before execution if its budget is spent; `--timeout 0` still caps discovery at 30s (`assets` default 30, `test` default 0, `exec` default 30).
6. **Audit trail**: `exec`, `upload`, `download`, and `test` each append a JSONL record to `~/.ssh-skill/audit.log` with `action`, `server_id`, `duration_ms`, `error_kind`, `error_message`, and `retry_count`. Legacy `--server`/single-asset JumpServer audit keeps its server ID and `exec` plaintext command. Independent `jumpserver test`/`exec` write an entry only after execution begins (not after discovery/resolution failure), keep actions `test`/`exec`, set `server_id=jumpserver:<gatewayID>:<hex(SHA256(canonicalIP + "\x00" + systemUser)[:12])>` (canonical IP is `net.IP.String()`), set executable `command` to `[redacted]`, and never record plaintext asset or system user. JumpServer session-close/parse errors contain only safe metadata (`bytes_read=... markers=...`, never raw PTY output/password); prepare failure uses fixed safe text and timeout errors follow the existing exec format. Config and query commands (`add`/`remove`/`list`/`vault`, `jumpserver add`/`list`/`remove`/`assets`/`accounts`) are not audited.
7. **Host key pinning (TOFU)**: The first connection auto-trusts and pins the host key to `~/.ssh-skill/servers.json.age.known_hosts` (direct, bastion, legacy JumpServer and independent JumpServer gateway hosts). A later key change is rejected with `host_key_mismatch`; never bypass it without verifying the new fingerprint out of band.
8. **`--help` is read-only**: every command (including each `jumpserver` subcommand) accepts `-h`/`--help`; it prints usage and exits 0 without touching the vault, the key or the network (`vault init --help` never initializes). An unknown flag or extra argument exits non-zero without running the command.
9. **Shared config directory compatibility**: older binaries/skills do not recognize the `jumpserver` or `jumpservers` fields; if they save the vault (`add`/`remove`/`vault init` etc.) they re-encrypt with the old structure and silently drop JumpServer gateway fields. Upgrade all binaries/skills sharing `~/.ssh-skill` (or a custom config dir) together; back up `.vault-key` and `servers.json.age` before changes; old-binary read-only commands do not write. No vault migration/conversion code is provided.

## Diagnostic Rules

1. **`<entrypoint> test` first**: Start diagnosis with `<entrypoint> test --server <id>` for a configured server or legacy single-asset JumpServer entry, or `<entrypoint> jumpserver test --id <gateway> --asset <unique name or IP> --user <system user>` for an independent gateway. Both exercise the same auth, encryption, and SSH/session stack as their matching `exec` command, so they are the single source of truth for connectivity.
2. **Auxiliary tools only after `<entrypoint>` fails**: If `<entrypoint> test` fails, then use `ping`, `nslookup`, or other shell tools to narrow down the cause (network vs. auth vs. server-side issue). But never use them to *overrule* a successful `<entrypoint> test`.
3. **Read the stage before changing timeouts**: Add `--verbose` to see whether dial, kex, auth, or session dominates, and `--json` to read `error_kind`. `host_key_mismatch` is a security signal, not a network fault —stop and verify the server's new fingerprint instead of retrying.

## Weak-Network Tuning

`exec`, `test`, `upload`, and `download` each register their own flags (there is no global flag set):

| Flag | Default | Use |
|------|---------|-----|
| `--connect-timeout <sec>` | 30 | Dial + handshake per attempt; `0` falls back to 30s |
| `--timeout <sec>` | exec 30, others 0 | exec: whole session (dial + handshake + command); `0` = no total session timeout |
| `--verbose` | off | Print one stage-timing line to stderr |
| `--json` | off | Print one JSON object to stdout (`ok`, `error`, `error_kind`, `diagnostics`, `result`) |

`jumpserver assets`/`test`/`exec` accept the same `--connect-timeout`/`--timeout`/`--verbose`/`--json` flags; a positive `--timeout` covers discovery plus the operation, and discovery is single-attempt and capped at 30 seconds. `jumpserver test` keeps the existing PTY probe timeout behavior.

SFTP packet size (32KB), per-file concurrency (16) and the 30s stall detector are fixed internal defaults, not flags.

```bash
<entrypoint> test --server prod-web --verbose
<entrypoint> exec --server prod-web --command "uptime" --json
<entrypoint> upload --server prod-web --local ./big.iso --remote /opt/big.iso --connect-timeout 60 --timeout 1800
```

Keepalive probes run every 15s and tear the connection down after 3 consecutive failures. Retryable connection failures use exponential backoff (up to 3 attempts: initial + 2 retries, 500ms base, 10s cap, ±25% jitter). Transfers retry the whole file for up to the same 3 attempts and report the real `attempt N/M`; each attempt writes a temporary file that is size-verified and atomically renamed over the destination. Permanent errors and stalls are not retried.

## Workflow

### First-time setup

Serialize first use and vault reads and writes for a shared configuration directory: commands that load configuration can create the first key, and vault updates directly overwrite the file. Interrupted writes can corrupt it. Before changing an existing vault, back up the matching `.vault-key` and `servers.json.age` outside the repository, with access limited to trusted users; do not upload them or put them in chat. New files' access on Windows depends on directory ACLs; existing permissions are not reset. Keep every binary/skill sharing a config directory in sync: older binaries do not know the `jumpserver` or `jumpservers` fields and silently drop them when they save the vault (`add`/`remove`/`vault init`/`jumpserver add`/`jumpserver remove`); read-only commands do not write. No vault migration code exists.

```bash
<entrypoint> vault init
```

### Add a server

```bash
# Password authentication
# Recommended for automation: protected stdin file (0600) or secret-manager pipe; no password in argv/logs
<entrypoint> add --id prod-web --name "Production Web" --host 10.0.1.100 --user deploy --auth-type password --password-stdin < /path/to/prod-web.pwd
# Or on an interactive terminal, omit --password-stdin/--password to get a no-echo stderr prompt
# Legacy --password <secret> still works, but exposes the password in argv/history/ps

# Key authentication (privkey file itself is not encrypted/copied; only its path is stored in the encrypted vault)
<entrypoint> add --id prod-web --name "Production Web" --host 10.0.1.100 --user deploy --auth-type key --key-path ~/.ssh/prod_ed25519

# SSH agent authentication (no password stored)
<entrypoint> add --id prod-web --name "Production Web" --host 10.0.1.100 --user deploy --auth-type agent

# JumpServer SSH gateway (KoKo default port 2222; --host/--user/--auth-* are the JumpServer login)
# The vault stores the JumpServer login password, not the target asset password.
<entrypoint> add --id jump-web --name "JumpServer Web" --host jumpserver.example.com \
  --user alice --auth-type password --password-stdin \
  --jumpserver-system-user ops --jumpserver-asset 10.0.0.10 < /path/to/jumpserver-login.pwd
```

`--password-stdin` conflicts with `--password`, is only valid with `--auth-type password`, strips one trailing `\n`/`\r\n`, rejects empty input, and emits no prompt/echo on a non-TTY (TTY uses no-echo `x/term` reading with the prompt on stderr). With `--auth-type password` and neither flag, a TTY gets a no-echo prompt while a non-TTY keeps the old error `--password is required for auth-type=password`. Legacy `--password` remains compatible.

### List configured servers

```bash
<entrypoint> list
```

### Execute a command

```bash
<entrypoint> exec --server prod-web --command "uptime"
<entrypoint> exec --server prod-web --command "df -h"
<entrypoint> exec --server prod-web --command "systemctl status nginx" --timeout 10
```

### Upload/download files

```bash
<entrypoint> upload --server prod-web --local ./app.tar.gz --remote /tmp/app.tar.gz
<entrypoint> download --server prod-web --remote /var/log/nginx/access.log --local ./access.log
```

### Test connection

```bash
<entrypoint> test --server prod-web
```

JumpServer gateway entries can use `exec`/`test` the same way; `test` probes the asset shell with `:` through the same PTY marker path (`--timeout > 0` is the total connect+probe budget; `--timeout 0` still caps the post-connect probe at a fixed default 30s; `--connect-timeout` stays per connection attempt). `list` keeps its legacy columns when no JumpServer entry exists and adds `MODE`/`TARGET` columns when any exists; `test` text/JSON shows the jumpserver mode and `asset=... system_user=...`; audit records keep existing fields only (gateway `server_host`, no asset/system_user/mode, no password/raw PTY output). `upload`/`download` are not supported for JumpServer entries and fail with `config_invalid`. Direct password login uses only `ssh.Password`; SSO/MFA (`keyboard-interactive`) or password-disabled gateways may fail.

### Independent JumpServer gateway (dynamic targets)

```bash
<entrypoint> jumpserver add --id gw --host jumpserver.example.com --user alice \
  --auth-type password --password-stdin [--api-url https://jumpserver.example.com]
<entrypoint> jumpserver add --id gw --from-server <legacy-jms-id> [--api-url https://jumpserver.example.com]
<entrypoint> jumpserver list
<entrypoint> jumpserver assets --id gw --search <partial-name-or-ip>
<entrypoint> jumpserver accounts --id gw --asset <full-name-or-IP-or-UUID>
<entrypoint> jumpserver test --id gw --asset <full-name-or-IP> --user <system-user>
<entrypoint> jumpserver exec --id gw --asset <full-name-or-IP> --user <system-user> --command "hostname"
<entrypoint> jumpserver remove --id gw
```

`--from-server` copies the stored gateway login (host/port/user/encrypted password) from a legacy single-asset JumpServer record; the old record remains and is not synced. Independent gateways are separate from `--server` entries and absent from `list`. Asset/account results are live and never persisted; ambiguous or missing targets fail instead of guessing or switching paths (see Safety Rule 5).

### Remove a server

```bash
<entrypoint> remove --id prod-web
```

## When to Use

- Execute commands on remote Linux servers
- Query assets/accounts or execute commands through a configured JumpServer gateway
- Upload or download files
- Check server status (uptime, disk, memory, services)
- Deploy applications or configurations
- Inspect logs on remote servers

## When NOT to Use

- Interactive terminal sessions (vim, top, htop) —<entrypoint> is for non-interactive commands only
- Servers not pre-configured in the vault (ordinary `--server` entries; independent JumpServer targets are resolved live through a configured gateway)
- Operations requiring real-time streaming output

## Troubleshooting

| Symptom | Likely Cause | Fix |
|---------|-------------|-----|
| `server 'X' not found` | Server not added to vault, or an independent gateway ID was used with `--server` | Run `<entrypoint> add` for servers; use `<entrypoint> jumpserver ...` for gateways |
| JumpServer target/account error | Asset name/IP not unique, missing `--user`, ambiguous KoKo match, or `accounts` lacks same-host trusted HTTPS `--api-url` / needs unsupported MFA | Use the exact full name or IP from `jumpserver assets`; for `accounts` use a gateway with `--api-url` and a full name/IP/UUID; ask the user only when target or identity is unclear; never do exploratory trial logins |
| `connection failed` | Wrong host/port or network issue | Verify with `<entrypoint> test` |
| `host_key_mismatch` | Host key changed (server reinstall/rotation, or MITM) | Verify the new fingerprint out of band, then remove the stale entry from `~/.ssh-skill/servers.json.age.known_hosts` and reconnect |
| `network_timeout` or a stalled transfer | Lossy or silent link | Inspect `--verbose` stage timings and raise `--connect-timeout` / `--timeout`; a transfer stalled for 30s with no progress is not retried |
| `attempt N/M` in a transfer error | Transfer retried and still failed | Check `error_kind`; permanent errors (missing file, permission denied, size mismatch) are not worth retrying |
| `vault: decryption failed` | Vault corrupted or key missing, changed, or mismatched | Preserve the files and restore a matching key and vault backup; `vault init` cannot recover them |
| `no valid authentication method` | Missing or wrong auth config | Re-add server with correct auth type |
