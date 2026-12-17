# ssh-skill 安装提示词（Agent 执行版）

> 本文件是**权威安装指令**。Claude Code / Codex 应完整读取并执行本文件。  
> 用户只需让 agent 获取本文件最新内容，无需记住具体安装步骤。  
> 稳定入口（README 短提示词会指向这里）：  
> `https://raw.githubusercontent.com/wjy2001/ssh-skill/master/install/PROMPT.md`

## 目标

把 `ssh-skill` 安装为**全局 Claude skill**，且只下载：

1. `SKILL.md`
2. `bin/ssh-skill` —— **POSIX/Git Bash launcher**（脚本，按 `uname -s` 选择正确二进制；Windows PowerShell/cmd 不执行它）
3. **当前平台**预编译二进制

**不要**安装或下载：`go/`、docs 源码树、另一平台二进制、全量 git 仓库。

> launcher 只用于 Linux / macOS / Git Bash：由 `uname -s` 选择
> `ssh-skill-linux-amd64` / `ssh-skill-darwin-amd64` / `ssh-skill-windows-amd64.exe`。
> Windows PowerShell 不能执行无扩展名的 launcher，直接调用
> `& "$env:USERPROFILE\.claude\skills\ssh-skill\bin\ssh-skill-windows-amd64.exe" --version`。
> Windows cmd 使用带引号的路径：
> `"%USERPROFILE%\.claude\skills\ssh-skill\bin\ssh-skill-windows-amd64.exe" --version`。
> WSL 需要 `ssh-skill-linux-amd64`；Windows 安装脚本不会下载它。
>
> 当前仓库提供 Windows/Linux/macOS amd64 预编译二进制（含独立 `jumpserver` 网关命令）；本次仅在 Windows 实机运行验证，其他平台未实机运行验证。最小安装仍按下文只下载 `SKILL.md`、launcher 与当前平台二进制；需要源码构建时仍须遵守硬性约束中用户明确同意的前提。

## 硬性约束

1. **禁止** `git clone`
2. **禁止** 下载 zipball / tarball / 全量仓库
3. **禁止** 默认从源码 `go build`（仅当最小下载失败且用户明确同意时才可）
4. 安装阶段**禁止**修改用户已有 vault：`~/.ssh-skill/`（Windows 同理）；仅在用户明确要求首次配置时按下文执行
5. 安装阶段只写全局 skill 目录，不把源码树落盘到用户机器

## 安装落点

| 平台 | 全局技能路径 |
|------|----------------|
| Linux / macOS | `~/.claude/skills/ssh-skill/` |
| Windows | `%USERPROFILE%\.claude\skills\ssh-skill\` |

最终结构：

```text
~/.claude/skills/ssh-skill/
├── SKILL.md
└── bin/
    ├── ssh-skill                      # launcher（Linux / macOS / Git Bash 入口）
    ├── ssh-skill-linux-amd64          # Linux x86-64
    ├── ssh-skill-darwin-amd64         # macOS x86-64
    └── ssh-skill-windows-amd64.exe    # Windows x86-64
```

一个平台实际只下载 launcher + **该平台对应**的那一个二进制。Windows PowerShell/cmd
不执行 launcher，直接调用 `ssh-skill-windows-amd64.exe`。

## 推荐执行方式（优先）

### Linux / macOS

```bash
curl -fsSL https://raw.githubusercontent.com/wjy2001/ssh-skill/master/scripts/install-skill.sh | bash
```

### Windows (PowerShell)

```powershell
irm https://raw.githubusercontent.com/wjy2001/ssh-skill/master/scripts/install-skill.ps1 | iex
```

脚本会：

- 只下载 `SKILL.md` + `bin/ssh-skill`（launcher）+ 当前平台二进制
- 覆盖旧版 skill
- 删除另一平台残留二进制（含旧版 `ssh-skill.exe`）
- 运行 `--version` 验证
- **不**触碰 vault

## 回退方式（脚本不可用时）

仍禁止 clone。用 `raw.githubusercontent.com` 逐文件下载：

- Skill 定义：  
  `https://raw.githubusercontent.com/wjy2001/ssh-skill/master/.claude/skills/ssh-skill/SKILL.md`
- launcher（仅 Linux / macOS / Git Bash 需要；Windows PowerShell/cmd 不需要）：
  `https://raw.githubusercontent.com/wjy2001/ssh-skill/master/.claude/skills/ssh-skill/bin/ssh-skill`
- Linux x86-64 二进制：  
  `https://raw.githubusercontent.com/wjy2001/ssh-skill/master/.claude/skills/ssh-skill/bin/ssh-skill-linux-amd64`
- macOS x86-64 二进制：  
  `https://raw.githubusercontent.com/wjy2001/ssh-skill/master/.claude/skills/ssh-skill/bin/ssh-skill-darwin-amd64`
- Windows x86-64 二进制：  
  `https://raw.githubusercontent.com/wjy2001/ssh-skill/master/.claude/skills/ssh-skill/bin/ssh-skill-windows-amd64.exe`

下载后写入上述全局 skill 路径，并 `chmod +x`（Unix）后执行 `--version`。
Windows 回退只需下载 `SKILL.md` 与 `ssh-skill-windows-amd64.exe`；PowerShell/cmd 直接验证 `.exe`，不要执行 launcher。
预编译二进制只提供 **amd64**；ARM64 用户需经用户明确同意后从源码构建（`./scripts/build.sh <os> arm64`；Windows 使用原生 ARM64 PowerShell 运行 `.\scripts\build.ps1`）。脚本按进程的 `PROCESSOR_ARCHITECTURE` 选择架构，x64 模拟 PowerShell 会构建 amd64。构建后直接调用 `ssh-skill-<os>-arm64[.exe]`；`bin/ssh-skill` launcher 只选 amd64，不能选 arm64。完整说明见 `docs/getting-started.md`。

## 验证

安装后必须验证：

Linux / macOS / Windows-Git-Bash（launcher 自动选平台二进制）：

```bash
~/.claude/skills/ssh-skill/bin/ssh-skill --version
```

Windows PowerShell（不能执行无扩展名 launcher，直接验证 .exe）：

```powershell
& "$env:USERPROFILE\.claude\skills\ssh-skill\bin\ssh-skill-windows-amd64.exe" --version
```

Windows cmd：

```cmd
"%USERPROFILE%\.claude\skills\ssh-skill\bin\ssh-skill-windows-amd64.exe" --version
```

## 完成后汇报（简洁中文）

1. 安装路径
2. 版本号输出
3. 下载了哪些文件（应只有 skill + launcher + 当前平台二进制）
4. 下一步：`vault init` / 添加服务器（**先询问用户**，不要擅自改 vault）

可提示用户接下来可以说：

- 「列出已配置服务器」
- 「在 my-server 上执行 uptime」

## 可选：首次配置（仅当用户要求）

若用户明确要求初始化：

1. 若已有配置，先在仓库外安全备份匹配的 `.vault-key` 和 `servers.json.age`；不要上传或放入聊天，确保只有可信用户可访问。
2. 串行执行 `vault init`，不要并发运行其他读写 vault 的命令。已有密钥与配置匹配且写入成功时保留服务器；它会重写 vault，中断可能损坏数据。
3. 询问服务器信息（id / host / user / auth-type / password 或 key-path）后再 `add`。
4. `test` 验证连通性；不要在聊天中回显明文密码。

## 维护说明（给仓库维护者）

- 本文件可随时更新；用户侧 README 短提示词无需改动
- 安装脚本变更时，同步更新本文件中的命令与约束
- 二进制路径变更时，同步更新 raw URL
- `bin/ssh-skill` 固定为 POSIX/Git Bash launcher；Windows PowerShell/cmd 直接使用 `ssh-skill-windows-amd64.exe`；真实二进制一律以 `ssh-skill-<os>-<arch>[.exe]` 命名，切勿覆盖 launcher
