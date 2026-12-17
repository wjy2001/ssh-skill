---
title: 快速入门
description: ssh-skill 的安装、配置和 5 分钟上手教程
doc_type: tutorial
last_updated: 2026-12-17
audience: [新用户, 所有开发者]
---

# 快速入门

5 分钟内完成安装、初始化并执行第一条远程命令。

**推荐路径**：不先手动 clone，也**不要**下载全量仓库。直接复制本文下方的**短提示词**，让 agent 去读最新的 [`install/PROMPT.md`](../install/PROMPT.md) 并只安装 skill + launcher + 当前平台二进制。

## 前置条件

- 目标服务器运行标准 OpenSSH
- 对目标服务器有 SSH 访问权限（密码、密钥或 SSH agent）
- 使用预编译二进制时**不需要**安装 Go；仅从源码构建时需要 Go 1.18+

## 安装（推荐：短提示词 + PROMPT.md）

你**不需要**先拉取本仓库，也**不应**让 agent `git clone` 全量项目。
本文介绍手动安装和上手；Agent 安装以独立的执行指令为准（可随时更新，用户复制的短提示词不用改）：

- Agent 指令：[`install/PROMPT.md`](../install/PROMPT.md)
- 稳定 raw：`https://raw.githubusercontent.com/wjy2001/ssh-skill/master/install/PROMPT.md`

安装面只允许：`SKILL.md` + launcher `bin/ssh-skill` + 当前平台二进制（约 6MB），不要 `go/`、docs 源码树。

### 给 agent 的短提示词（复制即用）

```text
请帮我安装 ssh-skill。

只做这一件事：
1. 读取并严格按下面文件的最新内容执行（禁止凭记忆安装）：
   https://raw.githubusercontent.com/wjy2001/ssh-skill/master/install/PROMPT.md
2. 除该文件明确允许的下载外，禁止 git clone / zipball / 全量仓库
3. 安装完成后按该文件要求汇报
```

### 直接运行安装脚本（最小下载，也可不用 agent）

```bash
# Linux / macOS
curl -fsSL https://raw.githubusercontent.com/wjy2001/ssh-skill/master/scripts/install-skill.sh | bash
```

```powershell
# Windows (PowerShell)
irm https://raw.githubusercontent.com/wjy2001/ssh-skill/master/scripts/install-skill.ps1 | iex
```

安装落点：

| 平台 | 全局技能路径 |
|------|----------------|
| Linux / macOS | `~/.claude/skills/ssh-skill/` |
| Windows | `%USERPROFILE%\.claude\skills\ssh-skill\` |

短提示词与可选「首次配置提示词」见本文。

## 手动安装（可选）

仓库**自带预编译二进制**（linux / darwin / windows amd64）与**平台无关 launcher** `ssh-skill`，位于 `.claude/skills/ssh-skill/bin/`。若你自己 clone，可直接使用，无需构建——`bin/ssh-skill` 会自动根据当前 OS 选择正确的二进制。

### 使用预编译二进制

```bash
git clone https://github.com/wjy2001/ssh-skill.git
cd ssh-skill

# Linux / macOS / Windows(Git Bash)——launcher 自动选择当前平台二进制
.claude/skills/ssh-skill/bin/ssh-skill --version

# Windows (PowerShell) 不能直接运行无扩展名的 launcher，请用完整二进制名：
.\.claude\skills\ssh-skill\bin\ssh-skill-windows-amd64.exe --version
```

二进制已签入仓库，无运行时依赖。仅在重新构建时需要 Go 工具链（1.18+）。预编译二进制只覆盖 amd64；ARM64 需从源码构建（见下文），并直接调用生成的 `ssh-skill-<os>-arm64[.exe]`，`bin/ssh-skill` launcher 只选择 amd64 名称。

当前仓库提供 Windows/Linux/macOS amd64 预编译二进制（含独立 `jumpserver` 网关命令）；本次仅 Windows 实机运行验证，其他平台未实机运行验证。需要时也可在对应平台从源码构建并直接调用生成的 `ssh-skill-<os>-<arch>[.exe]`。

### 从源码构建（可选）

如需从源码构建（例如修改代码后重新打包）：

```bash
# Linux / macOS
./scripts/build.sh

# Windows (PowerShell)
.\scripts\build.ps1
```

构建脚本把 `go/cmd/ssh-skill/` 编译到 `.claude/skills/ssh-skill/bin/`（输出带 `<os>-<arch>` 后缀，如 `ssh-skill-linux-amd64` / `ssh-skill-windows-amd64.exe`），并同步到 Codex 分发副本 `.agents/skills/ssh-skill/bin/`。`bin/ssh-skill` launcher 不会被覆盖。需要 Go 1.18+。

ARM64 示例：`./scripts/build.sh linux arm64` 或 `./scripts/build.sh darwin arm64`；Windows ARM64 须使用原生 ARM64 PowerShell 运行 `.\scripts\build.ps1`，脚本按该进程的 `PROCESSOR_ARCHITECTURE` 输出 `ssh-skill-windows-arm64.exe`。在 x64 模拟 PowerShell 中该变量可能为 `AMD64`，脚本会构建 amd64。生成后直接调用带 `-arm64` 后缀的二进制，`bin/ssh-skill` launcher 不选择 ARM64。若在 x64 主机交叉编译 Windows ARM64，构建脚本不会自动切换架构；在 Bash/Git Bash 中可执行 `cd go && GOOS=windows GOARCH=arm64 go build -o ../.claude/skills/ssh-skill/bin/ssh-skill-windows-arm64.exe ./cmd/ssh-skill/`。

### 手动构建

如果不想用构建脚本：

```bash
cd go
GOOS=linux GOARCH=amd64 go build -o ../.claude/skills/ssh-skill/bin/ssh-skill-linux-amd64 ./cmd/ssh-skill/
```

### 验证安装

```bash
ssh-skill --version
# 或直接调用仓库自带 / 全局 skill 二进制：
.claude/skills/ssh-skill/bin/ssh-skill --version
# Windows: %USERPROFILE%\.claude\skills\ssh-skill\bin\ssh-skill-windows-amd64.exe --version
```

输出版本号即安装成功。

### 安装为 Claude Code 全局技能（手动）

clone 后，把技能目录拷贝到全局 Claude skills 文件夹，任意项目即可使用：

```bash
# Linux / macOS
mkdir -p ~/.claude/skills/ssh-skill
cp -r .claude/skills/ssh-skill/SKILL.md .claude/skills/ssh-skill/bin ~/.claude/skills/ssh-skill/

# Windows (PowerShell)
New-Item -ItemType Directory -Force -Path $env:USERPROFILE\.claude\skills\ssh-skill
Copy-Item .claude\skills\ssh-skill\SKILL.md, .claude\skills\ssh-skill\bin $env:USERPROFILE\.claude\skills\ssh-skill\ -Recurse -Force
```

### 首次配置提示词（可选）

安装完成后，若要继续让 agent 初始化并添加服务器，可再发：

```text
ssh-skill 已安装。请帮我完成首次配置：
1. 已有配置时，先在仓库外安全备份匹配的 .vault-key 和 servers.json.age；不要上传或放入聊天，确保只有可信用户可访问
2. 串行执行 vault init，不与其他 vault 读写并发；已有配置会被重新写入，中断可能损坏数据
3. 询问我服务器信息（id / host / user / auth-type / password 或 key-path）后再 add
4. 用 test 验证连通性，不要在聊天中回显明文密码
```

## 首次配置

### 1. 初始化 Vault

```bash
ssh-skill vault init
```

首次使用时，该命令会创建 `~/.ssh-skill/` 目录、生成随机 32 字节 AES-256 密钥、创建空的加密配置文件；已有有效配置时会加载并重新写入。vault 直接覆盖写入，中断可能损坏数据；串行化首次使用以及 vault 的读写，并备份匹配的密钥和配置。权限及限制详见 [`security.md`](./security.md#写入与发布)。

### 2. 添加服务器

```bash
# 密码认证（建议用受保护 stdin 文件或 secret manager 管道；TTY 上省略 --password-stdin 会无回显提示）
ssh-skill add --id my-server --name "生产服务器" --host 10.0.0.1 --user root --auth-type password --password-stdin < /path/to/my-server.pwd

# 旧 --password <secret> 仍兼容，但密码会进入 argv/历史/ps

# SSH 密钥认证
ssh-skill add --id dev-box --name "开发机" --host 192.168.1.100 --user dev --auth-type key --key-path ~/.ssh/id_rsa

# SSH Agent 认证
ssh-skill add --id jump-host --name "跳板机" --host jump.example.com --user ops --auth-type agent
```

### 3. 测试连接

```bash
ssh-skill test --server my-server
```

### 4. 执行命令

```bash
ssh-skill exec --server my-server --command "uptime"
ssh-skill exec --server my-server --command "df -h"
```

### 5. 文件传输

```bash
ssh-skill upload --server my-server --local ./app.tar.gz --remote /tmp/app.tar.gz
ssh-skill download --server my-server --remote /var/log/app.log --local ./app.log
```

### 6. JumpServer 网关（可选）

旧单资产模式（`add --jumpserver-asset/--jumpserver-system-user`）保持兼容。独立网关用 `jumpserver add` 配置（可用 `--from-server <旧单资产 ID>` 复制登录凭据；`--api-url` 只在 `add` 指定，供 `accounts` 使用同主机受信 HTTPS v2.28 接口；登录用户须为纯 JumpServer 登录名），用 `jumpserver assets`（名称/IP 子串不区分大小写）和 `jumpserver accounts --asset <完整名称、IP或UUID>` 实时查询（仅返回有 `connect`/`all` 权限的 SSH 账号），再用 `jumpserver test/exec --id <gateway> --asset <完整名称或IP> --user <系统账号>` 动态执行；资产/账号查询结果不落盘，歧义时不猜测；用户已明确指定目标身份时无需反复确认，目标或权限身份不清时先确认，不探测性试登。`--timeout > 0` 包含发现预算，发现单次尝试且最多 30 秒。参数与限制见 [`cli-reference.md`](./cli-reference.md#jumpserver)，安全边界见 [`security.md`](./security.md#独立-jumpserver-网关的动态目标)。

## 下一步

- [`cli-reference.md`](./cli-reference.md) — 所有命令的完整参数参考
- [`guides.md`](./guides.md) — Claude Code 集成、部署到生产环境
- [`security.md`](./security.md) — 理解凭证加密和安全模型
