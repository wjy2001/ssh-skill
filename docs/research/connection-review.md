---
title: 连接实现评审：轻量快速与连接复用边界
description: 评审 ssh-skill 研究基线的连接、传输与凭证实现，对照 OpenSSH、Tabby、Electerm、Mosh 的固定版本源码，给出优化候选与不推荐的重型机制
doc_type: explanation
last_updated: 2026-12-02
audience: [维护者, 贡献者, AI Agent]
---

# 连接实现评审：轻量快速与连接复用边界

本报告评审研究时点 `ssh-skill` 的连接与传输实现，回答“能否参考 XTerminal 类终端软件的连接实现来优化本项目”。结论先行，随后给出证据、测量、候选改动与明确不做的重型机制。

> 本报告是历史评审，不是已实施的优化。除明确指向当前文档外，文中“当前”“现状”和所有本仓库源码及文档行号均指提交 `6b0c0ed` 的研究基线，并非对后续版本的断言；可用 `git show 6b0c0ed:go/internal/vault/storage.go` 等命令查看对应版本。结论和测量数字按研究时点阅读，当前写入限制见 [`../security.md`](../security.md#写入与发布)。

## 结论

1. **当前证据不足以支持引入常驻 daemon、连接池或 ControlMaster 式 mux；连接层也不需要先重写。** 终端软件的复用依赖长生命周期进程（OpenSSH 后台 master + 控制 socket + `ControlPersist`；Tabby 进程内 Map；Electerm 每终端一条连接）。本项目是短进程，复用必须额外引入后台 master、控制 socket、生命周期与清理。AI agent 对同一主机的连续调用很可能是核心场景，但本轮没有调用分布数据，无法判断重复握手的开销占比。因此先测调用分布与每命令分段耗时；若连续调用占比显著，优先评估**无 daemon 的单次结构化 batch**（现有 `a && b` 只是部分替代，状态、逐命令结果、权限审计不同），而不是直接上常驻机制。
2. **终端软件里与 CLI 相关的可靠性经验，当前代码已经覆盖**：单次尝试连接超时、只对可重试错误重试、最外层链路的 keepalive、传输停滞检测、完整落盘（临时文件 + 校验 + rename）、TOFU 主机密钥固定、结构化诊断。这些不是本报告的新建议，而是应保留的既有能力。
3. **从风险优先级看，先做的是持久化完整性（与速度无关）**：`vault.Save` 直接原地截断重写 `servers.json.age`，写入中断（断电、磁盘满、杀进程、杀软占用）会损坏唯一的凭证库。改动小、无需动连接模型；但“原子替换”在非 Unix 平台有边界，见候选 1。若目标是快速连接，先按第 1 条测调用分布，不要把它当成速度结论。当前实现见 [`../security.md`](../security.md#写入与发布)。
4. **其次是错误语义与失败时间**：`exec` 的远程非零退出码不会透传到进程退出码（当前设计是进程 0），对只看向进程退出码的 AI agent 是易误判点；`test` 在无总超时且连接被黑洞时，名义上要约一分半（约 90s 量级，退避有 ±25% 抖动）才失败。两者都只需小幅、可选的改动；默认行为变更需用户批准。
5. **本地启动成本已测，但本轮无法排序真实目标的主瓶颈**：每次命令约有 100–162 ms 固定本地开销，其中 vault 解密约 55 ms，密码认证再叠加约 61 ms。样本不含真实 RTT/握手，LAN/低 RTT 下本地占比可能相反。本轮不改 KDF、不缓存明文，理由是本轮没有完整安全评估、格式/迁移成本高，而不是“网络一定更大”；若以快速连接为目标，先用现有 `--timeout` 建立快失败基线并测真实分段耗时。

**若目标是“快速连接”，决策路径**：先用现有 `--timeout` / `--connect-timeout` 建立快失败基线，在目标环境用 `--verbose` 采 `dial/kex/auth/session/total`，并统计同一主机的调用分布；再判断是本地固定成本、重复握手还是网络 RTT 占主导。不要在没有这些数据前引入常驻机制。

## 评审范围与方法

- **代码**：提交 `6b0c0ed`；只读评审 `go/internal/**` 与测试。
- **外部源码**：只读评审缓存中固定 commit 的一手源码（见“外部参考”），不把闭源 XTerminal 的行为当已知证据；不评估这些项目的当前维护状态，只把它们当作“连接复用模式”的样本来对照。
- **测量**：在临时目录用基线源码构建二进制，隔离 `SSH_SKILL_CONFIG_DIR`，本机回环端口/只接受不发言的监听器；没有连接任何真实服务器。所有数字是研究时 Windows、Go 1.23.8、包含进程启动成本的结果，不是纯函数微基准。
- **未验证（研究时点）**：真实 WAN 的 RTT/丢包、Windows 命名管道型 ssh-agent、服务端 SFTP 扩展差异及 Unix ACL/xattr。文中会逐条标注。

## 基线实现全景（研究时已存在的能力，不是建议）

下表只用于界定“已经有什么”，避免把既有能力当新增优化重复推荐。

| 环节 | 现状 | 主要位置 |
|------|------|----------|
| 启动/解 vault | 每个命令 `Load()` 解析目录、读 key、解密 vault、初始化审计目录 | `go/internal/cli/root.go:73` |
| 解服务器 | `resolveServer` 深拷贝后解密密码/跳板密码，绝不回写 vault | `go/internal/cli/helpers.go:23` |
| 建连/认证 | 单一入口 `ConnectWithDiagnostics`；每次尝试独立 `ConnectTimeout`；可重试错误才重试 | `go/internal/ssh/client.go:239` |
| 重试 | 默认 3 次尝试，500ms 起指数退避、10s 上限、±25% 抖动 | `go/internal/ssh/client.go:27` |
| keepalive | 15s 探测、5s 单次超时、3 次失败拆连接；有跳板时探测最外层链路 | `go/internal/ssh/keepalive.go:11`、`client.go:121` |
| 主机密钥 | TOFU，首连固定、变更/吊销拒绝；直连与跳板共用同一文件与回调 | `go/internal/ssh/client.go:142`、`client.go:483` |
| 执行/退出 | 单 session；远程非零退出写入 `ExitCode`，Go 侧返回 nil | `go/internal/ssh/exec.go:158` |
| 取消/超时 | `sessionGuard` 在 ctx 到期或连接被拆时关闭连接，解除阻塞调用 | `go/internal/ssh/exec.go:204` |
| 传输 | 单连接 SFTP；32KB 包、每文件 16 并发、30s 停滞检测；整传最多 3 次尝试、每次只拨号一次 | `go/internal/ssh/sftp.go:21`、`transfer.go:167` |
| 完整落盘 | 上传临时文件 + `Truncate` + 一次 `Stat` + `PosixRename`/`Rename`；下载本地临时文件 + `Sync` + `Rename` | `go/internal/ssh/sftp.go:93`、`sftp.go:181` |
| 输出/诊断 | `--verbose` 阶段耗时到 stderr；`--json` 单文档到 stdout；错误只打印一次 | `go/internal/cli/helpers.go:116`、`root.go:36` |

这些实现整体成熟，测试覆盖也强：进程内 SSH/SFTP 服务端、故障注入、时间边界断言（`go/internal/ssh/*_test.go`、`go/internal/cli/cli_test.go`）。

## 外部参考：四种“连接复用”分别解决什么

外部源码均取自评审缓存的固定 commit（由 `raw.githubusercontent.com` 在对应 SHA 拉取），链接按固定 SHA 给出。

### OpenSSH：ControlMaster / ControlPersist

- `ControlMaster` 让多个会话复用一条网络连接：master 监听一个控制 socket，其他 `ssh` 客户端通过同一 `ControlPath` 连上去复用，连不上则回退普通连接（[ssh_config.5 L711-L757](https://github.com/openssh/openssh-portable/blob/7eb0ba1cbe23449ea2c52d8117f214a571b3af0c/ssh_config.5#L711-L757)）。
- `ControlPersist` 让 master 在首个客户端关闭后留在后台，可设空闲超时（[ssh_config.5 L779-L800](https://github.com/openssh/openssh-portable/blob/7eb0ba1cbe23449ea2c52d8117f214a571b3af0c/ssh_config.5#L779-L800)）。
- 实现上 master 先在临时路径建立 Unix socket，再伪原子地落到最终位置，避免 bind/listen 之间的竞态（[mux.c L1382-L1396](https://github.com/openssh/openssh-portable/blob/7eb0ba1cbe23449ea2c52d8117f214a571b3af0c/mux.c#L1382-L1396)）；客户端侧 `muxclient` 连接该 socket 并处理回退（[mux.c L2492-L2517](https://github.com/openssh/openssh-portable/blob/7eb0ba1cbe23449ea2c52d8117f214a571b3af0c/mux.c#L2492-L2517)）。
- 另一个直接可比的默认值：`ConnectionAttempts` 默认 **1** 次（[ssh_config.5 L701-L705](https://github.com/openssh/openssh-portable/blob/7eb0ba1cbe23449ea2c52d8117f214a571b3af0c/ssh_config.5#L701-L705)）。

**对本项目的含义**：OpenSSH 的“快”不是协议更轻，而是把一条连接留在后台进程里。要照搬，就必须有长生命周期进程 + 控制 socket + 权限/清理/空闲超时。这正是本项目当前没有、引入代价也高的东西。

### Tabby：进程内 Map + 引用计数

- `SSHMultiplexerService` 用进程内 `Map<string, SSHSession>` 按 `host:port:user:proxy…`（含跳板链）复用会话，销毁时删除（[sshMultiplexer.service.ts L7-L58](https://github.com/Eugeny/tabby/blob/dc72f059410a5dd51bfd9ca40242abc9d04579ec/tabby-ssh/src/services/sshMultiplexer.service.ts#L7-L58)）。
- 会话有 `refCount`，`ref()` 加、`unref()` 减到 0 才销毁；`isReusable` 要求仍打开且未被断开（[ssh.ts L117](https://github.com/Eugeny/tabby/blob/dc72f059410a5dd51bfd9ca40242abc9d04579ec/tabby-ssh/src/session/ssh.ts#L117)、[ssh.ts L990-L999](https://github.com/Eugeny/tabby/blob/dc72f059410a5dd51bfd9ca40242abc9d04579ec/tabby-ssh/src/session/ssh.ts#L990-L999)）。

**对本项目的含义**：Tabby 的复用是“一个长驻 GUI 进程内的缓存”。项目本身就是长生命周期，所以实现简单；换成短进程 CLI，这个 Map 没有地方存活。

### Electerm：每个终端会话一条连接

- 每个 `TerminalSsh` 实例在 `init()` 里建立自己的连接、打开 shell，并按 pid 注册到全局状态（[session-ssh.js L15-L43](https://github.com/electerm/electerm/blob/9d0929869be95e08eb00836344533cf67986c8fa/src/app/server/session-ssh.js#L15-L43)）。
- 它并不跨终端复用连接；复用发生在“同一个终端会话内”的多次操作。

**对本项目的含义**：即使终端软件，也不是都做跨会话复用；更多是“一个用户可见会话一条连接”。这与本项目“一次命令一次连接”在粒度上反而接近。

### Mosh：UDP 状态会话与漫游

- Mosh 维护服务端关联超时、客户端端口跳变（[network.cc L389-L399](https://github.com/mobile-shell/mosh/blob/decd9b705eb81626f694335b8d5940538beb06da/src/network/network.cc#L389-L399)），以及包序号/时间戳/防重放（[network.cc L480-L505](https://github.com/mobile-shell/mosh/blob/decd9b705eb81626f694335b8d5940538beb06da/src/network/network.cc#L480-L505)）。
- 它解决的是交互式会话在 UDP 上的漫游、丢包与延迟，不是“让一次性命令更快建立连接”。

**对本项目的含义**：Mosh 的机制不适用于本项目的非交互、请求/响应式 CLI；引入只会增加协议与状态复杂度。

### 小结

四种实现的速度优势都来自“连接活得更久”，但“终端秒连全部来自长连接”是过度概括；本地缓冲、渲染、协议实现等也会影响体感。对本项目可确认的是：跨命令复用需要长生命周期进程；不引入 daemon 的替代是一次调用内的 batch。当前没有调用分布数据，不能断言重复调用很少。因此：

- **当前不做**：常驻 master、连接池、ControlMaster 式 mux（引入前先测调用分布与重复握手开销）。
- **待评估**：一次调用内对同一主机执行多条命令并复用连接；`a && b` 是现有部分替代，但状态、逐命令结果、权限审计不同。

## 测量

### 方法

- 用基线源码构建到临时目录；`SSH_SKILL_CONFIG_DIR` 指向独立临时目录；不连真实服务器。
- 每场景 3 次预热 + 40 个样本，报告 median / min / p95 / max；包含 shell 启动进程的成本。
- 场景：
  - `--version`：不 `Load()`，代表进程启动地板。
  - `list`（已填充 vault）：一次 vault 解密（Argon2id）。
  - `test` 到已关闭的本地端口：agent 认证在拨号前失败（约 1 次 KDF）；password 认证在拨号前多解密一次密码字段（约 2 次 KDF）。
  - 只接受 TCP 但不发 SSH banner 的监听器：验证默认尝试次数与 `--timeout` 的总量约束。

### 数据

| 场景 | median (ms) | min | p95 | max | 解读 |
|------|------------:|----:|----:|----:|------|
| `--version` | 43.77 | 39.06 | 54.49 | 74.49 | 进程启动地板 |
| `list`（1 次 vault 解密） | 99.30 | 92.12 | 111.54 | 118.35 | 比地板多约 55.5 ms |
| `test` agent（约 1 次 KDF，拨号前失败） | 100.75 | 91.61 | 114.34 | 125.76 | 与 `list` 同量级 |
| `test` password（约 2 次 KDF） | 162.26 | 145.00 | 182.85 | 204.78 | 比 agent 多约 61.5 ms |
| banner-less，`--connect-timeout 1`，无总超时 | 4480（单次实测） | — | — | — | 约 3 次尝试 + 退避；两次运行合计 5 次 accept（该次 3 次） |
| banner-less，`--connect-timeout 1 --timeout 2` | 2170（单次实测） | — | — | — | `--timeout` 把总量压到约 2 s |

**解读与边界**：

- 本地开销由**进程启动（约 44 ms）+ vault 解密（约 55 ms）+ 密码字段解密（约 61 ms，仅 password 认证）**构成；`list`/`test`/`exec` 的差异主要来自这里。
- 这些数字**不含真实网络 RTT/握手**。它们只能证明本地固定成本约 100–162 ms，不能证明网络握手“通常更大”，也不能据此排序真实目标的主瓶颈——LAN/低 RTT 下可能相反。要排序必须在目标环境用 `--verbose` 采 `dial/kex/auth/session/total`。
- 单次实测的 4.48 s 约等于 3×1 s 连接超时 + 0.5 s + 1 s 退避 + 进程/KDF 开销；这证明默认是 3 次尝试，且 `--timeout` 已是现成的总量闸门。默认 `--connect-timeout 30` 时，黑洞场景的名义量级约 3×30 + 1.5 ≈ 一分半（约 90s）；退避有 ±25% 抖动，本地成本也会叠加，**不是严格上限**。只在“连接被黑洞/超时”时成立；主动拒绝（connection refused）是即时的、且不重试。

## 候选改动（按值得做的优先级）

### 候选 1（首选）：改进 vault 与 key 的写入发布（完整发布、key 不覆盖）

> 以下为研究基线的风险与候选方案，并非当前已实现的保证。当前写入语义与限制见 [`../security.md`](../security.md#写入与发布)。

**现状与证据**

- `vault.Save` 先 `MkdirAll`，再 `os.WriteFile(path, encrypted, 0600)`（`go/internal/vault/storage.go:13-35`）。`os.WriteFile` 以 `O_TRUNC` 打开，先截断再写；写入中途失败（磁盘满、断电、进程被杀、杀软占用）会让**唯一的**凭证库只剩半截/空文件。
- `EnsureKey` 同样 `os.WriteFile(keyPath, key, 0600)` 写 key（`go/internal/vault/keygen.go:40`），且“先读、不存在再生成”在并发首次运行下没有 `O_EXCL` 保护，两个进程可能各自生成 key 并互相覆盖。
- 相比之下，传输路径已经严格做了“临时文件 + 校验 + rename”（`go/internal/ssh/sftp.go:93-175`、`sftp.go:181-249`），持久化层却没有复用同样的稳健性。

**为什么这是首选（决定性理由）**

- 这是评审中最直接可达的**总量数据丢失路径**：失败不是“慢一点”，而是所有服务器配置一起不可读；截断过短可报 `vault: ciphertext too short`，其他损坏可报 `vault: decryption failed`。概率低但没有可用备份时后果可能不可恢复，且触发条件（磁盘满、Ctrl-C、杀进程、Windows 杀软占用）都在日常范围内。
- vault 的修复成本低，不需要改连接模型、不需要新依赖、不改变磁盘格式：把一次原地写换成同目录临时文件 + `Sync` + 发布即可；key 的并发首次创建是单独问题（见下）。
- vault 发布方式的改动不涉及安全降级；key 侧必须先保证“不覆盖已有 key”，否则会破坏已有 vault 的解密。

**建议实现**

这里要分开两个问题，不能用一个“临时文件 + rename”同时承诺解决：

- **vault 完整文件发布/替换**：`vault.Save` 先在目标同目录写临时文件（`os.CreateTemp`，默认 0600）→ 写入 → `Sync` → `Close`，最后用 `os.Rename(tmp, path)` 替换。目标是避免 `os.WriteFile` 的“先截断再写”：失败时旧文件仍在，临时文件删除。
  - 原子性边界：Unix 同目录 rename 是原子的；但 Go 1.23 `os.Rename` 文档明确说“Even within the same directory, on non-Unix platforms Rename is not an atomic operation”，Windows 上 `MoveFileEx(REPLACE_EXISTING)` 提供的是替换语义，不是跨平台崩溃耐久保证。因此准确表述是“先完整写入临时文件再发布，避免原地截断”，不是“Windows 也保证原子”。真实崩溃耐久还取决于文件系统与落盘顺序，需要按目标平台验证。
- **key 不可覆盖且只发布完整内容**：不能“用 temp + rename 无条件覆盖已有 key”（会破坏已有 vault 的解密）；也不能“`O_EXCL` 直接创建最终 key 后慢慢写”（另一个进程看到 `EEXIST` 立即回读时可能读到空/半写文件，进程被杀也会留下半 key）。正确方向是先生成并写完临时文件，再用一个**不覆盖已存在目标**的发布原语（例如 `os.Link`，或平台等价的 create-if-absent）；其跨平台/文件系统支持需要单独验证。**并发首次 key 不是本轮能顺手承诺解决的**，应作为需单独设计/验证项；在实现前，单进程正常路径至少保证“写完再可见”，并对已存在的 key 只读、不覆盖。
- 可选：`vault init` 的幂等路径当前会完整解密再重新加密；若仍要报告 `Servers` 数量，至少可以只读一次、不重写文件（只有确实缺失时才写）。这属于附带优化，不是本候选的核心。

**兼容性与风险**

- 磁盘格式不变，旧 vault 原样可读；只是发布方式更稳。
- Windows 上如果目标文件被杀软/其他进程占用，`Rename` 可能失败；此时旧文件保持不变并返回错误，优于截断。需要在错误信息里说明“目标被占用”。
- `Rename` 非 Unix 非原子：它能避免“旧文件被截断”，但不等于“崩溃时一定得到旧或新的完整文件”；若需要更强的崩溃耐久，需按平台做额外验证（目录 fsync、文件系统语义），本轮不承诺。
- key 的并发首次创建单独列为设计/验证项；不要用 rename 覆盖已有 key。

**验收**

- vault 故障注入：预先写入一份 vault，令临时写入阶段失败（例如注入可返回错误的 writer，或把临时目录设为不可写），断言原 vault 字节完全不变、无 `*.tmp-*` 残留。
- vault 成功路径：保存后无临时文件残留；`TestSaveAndLoadVault` 仍通过；POSIX 权限仍为 0600。
- key 正常路径：首次创建后文件长度为 32 字节且内容完整；已存在 key 不被覆盖；杀进程不会在最终路径留下半 key（通过“写完再发布”验证）。
- key 并发首次创建：作为单独项，测试两进程同时首次运行时的可见性；在选定发布原语并验证跨平台支持前，不把“已解决”写进验收。
- 现有 `go vet ./...`、`go test ./... -v`、Windows 构建全部通过。

### 候选 2：为 `exec` 增加可选的远程退出码透传（`--exit-code`）

**现状与证据**

- 远程非零退出在 `ExecWithOptions` 中被写入 `result.ExitCode`，并返回 `err=nil`（`go/internal/ssh/exec.go:158-164`）。
- CLI 文本模式直接返回这个 nil（`go/internal/cli/helpers.go:206-221`），`main` 只在 error 非 nil 时 `os.Exit(1)`（`go/cmd/ssh-skill/main.go:19-26`）。因此 `ssh-skill exec --command "exit 7"` 的**进程退出码是 0**。
- 这是文档化的设计（`docs/architecture.md` 的“进程退出码 vs 远程退出码”表，约 L226-L234），但对 AI agent 是易误判点：agent 若只看进程退出码，会把失败的远程命令当成功；`--json` 下 `ok:true` 也表达“操作成功”，`result.exit_code` 才是命令结果。

**为什么值得做**

- 这是“错误语义”问题，不是速度问题；对一个明确服务于 AI agent 的 CLI，进程退出码是最常用的成功/失败信号。当前默认让脚本/agent 必须额外解析输出或强制使用 `--json`，容易漏判。
- 改动可以做成**可选**，不改变现有默认行为，风险可控。

**建议实现**

- `exec` 增加 `--exit-code`（布尔，默认 false）。开启后，若会话正常完成但 `result.ExitCode != 0`，返回一个携带该码的 typed error；`main` 识别后以该码退出，且不重复打印。具体范围/钳制规则待定义（见下）。
- 保持 `--json` 仍输出完整文档；`--exit-code --json` 时先输出 JSON，再以远程码退出。
- 不改变 Go API：`ssh.ExecWithOptions` 继续对“会话完成但远程非零”返回 nil；只在 CLI 层决定进程退出码。

**兼容性与风险**

- 默认行为不变，老用户/脚本不受影响；只有显式加 flag 才切换语义。
- 远程码的取值范围/钳制规则当前未定；“取低 8 位”和“钳到 1–255”是不同语义，不能混为一谈，需在实现前单独定义。
- 若团队认为“操作成功即进程 0”是必须坚持的语义，则本候选降级为“文档明确要求 agent 使用 `--json` 并读 `result.exit_code`”，不改代码。

**验收**

- `exec --exit-code --command "exit 7"` → 进程退出码 7；stdout/stderr 保持远端实际内容（不会变成 7）；结构化结果与审计 `exit_code` 为 7。
- 不加 `--exit-code` → 进程 0（现状不变）。
- `exec --exit-code` 遇连接错误 → 进程 1（不是远程码）。
- `exec --exit-code --json --command "exit 7"` → stdout 是单个 JSON 文档，进程 7，stderr 无非结构化文本。
- 现有 `TestExecExitCodePropagation` 等 Go 层测试不变。

### 候选 3：给 `test` 一个可控的失败上限（`--attempts` 或默认总超时）

**现状与证据**

- `test` 默认 `--connect-timeout 30`、`--timeout 0`（不额外设总超时）（`go/internal/cli/test.go:16-17`）；连接重试固定最多 3 次（`go/internal/ssh/client.go:27`、`client.go:342-357`）。
- 黑洞场景名义上约 3×30 s + 0.5 s + 1 s + 本地成本，约一分半（约 90s 量级）；退避有 ±25% 抖动，实际会上下浮动，**不是严格上限**。实测 `--connect-timeout 1` 无总超时时约 4.48 s、该次监听器观察到 3 次 accept，`--timeout 2` 则约 2.17 s；当前单测并未等默认 30s 的整轮。
- `upload`/`download` 默认 `--timeout 0` 同样无总上限（`go/internal/cli/helpers.go:268-293`）；`exec` 默认 `--timeout 30` 反而有总量闸门（但这也意味着长命令 30 s 会被杀，是另一个使用注意点）。
- OpenSSH 的 `ConnectionAttempts` 默认是 **1**（[ssh_config.5 L701-L705](https://github.com/openssh/openssh-portable/blob/7eb0ba1cbe23449ea2c52d8117f214a571b3af0c/ssh_config.5#L701-L705)），与这里固定的 3 次形成对照。

**为什么值得做**

- “轻量快速连接”的健康检查（`test`）在主机不可达时默认等一分半偏长。`--timeout` 已经能兜底，但默认值对“快速失败”不友好；用户可以自己加，但 agent 不会总是加。
- 这是一个小的控制面补齐，不需要新机制。

**建议实现（二选一，推荐前者）**

- **A. 增加 `--attempts`（默认 3，保持现状）**：四个联网子命令都注册，映射到 `ConnectOptions.Retry.MaxAttempts`；对 `upload`/`download` 同时就是整传尝试次数（现有语义一致，需在文档写清）。这样 `test --attempts 1` 可快速失败，弱网友好默认不变。
- **B. 只给 `test` 设一个默认总超时**（例如 60 s），`upload`/`download` 仍默认 0（大文件不应被默认上限误杀）。这是最小改动，但属于默认行为变更，需要单独确认。

**兼容性与风险**

- A 是纯增量 flag，默认不变，风险最低；但要明确 `--attempts` 在传输上控制“整传尝试”而非“每次尝试内拨号”（后者恒为 1）。
- B 会改变 `test` 的默认失败时间，属于用户可感知的行为变更，需要用户批准；当前默认是 **3 次有限重试**，不是“一直重试到成功”。若希望更长等待，可显式调大 `--timeout`，但重试次数仍受固定 3 次限制。

**验收**

- `test --attempts 1 --connect-timeout 1` 对 banner-less 监听器约 1 s（单次尝试）加本地成本后失败，而默认仍是 3 次。
- `--attempts 0`/负值在连接前报错退出。
- `upload --attempts 2` 的失败信息为 `attempt 2/2`，与现有 `attempt N/M` 语义一致。
- 现有重试/传输测试不变。

## 明确不做的重型机制

### 不建常驻 daemon / 连接池 / ControlMaster 式 mux

- OpenSSH 为此需要 master 进程、Unix 控制 socket、`ControlPersist` 空闲生命周期与回退逻辑（见前文链接）；Tabby 依赖长驻 GUI 进程内的 Map；Electerm 是“每终端一条连接”。本项目是短进程，照搬就要引入后台生命周期、socket 权限、清理、崩溃残留与额外攻击面。
- 收益取决于调用分布：单次 `exec` 的网络握手无法被本地代码优化掉；缓存连接只是把握手摊到多次调用上。本轮没有真实 RTT/握手测量，也没有同一主机的调用频率数据，不能判断该收益占比。
- 结论：当前证据不足以支持引入常驻机制。先测调用分布与每命令 `dial/kex/auth/session/total`；若连续调用开销显著，再评估无 daemon 的单次结构化 batch（`a && b` 是部分替代，但状态、逐命令结果、权限审计有差异）。

### 不做 Mosh 式 UDP 会话/漫游

- Mosh 的端口跳变、序号/时间戳/防重放是为交互式 UDP 会话服务的（见前文链接）。本项目是非交互、请求/响应、基于 SSH 可靠传输的 CLI；引入只会增加状态机与安全面。

### 不做终端式 TCP_NODELAY / 交互调参

- 终端软件常设 `TCP_NODELAY` 是为按键的交互延迟；Go 标准库在 `net.newTCPConn` 中已经默认 `setNoDelay(fd, true)`（本机 Go 1.23.8 源码），本项目无需再设。
- 本项目是非交互、请求/响应，SFTP 写入是 32KB 大包，Nagle 不是主要延迟来源；没有实测证据表明这里还有可观的连接建立收益。

### 不做“每次连接内的多路复用/每文件独立池”

- 现有 SFTP 已经在一条连接上做并发读写（`go/internal/ssh/sftp.go:59-68`），再叠一层池没有明显收益，反而增加连接数与认证次数。

### 不为 60 ms 本地开销降 Argon2 或落盘明文缓存

- 实测本地 vault 解密约 55 ms、密码字段再约 61 ms；这只是本地固定成本，是否占真实目标的主要开销本轮未测。
- 本轮不对 Argon2id-on-random-key 的安全收益下结论；改动它需要单独的安全评估、格式与迁移设计。可以确定的是：落盘明文缓存直接违背威胁模型，不做；本轮也不改 KDF。若将来确实要压这 60 ms，应另立安全评审项，本轮不引入新格式设计。

### 关于“batch”的诚实比较

- 不引入 daemon 的前提下，能复用连接的是“一次调用执行多条命令”。`exec --command "a && b"` 是现有部分替代，但它把多条命令合成一个 shell 状态机：无法给每条命令独立的退出码/超时/审计，前一条失败会短路后续。独立 batch 需要定义这些语义并新增参数/输出格式。当前没有调用分布数据，无法判断收益是否大于复杂度；先观察真实调用模式，再决定是否做。

## 现有设计值得保留

- **短进程、单二进制、无全局 flag**：每个子命令自带 `FlagSet`，`--help` 只读、未知参数不执行（`go/internal/cli/helpers.go:97-114`）。这是“轻量”的核心，复用方案应避免破坏它。
- **CLI 注入参数、Service 零值回退默认**：`ConnectOptions`/`ExecOptions`/`TransferOptions`/`SFTPConfig` 的模式清晰；Service 不读 CLI flag/配置目录。证据：`go/internal/ssh/client.go:335-357` 的零值回退、`go/internal/cli/exec.go:52-57` 的 CLI 组装，以及 `docs/architecture.md` 的“弱网可靠性分层/关键约束”。
- **类型驱动错误分类**：`ClassifyError` 不靠字符串匹配，区分可重试/永久错误，并驱动重试与诊断（`go/internal/ssh/errors.go:90-213`）。
- **每条路径都返回非 nil 诊断**：失败也有 stage/kind/retry/timings，便于 `--verbose`/`--json`/审计消费。
- **keepalive 探测最外层链路**：有跳板时探测跳板，符合 NAT/防火墙的空闲判定（`go/internal/ssh/client.go:121-127`）。
- **TOFU 直连与跳板共用同一策略与文件**：不会出现“跳板不校验”的缺口（`client.go:483-545`，测试 `TestBastionHostKeyVerified`）。
- **传输的单一重试预算**：外层循环是唯一重试预算，每次尝试只拨号一次，避免连接重试与传输重试相乘（`transfer.go:167-169`，测试 `TestTransferRetryCapsTotalDialAttempts`）。
- **完整落盘与大小校验**：上传/下载都不会把半截文件写到目标路径（`sftp.go:93-175`、`sftp.go:181-249`）。
- **Types 只依赖标准库**：由 `TestTypesNoCryptoImport` 强制（`client_test.go:209-241`），避免契约层跟随加密库升级。
- **测试策略**：进程内 SSH/SFTP 服务端 + 故障注入 + 时间边界断言，能在没有真实服务器的 CI 中覆盖关键路径。

## 安全旁项（按可达性）

| 项 | 可达性 | 说明与建议 |
|----|--------|------------|
| `InsecureIgnoreHostKey` 回退 | **CLI 不可达** | 仅当 `KnownHostsPath == ""` 时退化（`client.go:392-397`）；CLI 总是从非空 vault 路径派生（`helpers.go:40`、`client.go:228-234`、`config.VaultFilePath` 不会返回空）。库调用者仍可能触发；建议在 `ConnectWithDiagnostics` 对空路径直接报错或要求显式 opt-in，而不是静默忽略。 |
| Windows 上 `0600`/`0700` 不等于 ACL | **可达（共享 Windows 主机）** | `os.WriteFile(..., 0600)` 的权限位在 Windows 不会生成限制其他用户的 ACL，文件继承父目录 ACL，Go 只可靠处理只读位；测试在 Windows 跳过权限断言（`vault_test.go:137`、`vault_test.go:191`）。若 Windows 是一等目标，需文档说明依赖用户目录 ACL，或用 `icacls`/`x/sys` 加固（较重）。 |
| `add --password` 出现在 argv | **可达，已知** | 会进入 shell 历史与进程列表（`docs/security.md` 已说明）。可考虑 `--password-stdin`，但不影响当前默认。 |
| 审计记录完整命令文本 | **可达** | `AuditEntry.Command` 记录 `exec` 的原始命令（`types.go:135`、`cli/exec.go:82`）；若命令里带 token/密码，会明文进 `audit.log`。文档目前只说明 stdout/stderr 不记内容（`security.md:156`）。建议补一条“不要把秘密放进命令行”的告警，或提供可选脱敏。 |
| `buildAgentAuth` 不关闭 agent 连接 | **低（进程级）** | 每次 `Connect` 打开 `net.Dial("unix", socket)` 后不关闭（`client.go:612-625`）。CLI 进程退出即释放；库/长进程或多次重试会累积。可在认证完成后关闭，属于小清理。 |
| Windows 命名管道型 ssh-agent | **未验证** | `net.Dial("unix", socket)`（`client.go:618`）假定 `SSH_AUTH_SOCK` 是 AF_UNIX 路径；若 Windows 的 `SSH_AUTH_SOCK` 指向命名管道（如 OpenSSH for Windows），该路径会失败。需在目标 Windows 环境实测；不在本次测量范围内。 |

## 未验证边界与后续如何测

- **真实网络**：本报告没有连接真实服务器，RTT、丢包、KEX/auth 耗时、弱网重试收益都未实测。后续应在同一台客户端上对同一目标做 `--verbose` 采样，分离 `dial/kex/auth/session/total`，再判断本地 100–160 ms 是否值得优化。
- **KDF 数字的性质**：`list`/`test` 的差值包含进程启动、文件读取与调度波动；`test password` 与 `test agent` 的 61.5 ms 差值是“约一次额外 Argon2id + 拨号差异”的代理，不是纯函数微基准。若要精确归因，应单独对 `vault.DeriveKey` 做基准。
- **Windows ACL 与 agent**：研究时点未实测；Windows 命名管道型 ssh-agent 和 Unix ACL/xattr 仍需实测。
- **外部项目维护状态**：本报告只读固定 commit 的源码，不评估这些项目当前是否活跃/弃用；引用的是“模式样本”，不是“推荐依赖”。
- **SFTP 服务端差异**：POSIX rename、`MaxPacket`、并发写的实际行为只在进程内测试服务端与 `pkg/sftp` 语义下验证；真实 OpenSSH/其他 SFTP 服务端仍需抽测。

## 相关文档

- [`../architecture.md`](../architecture.md) — 分层、数据流、超时/重试/TOFU 的现状
- [`../security.md`](../security.md) — 威胁模型、凭证处理、审计
- [`../cli-reference.md`](../cli-reference.md) — 命令与 flag 参考
- [`../guides.md`](../guides.md) — 弱网排障与构建

## 附录：测量方法补充

复现基线测量时，先在独立副本检出 `6b0c0ed`，从该副本的仓库根目录进入 `go/`，再运行 `go build -o <临时目录>/ssh-skill-measure.exe ./cmd/ssh-skill`（将 `<临时目录>` 替换为实际目录），配合隔离的 `SSH_SKILL_CONFIG_DIR`。该命令只构建程序，完整测量还需按上文准备数据、监听器、预热和采样；使用其他版本、环境或负载时数字不一定相同。真实网络结论需在具备目标服务器的环境中重测。
