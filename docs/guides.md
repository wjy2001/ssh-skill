---
title: 操作指南
description: ssh-skill 的 Claude Code 集成、部署、CI/CD 和排错指南
doc_type: how-to
last_updated: 2026-12-17
audience: [日常使用者, DevOps, 维护者]
---

# 操作指南

日常使用中的常见任务和问题解决。

## Claude Code / Codex 集成

### 推荐：短提示词 + PROMPT.md（无需 clone，不拉全量）

分发主路径：

1. 打开 <https://github.com/wjy2001/ssh-skill>
2. 复制 README 中的**短提示词**（几乎不变）
3. Agent 去读取独立的安装入口：
   [`install/PROMPT.md`](../install/PROMPT.md)
   raw：`https://raw.githubusercontent.com/wjy2001/ssh-skill/master/install/PROMPT.md`
4. 或由用户/agent 直接跑最小安装脚本：
   - Linux / macOS: `curl -fsSL https://raw.githubusercontent.com/wjy2001/ssh-skill/master/scripts/install-skill.sh | bash`
   - Windows: `irm https://raw.githubusercontent.com/wjy2001/ssh-skill/master/scripts/install-skill.ps1 | iex`

安装结果只应包含 `SKILL.md` + launcher `bin/ssh-skill` + **当前平台**二进制。
**禁止** agent 为安装目的执行 `git clone` / 下载 zipball / 拉取 `go/` 等全量树。

用户复制的短提示词不用随安装细节变更而更新；改 `install/PROMPT.md` / `scripts/install-skill.*` 即可实时生效。
详见 [`README.md`](../README.md) 与 [`getting-started.md`](./getting-started.md)。仓库提供 Windows/Linux/macOS amd64 预编译二进制；本次仅 Windows 实机运行验证，其他平台未实机运行验证。

全局落点：

- Linux / macOS: `~/.claude/skills/ssh-skill/`
- Windows: `%USERPROFILE%\.claude\skills\ssh-skill\`

### 手动安装技能

若你已 clone 仓库，将 `ssh-skill` 安装到全局 skills 目录时，**必须同时复制** `SKILL.md` 与 `bin/`。完整命令与平台差异见 [`getting-started.md` 的「手动安装（可选）」](./getting-started.md)。

只复制 `SKILL.md` 而不带 `bin/` 时，技能无法调用 `ssh-skill`。Claude Code 会在你请求 SSH 操作时加载该技能。

### 使用方式

安装后，直接用自然语言请求：

```
> 帮我在 my-server 上检查磁盘使用情况
> 把 app.tar.gz 上传到生产服务器
> 列出所有已配置的服务器
```

Claude Code 会通过技能 / 受控 Bash 调用 `ssh-skill` CLI；此时由 **Claude Code 的权限策略** 弹出审批对话框。

### 安全规则

技能与 CLI 相关的安全约束：

1. **审批要求**：审批仅在通过 Claude Code skill / 受控 Bash 调用时由平台策略触发；**裸 `ssh-skill` 二进制本身没有内置审批门**。
2. **目标与授权**：普通服务器与旧单资产 JumpServer 必须通过 `ssh-skill add` 预配置；独立 JumpServer 网关通过 `ssh-skill jumpserver add` 配置一次（`--api-url` 只在 `add` 指定；`accounts` 需网关配置该同主机受信 HTTPS 地址，支持完整名称/IP/UUID，只返回有 `connect`/`all` 权限的 SSH 账号），每次 `assets`/`test`/`exec`/`accounts` 由 JumpServer/KoKo 实时授权，资产与账号不写入 Vault；用户已明确指定目标身份时无需反复确认，目标或权限身份不清时先询问，不猜测、不切换路径、不自动连接其他资产、不探测性试登。
3. **凭证不离开本机**：密码等敏感字段经 AES-256-GCM 加密后落盘（详见 [`security.md`](./security.md)）。独立网关只保存登录凭据（及可选同主机受信 HTTPS `--api-url`），`--from-server` 复制旧单资产记录的 KoKo 地址/端口、登录用户与加密密码字段，旧记录保留且不自动同步。
4. **审计追踪**：`exec` / `upload` / `download` / `test` 都会写 `~/.ssh-skill/audit.log`（含 `action`、`error_kind`、`error_message`、`retry_count`）；独立网关的 `jumpserver test`/`jumpserver exec` 进入执行后才写并使用 `test`/`exec` 动作，`server_id` 为 `jumpserver:<gatewayID>:<hex(SHA256(canonicalIP + "\x00" + systemUser)[:12])>`，exec 的 `command` 固定 `[redacted]`，不记录明文资产或系统用户；旧 `--server`/旧单资产入口保持服务器 ID 与明文命令。`add` / `remove` / `list` / `vault init` / `jumpserver add` / `jumpserver list` / `jumpserver remove` / `jumpserver assets` / `jumpserver accounts` 不写审计。

### 诊断规则

1. **`ssh-skill test` 优先**：诊断普通服务器或旧单资产 JumpServer 问题时，先用 `ssh-skill test --server <id>`；诊断独立网关目标时，先用 `ssh-skill jumpserver test --id <gateway> --asset <唯一完整名称或IP> --user <系统账号>`。它们分别使用与对应 `exec` 相同的认证、加密和 SSH/会话协议栈。
2. **辅助工具仅在 `ssh-skill` 失败后使用**：`ssh-skill test` 失败后，才用 `ping`、`nslookup` 等工具缩小原因范围（网络 vs 认证 vs 服务端）。但绝不用它们推翻一次成功的 `ssh-skill test`。

## 部署

### 本地开发环境

构建当前平台与手动交叉编译的命令见 [`getting-started.md` 的「从源码构建（可选）」](./getting-started.md)。

### 生产服务器

`ssh-skill` 是单一静态二进制，部署只需复制文件：

```bash
# 在仓库根目录的构建机上
(cd go && GOOS=linux GOARCH=amd64 go build -o ../ssh-skill ./cmd/ssh-skill/)

# 复制到目标服务器
scp ssh-skill user@server:/usr/local/bin/
ssh user@server chmod +x /usr/local/bin/ssh-skill
```

### 与 CI/CD 集成

在 CI 环境中使用 `ssh-skill` 时，注意凭证管理：

```yaml
# GitHub Actions 示例
- name: Deploy via SSH
  run: |
    ssh-skill vault init
    ssh-skill add --id prod --name "Production" \
      --host ${{ secrets.SSH_HOST }} \
      --user ${{ secrets.SSH_USER }} \
      --auth-type key \
      --key-path <(echo "${{ secrets.SSH_KEY }}")
    ssh-skill exec --server prod --command "docker-compose up -d"
```

> 密钥应通过 CI secrets 注入，而非硬编码或存储在仓库中。CI 中通常直接跑裸二进制，**不会**出现 Claude Code 审批对话框。

### 自定义配置目录

默认配置目录是 `~/.ssh-skill/`。可通过环境变量覆盖：

```bash
export SSH_SKILL_CONFIG_DIR=/opt/ssh-skill-config
ssh-skill vault init
```

这在容器环境或多用户共享主机上特别有用。

## 构建与测试

### 构建

推荐使用构建脚本（输出带 `<os>-<arch>` 后缀，不会覆盖 `bin/ssh-skill` launcher）。完整命令与手动交叉编译示例见 [`getting-started.md` 的「从源码构建（可选）」](./getting-started.md)。

### 运行测试

```bash
cd go
go test ./... -v                   # 所有测试
go test ./internal/vault/... -v    # 仅 vault 测试
go test ./internal/ssh/... -v      # 仅 SSH 测试
go test ./internal/audit/... -v    # 仅审计测试
```

### 代码质量

```bash
cd go
go vet ./...                       # 静态分析
go build -o ../.claude/skills/ssh-skill/bin/ssh-skill-linux-amd64 ./cmd/ssh-skill/  # 编译验证（勿覆盖 bin/ssh-skill launcher）
```

## 排错

### Windows Git Bash 远端绝对路径被改写

**症状**：在 Git Bash 中执行 `upload --remote /opt/...` 或 `exec --command "... /opt/..."` 时，报错路径被改为 `C:/Program Files/Git/opt/...`。

**原因**：MSYS2 会在启动 Windows 原生 `.exe` 前自动转换看似 Unix 路径的参数；`/opt/...` 是远端 POSIX 路径，却被误认为本机路径。

**解决**：使用仓库随附的 `bin/ssh-skill` launcher。它会自动保护 `--remote` 和 `--command` 的远端 POSIX 语义，同时保留 `--local /c/...` 的本地路径转换；不需要手动设置 `MSYS_NO_PATHCONV` 或 `MSYS2_ARG_CONV_EXCL`。

```bash
# Git Bash：始终经 launcher 调用，不要直接调用 *.exe
~/.claude/skills/ssh-skill/bin/ssh-skill upload \
  --server prod-web \
  --local /c/Users/me/app.tar \
  --remote /opt/app/app.tar
```

PowerShell 不经过 MSYS2，可直接调用 `ssh-skill-windows-amd64.exe`。

### vault init 行为（幂等）

`ssh-skill vault init` **是幂等的**，不会因目录或 vault 已存在而报错 “vault already exists”。

实际行为（与代码一致）：

1. `Load()` → `EnsureKey`：若 `~/.ssh-skill/.vault-key` 已存在则**复用**该密钥；不存在则生成新密钥。
2. `Load` vault：文件不存在则得到空服务器列表；已存在则解密加载现有配置。
3. `Save()`：把当前 vault（含已有服务器，或空列表）写回加密配置文件。

在密钥匹配、写入成功且没有并发操作的情况下，重复执行 `vault init` 会保留已有服务器配置和密钥；它仍会重写 vault，并非只读操作。

补充限制：

- vault 直接覆盖写入，中断或失败可能损坏数据；请备份匹配的密钥和配置，并串行化首次使用及 vault 的读写。其他加载配置的命令也可能首次创建 key。
- 不检查或保证特殊文件元数据；Windows 的新建文件访问控制依赖目录 ACL。详见 [`security.md`](./security.md#写入与发布)。

**如需完全重置**（会丢失已有凭证与配置）：

```bash
rm -rf ~/.ssh-skill/
ssh-skill vault init
```

### 长时传输/空闲被断开

**症状**：大文件上传/下载中途断开，或长时间空闲后连接失效

**说明**：客户端内置 keepalive 看门狗（每 15 秒一次 `keepalive@openssh.com` 探测，单次探测最多等 5 秒，连续 3 次失败即判定链路不可用并拆连接；有跳板机时探测的是最外层跳板机链路）。传输失败会自动重试整传，最多 3 次尝试（初试 + 最多 2 次重试），错误信息带真实的 `attempt N/M`。

若仍频繁断连，先看 `--verbose` 的阶段耗时判断卡在哪一段：

```bash
ssh-skill upload --server prod --local ./big.iso --remote /opt/big.iso --verbose
```

- `dial` 或 `kex` 很大：链路 RTT 或握手慢，调大 `--connect-timeout`。
- `session` 中途归零且 `error_kind=network_timeout`：链路静默丢包，调大 `--timeout`；传输停滞阈值（内部固定 30s）到期会以 `ErrTransferStall` 直接失败，不再重试。
- 反复 `network_disconnected`：优先排查服务端/NAT/防火墙的空闲超时与会话回收策略。

### 连接超时

**症状**：`ssh-skill test --server X` 超时

**排查步骤**：
```bash
# 1. 加 --verbose 看卡在 dial 还是 kex/auth
ssh-skill test --server X --verbose

# 2. 确认网络连通性
ping <host>

# 3. 确认 SSH 端口开放
nc -zv <host> 22

# 4. 直接用 ssh 测试（排除 ssh-skill 问题）
ssh -p 22 <user>@<host> echo OK
```

高延迟链路可以放宽连接预算（`0` 表示回退默认 30s，不是禁用）：

```bash
ssh-skill test --server X --connect-timeout 60
ssh-skill exec --server X --command "systemctl restart app" --connect-timeout 60 --timeout 120
```

### 认证失败

**症状**：`Permission denied` 或 `authentication failed`

**排查**：
```bash
# 检查配置中存储的认证信息
ssh-skill list

# 重新添加服务器（密码/密钥路径可能有误）
ssh-skill remove --id <server>
ssh-skill add --id <server> ... --auth-type key --key-path ~/.ssh/id_rsa
```

### 找不到服务器

**症状**：`ssh-skill exec --server X` 报错 "server not found"

**原因**：服务器 ID 输入错误或未添加

**解决**：
```bash
ssh-skill list    # 查看所有已配置服务器的 ID
```

## 弱网与丢包排障

丢包或高延迟链路上，先定位失败阶段，再调参数；不要盲目放大所有超时。

### 第一步：用 `--verbose` 看阶段耗时

```bash
ssh-skill test --server prod --verbose
ssh-skill exec --server prod --command "uptime" --verbose
ssh-skill download --server prod --remote /var/log/app.log --local ./app.log --verbose
```

stderr 会多出一行：

```text
[ssh-skill] exec stage=<stage> dial=<n>ms kex=<n>ms auth=<n>ms session=<n>ms total=<n>ms retries=<n> error_kind=<kind>
```

判读方式：

| 表现 | 含义 | 处置 |
|------|------|------|
| `dial` 大、`retries=0` 且超时 | TCP 无法到达或丢包严重 | 调大 `--connect-timeout`；检查路由/防火墙 |
| `dial` 正常、`kex` 大 | 握手阶段 RTT 高或丢包 | 调大 `--connect-timeout` |
| `auth` 大 | 认证交互慢（agent/密钥加载） | 检查 agent 与私钥；必要时换 auth 方式 |
| `session` 大且 `error_kind=network_timeout` | 命令或传输期间链路静默 | 调大 `--timeout`；传输停滞由内部固定 30s 阈值判定，超限即中止本次尝试 |
| `error_kind=host_key_mismatch` | 服务端主机密钥变了 | 见下方「服务端重建密钥后重新固定主机」 |
| `retries>0` | 发生过可重试失败 | 结合 `error_kind` 判断是否需要继续调参 |

### 第二步：用 `--json` 拿结构化诊断

```bash
ssh-skill test --server prod --json
ssh-skill exec --server prod --command "uptime" --json
```

JSON 顶层是 `ok` / `error` / `error_kind` / `diagnostics` / `result`。`diagnostics` 里带 `stage`、`error_kind`、`error_message`、`retry_count` 和 `timings`（`dial_ms` / `kex_ms` / `auth_ms` / `session_ms` / `total_ms`），适合直接喂给脚本或 agent 判断。`--json` 时进度条与非结构化 stderr 文本都会关闭。

### 第三步：按链路质量调参

| 参数 | 默认 | 适用场景 | 注意 |
|------|------|----------|------|
| `--connect-timeout` | 30s | RTT 高、握手慢 | `0` 回退默认 30s，不是禁用 |
| `--timeout` | `exec` 30s；`test`/传输 0 | 命令或整次传输耗时不可预期 | `0` 表示不额外设总超时 |

SFTP 包长（32768 字节）、单文件并发请求数（16）与停滞检测阈值（30s）都是内部固定默认值，不提供 flag。它们在代码里按「协议保证所有服务端支持的最大包长 + 摊薄高延迟 RTT」选定，调整需要改 `internal/ssh` 的 `SFTPConfig`。

典型起点：

```bash
# 高延迟、低丢包：放宽连接与会话预算
ssh-skill upload --server prod --local ./app.tar.gz --remote /opt/app.tar.gz \
  --connect-timeout 60 --timeout 1800

# 长命令：单独放大会话总超时
ssh-skill exec --server prod --command "pg_dump mydb > /tmp/mydb.sql" --timeout 3600
```

`--connect-timeout` 与 `--timeout` 必须大于等于 0；非法值在连接前直接报错。

### 服务端重建密钥后重新固定主机

服务端重装或轮换主机密钥后，连接会立即失败并报 `host_key_mismatch`（`--verbose` 和审计日志中都是这个 `error_kind`）。这是 TOFU 在按设计工作。

处理顺序：

1. **带外核对**新主机指纹（服务端 `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`，或云控制台提供的指纹）。
2. 核对无误后删除固定文件中的对应条目，或删除整个 `known_hosts` 文件：

   ```bash
   # 默认位置；改了 SSH_SKILL_CONFIG_DIR 时相应替换目录
   rm ~/.ssh-skill/servers.json.age.known_hosts
   ```

3. 重新执行一次连接，新公钥会被自动信任并固定：

   ```bash
   ssh-skill test --server prod --verbose
   ```

**不要**为了省事直接关闭校验：默认 CLI 路径始终使用固定文件，`KnownHostsPath` 也不会写进 vault。删除 `known_hosts` 前未核对指纹，等于把首次连接的 MITM 窗口重新打开。跳板机与目标机分别留条目，换密钥时要确认是哪一台。

### vault init 不会清掉已有配置

弱网排查不需要重新执行 `ssh-skill vault init`。密钥匹配且写入成功时，它保留已有服务器配置，但仍会重写 vault；损坏或密钥不匹配时不能靠它恢复（详见上文「vault init 行为（幂等）」）。

## 相关文档

- [`getting-started.md`](./getting-started.md) — 安装和首次配置
- [`security.md`](./security.md) — 安全模型和凭证管理
- [`cli-reference.md`](./cli-reference.md) — 完整命令参考
- 总索引：[`index.md`](./index.md)
