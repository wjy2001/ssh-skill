---
name: ssh-skill
description: |
  Secure SSH remote server operations through the platform-specific ssh-skill CLI
  entrypoint: `${CLAUDE_SKILL_DIR}\bin\ssh-skill-windows-amd64.exe` in Windows
  PowerShell/cmd, `${CLAUDE_SKILL_DIR}/bin/ssh-skill` in Linux/macOS/Git Bash.
  Execute commands, upload/download files, and manage server configurations with
  encrypted credential storage. When invoked through this skill or controlled Bash,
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

Use `<entrypoint>` to operate on remote servers via SSH. All server credentials are stored locally
in an encrypted vault (`~/.ssh-skill/servers.json.age`).

## Safety Rules

1. **Approval required (skill context)**: When this skill or controlled Bash invokes `<entrypoint>`, Claude Code's permission dialog gates approval. Running the bare `ssh-skill` binary outside Claude Code has no approval gate.
2. **Server must be pre-configured**: You cannot connect to a server that hasn't been added via `<entrypoint> add`.
3. **Credentials never leave the machine**: All passwords are AES-256-GCM encrypted on disk.
4. **Audit trail**: `exec`, `upload`, `download`, and `test` each append a JSONL record to `~/.ssh-skill/audit.log` with `action`, `server_id`, `duration_ms`, `error_kind`, `error_message`, and `retry_count`. Config commands (`add`/`remove`/`list`/`vault`) are not audited.
5. **Host key pinning (TOFU)**: The first connection auto-trusts and pins the host key to `~/.ssh-skill/servers.json.age.known_hosts` (direct and bastion hosts). A later key change is rejected with `host_key_mismatch`; never bypass it without verifying the new fingerprint out of band.
6. **`--help` is read-only**: every command accepts `-h`/`--help`; it prints usage and exits 0 without touching the vault, the key or the network (`vault init --help` never initializes). An unknown flag or extra argument exits non-zero without running the command.

## Diagnostic Rules

1. **`<entrypoint> test` first**: Always start diagnosis with `<entrypoint> test --server <id>`. It exercises the exact same auth, encryption, and SSH stack as `<entrypoint> exec`, so it's the single source of truth for connectivity.
2. **Auxiliary tools only after `<entrypoint>` fails**: If `<entrypoint> test` fails, then use `ping`, `nslookup`, or other shell tools to narrow down the cause (network vs. auth vs. server-side issue). But never use them to *overrule* a successful `<entrypoint> test`.
3. **Read the stage before changing timeouts**: Add `--verbose` to see whether dial, kex, auth, or session dominates, and `--json` to read `error_kind`. `host_key_mismatch` is a security signal, not a network fault — stop and verify the server's new fingerprint instead of retrying.

## Weak-Network Tuning

`exec`, `test`, `upload`, and `download` each register their own flags (there is no global flag set):

| Flag | Default | Use |
|------|---------|-----|
| `--connect-timeout <sec>` | 30 | Dial + handshake per attempt; `0` falls back to 30s |
| `--timeout <sec>` | exec 30, others 0 | exec: whole session (dial + handshake + command); `0` = no total session timeout |
| `--verbose` | off | Print one stage-timing line to stderr |
| `--json` | off | Print one JSON object to stdout (`ok`, `error`, `error_kind`, `diagnostics`, `result`) |

SFTP packet size (32KB), per-file concurrency (16) and the 30s stall detector are fixed internal defaults, not flags.

```bash
<entrypoint> test --server prod-web --verbose
<entrypoint> exec --server prod-web --command "uptime" --json
<entrypoint> upload --server prod-web --local ./big.iso --remote /opt/big.iso --connect-timeout 60 --timeout 1800
```

Keepalive probes run every 15s and tear the connection down after 3 consecutive failures. Retryable connection failures use exponential backoff (up to 3 attempts: initial + 2 retries, 500ms base, 10s cap, ±25% jitter). Transfers retry the whole file for up to the same 3 attempts and report the real `attempt N/M`; each attempt writes a temporary file that is size-verified and atomically renamed over the destination. Permanent errors and stalls are not retried.

## Workflow

### First-time setup

Serialize first use and vault reads and writes for a shared configuration directory: commands that load configuration can create the first key, and vault updates directly overwrite the file. Interrupted writes can corrupt it. Before changing an existing vault, back up the matching `.vault-key` and `servers.json.age` outside the repository, with access limited to trusted users; do not upload them or put them in chat. New files' access on Windows depends on directory ACLs; existing permissions are not reset.

```bash
<entrypoint> vault init
```

### Add a server

```bash
# Password authentication
<entrypoint> add --id prod-web --name "Production Web" --host 10.0.1.100 --user deploy --auth-type password --password <password>

# Key authentication
<entrypoint> add --id prod-web --name "Production Web" --host 10.0.1.100 --user deploy --auth-type key --key-path ~/.ssh/prod_ed25519

# SSH agent authentication
<entrypoint> add --id prod-web --name "Production Web" --host 10.0.1.100 --user deploy --auth-type agent
```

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

### Remove a server

```bash
<entrypoint> remove --id prod-web
```

## When to Use

- Execute commands on remote Linux servers
- Upload or download files
- Check server status (uptime, disk, memory, services)
- Deploy applications or configurations
- Inspect logs on remote servers

## When NOT to Use

- Interactive terminal sessions (vim, top, htop) — <entrypoint> is for non-interactive commands only
- Servers not pre-configured in the vault
- Operations requiring real-time streaming output

## Troubleshooting

| Symptom | Likely Cause | Fix |
|---------|-------------|-----|
| `server 'X' not found` | Server not added to vault | Run `<entrypoint> add` first |
| `connection failed` | Wrong host/port or network issue | Verify with `<entrypoint> test` |
| `host_key_mismatch` | Host key changed (server reinstall/rotation, or MITM) | Verify the new fingerprint out of band, then remove the stale entry from `~/.ssh-skill/servers.json.age.known_hosts` and reconnect |
| `network_timeout` or a stalled transfer | Lossy or silent link | Inspect `--verbose` stage timings and raise `--connect-timeout` / `--timeout`; a transfer stalled for 30s with no progress is not retried |
| `attempt N/M` in a transfer error | Transfer retried and still failed | Check `error_kind`; permanent errors (missing file, permission denied, size mismatch) are not worth retrying |
| `vault: decryption failed` | Vault corrupted or key missing, changed, or mismatched | Preserve the files and restore a matching key and vault backup; `vault init` cannot recover them |
| `no valid authentication method` | Missing or wrong auth config | Re-add server with correct auth type |
