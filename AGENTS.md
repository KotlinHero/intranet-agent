# AGENTS.md — intranet-agent

跑在内网那台 Win7 台式机上的常驻服务。**没有图形界面**：站点在门户网页上管，
这里只干一件事 —— 把门户下发的期望状态收敛成一组 `ssh -R` 远程转发。

系统设计（拓扑、契约、为什么这么分层）在服务端仓库：`intranet-portal/docs/ARCHITECTURE.md`。

## ⛔ 硬约束：Go 1.20，不许动

`go.mod` 里的 `go 1.20` 是**最后能跑 Windows 7 的 Go 版本**。Go 1.21+ 的运行时依赖
Windows 8+ 的 API（`bcryptprimitives!ProcessPrng`），在 Win7 上直接起不来。

连带禁止：

- ❌ `log/slog`（1.21+）、`slices`、`maps`（1.21+）、内建 `min`/`max`（1.21+）
- ❌ 提高 `go` 指令、加 `toolchain` 指令
- ❌ cgo、任何需要编译期工具链的依赖
- ✅ 只用标准库 + `golang.org/x/sys`、`golang.org/x/crypto`
- ✅ native 隧道不依赖 Git for Windows / ssh.exe / ssh-keygen；external 只是回退

依赖用国内代理：`GOPROXY=https://mirrors.aliyun.com/goproxy/,direct`。

## 常用命令

```bash
make build        # dist/intranet-agent.exe（windows/amd64）
make build386     # 32 位（老机器）
make vet fmt
go test ./...     # 纯逻辑 + native 转发的进程内 SSH 集成测试

# CI（.github/workflows/build.yml）等价命令：把默认门户地址编进去
make VERSION=0.4.37 PORTAL=https://intranet.example.com build build386
# 产物必须改名成 intranet-agent-<版本>-windows-<arch>.exe 才能被门户认出来
```

产物 ~8MB，零运行时依赖。本机日常命令：

```bash
intranet-agent keygen --out C:\ProgramData\intranet-agent\id_ed25519
intranet-agent init --portal https://intranet.example.com --agent-token <t>
intranet-agent check            # 配置/私钥/门户/SSH 握手/转发权限
intranet-agent run              # 前台跑（服务模式下由 SCM 调它）
intranet-agent install|uninstall|logs [-f]|rollback|status|version
```

## 目录

```
cmd/agent/           子命令分发；install/uninstall 在 install_windows.go（需管理员）
internal/config/     agent.json（原子写，只存机器级配置）
internal/identity/   MachineGuid → 8 位 agentId；Fingerprint 识别克隆镜像
internal/keyfile/    私钥解析 + 公钥推导（去掉 ssh-keygen 依赖）
internal/sshtunnel/  native：x/crypto/ssh 的 tcpip-forward；external：ssh.exe 子进程
internal/compressproxy/ 站点侧 HTTP 反代：响应 gzip 之后才进隧道（只监听回环，默认开）
internal/reconcile/  每站点一个 supervisor：退避重启、3s 健康判定、状态回调
internal/portal/     门户客户端（desired 长轮询 / status / register / download）
internal/runner/     主循环：登记 → 拉期望 → 写 known_hosts → 收敛 → 上报
internal/update/     下载→校验→改名替换→退出2；计数回滚
internal/logging/    分级日志 + 文件轮转（无 slog）
internal/service/    x/sys/windows/svc 外壳
internal/installer/  一键安装的 5 步（幂等）；服务操作抽成接口便于单测
internal/console/    控制台：UTF-8 代码页、自提权、问答、等回车
.github/workflows/   CI：合并 main 自动构建双架构并上传到门户 data/agent/
```

## 硬规则（改了会出事）

1. **一条隧道一个独立连接**：native 一个站点一个 `ssh.Client`（external 一个站点一个进程）。
   不要合并成一个连接挂多个 `-R`：增删互不影响，失败互不拖累。
2. **远端绑定必须显式 `127.0.0.1`**：native 用 `Client.Listen("tcp", "127.0.0.1:<port>")`，
   external 用 `-R 127.0.0.1:<port>:<target>`。A 上只监听回环，由 portal/cloudflared 访问。
   注意 A 的 `GatewayPorts yes` 会覆盖这个请求（见 portal 仓库 `docs/OPS-LOG.md`）。
3. **主机密钥必须校验**：native 用门户下发的 `uplink.hostKeys` 写 `known_hosts`；
   门户没配时才 TOFU，并在下一次连接严格校验。**不要**为了提高成功率改用
   `InsecureIgnoreHostKey`。
4. **keepalive 不能省**：native 每 15s 发 `keepalive@openssh.com`，连续 3 次失败/10s
   无响应就断开，让 reconcile 重连。没有它，NAT 掉线后 agent 会一直"假在线"。
5. **半关闭要保留**：双向拷贝必须 `CloseWrite`，否则 HTTP keep-alive/大文件会卡住。
6. **只有活过 `healthyAfter`（3s）才算 running**：SSH 认证失败通常秒退，`Start` 成功没有意义。
7. **自动更新必须先改名再写回**：Windows 不允许覆盖正在运行的 exe（回滚同理）。
   顺序：`rename(当前 → agent.prev.exe)` → `copy(新 → 原路径)` → 写 `update.state` → `exit(2)`。
8. **退出码 2 = 请服务管理器拉起**。`install` 时用 `SetRecoveryActions` 配了 5s/15s/60s 重启，
   别改成 0/1，否则更新后不会自动换版本。
9. **回滚判据**：`pendingVersion != 当前版本` 计一次 attempt，两次就回滚。
   `ReconcileOnStart` 必须在**加载配置之前**调用（新版本连配置都解析不了也要能计一次失败）。
10. **零入站**：agent 不监听任何端口，只出站到 `portal:443` 和 `A:22`。

11. **`desired` 必须带 `agentId`、`status` 必须带 `arch`**：门户靠这两个字段把手动更新
    只发给这台机器、并按架构选包。少 `agentId` 只是暂时用不上按钮；**架构猜错会让 agent
    起不来**（回滚逻辑在新 exe 里，跑不到）。`force` 只跳过维护窗口，不跳过 sha256。
    `compressproxy` 只绑 `127.0.0.1` 的随机端口，由本机隧道反代访问，不算入站。

11. **压缩必须发生在隧道之前**：门户/Caddy 的 gzip 只压 `A→浏览器`，隧道里仍是原字节。
    所以 `ssh -R` 的转发目标默认换成本地 `compressproxy`；只压文本类 200，
    `Range`/`SSE`/`101`/已压缩/`no-transform` 一律透传，**`Host` 必须原样保留**
    （Tomcat 靠它生成 302）。要关就改 `agent.json` 的 `"compress": "off"`，不要删代理代码。

### external 回退模式额外规则

只有 `sshMode: external` 才启动子进程，以下规则才适用：

- 子进程必须 `HideWindow: true` + `CREATE_NO_WINDOW`，否则服务里每次重连都闪黑框。
- 子进程必须在 Job Object 里（`KILL_ON_JOB_CLOSE`）。Windows 子进程默认不随父进程退出，
  agent 被杀后 ssh 变孤儿会占着 A 的端口，下次启动必失败。
- `cmd.Wait()` 只能调一次：`sshtunnel.Running` 在 `Start` 里就起了等待 goroutine。

## 发布（CI）

合并到 main 后 `.github/workflows/build.yml` 自动：gofmt/vet/test → 构建 amd64+386 →
校验 PE 架构与大小 → `ssh` 把两个 exe 推到 A 的 `/opt/intranet-portal/data/agent/`。
门户 `/agent` 页面与自动更新立刻可见（agentdist 每次请求都重扫目录，不用重启容器）。

**版本号必须单调**：`0.4.<GITHUB_RUN_NUMBER>`（tag 构建用 tag 值）。不要用
`0.4.0-dev.9` 这种后缀 —— 门户的 `agentdist.CompareVersions` 只比前 3 段数字、
后缀按字典序比较，`dev.9 > dev.12` 会导致**永远不升级**（详见 portal 侧 TODO）。

## 坑（都踩过）

- `restrict` 不阻止"无 pty 执行命令"，A 侧 `authorized_keys` 必须配 `command="/bin/false"`。
- Windows 上 `os.Chmod` 只映射只读位，单测里别断言 0600（`runtime.GOOS` 判断）。
- 公钥优先读 `.pub`；没有就在进程内用 `keyfile.DerivePublic` 从私钥推导，
  **不要再调 `ssh-keygen -y`**（服务以 SYSTEM 运行，PATH 里不一定有 Git）。
- **控制台不要用 `SetConsoleOutputCP(65001)`**：Win7 中文版默认光栅字体下切 65001 会
  **整屏不渲染**（窗口空白、程序其实在等输入，实测踩过）。现在 `console.Stdout()` 用
  `WriteConsoleW`（UTF-8 → UTF-16）直接写 Unicode，既不改用户控制台设置，也不依赖字体。
- **安装诊断必须先 register 再 probe SSH**：首次安装时 A 的 authorized_keys 里还没有这把
  密钥，直接探测必然报 `unable to authenticate ... [none publickey]`（看起来像配置错了，
  其实只是顺序问题）。服务启动时 runner 会自己登记，所以这个失败不影响安装。
- **`setup` 一开始就写 `install.log`**（数据目录，不可写时退 `%TEMP%`）：双击后窗口空白、
  UAC 交接失败这类问题，只能靠这份日志留证据（记录 admin/交互/argv/每一步）。
- **克隆镜像**会让多台机器共享同一 `MachineGuid` → agentId 撞车；门户返回 409 时提示用
  `--agent-id` 指定唯一名字，不要自动重试。
- 日志文件超过 5MB 会轮转成 `.1`（只留一份）；`logs -f` 是轮询实现，不依赖任何库。
- 本机测试时 `ok := ...` 别和 `err != nil` 混着写（`Latest()` 返回 `(Artifact, bool)`）。
- native 的 `tcpip-forward` 被拒时 x/crypto 只报 `request denied by peer`，
  拿不到 sshd 的具体原因；排查时看 A 的 `auth.log`。
- `Probe` 会在 A 上申请 `127.0.0.1:0` 再立刻关闭；OpenSSH 6+ 支持。

## 测试要求

- `internal/sshtunnel`：native 必须覆盖"经隧道打通 HTTP、Stop 后端口释放、host key
  不匹配拒绝、TOFU 落盘、Probe 成功"。external 不依赖真实 ssh 的纯逻辑测试。
- `internal/compressproxy`：压缩/不压（不收 gzip、q=0、<1KB、Range、HEAD、SSE、304、
  `no-transform`、已压缩）、`Host` 透传、上游不可达 502、压缩后仍逐块流式，
  以及"经隧道取回 gzip、解压等于原文"的集成用例。
- `internal/reconcile`：用假 `Starter`/`Proc` 覆盖启动、参数变化重建、异常退出退避、
  `StopAll`；不要依赖真实 ssh。
- `internal/update`：覆盖版本比较、时间窗（含跨零点）、checksum 不符不改 exe、
  窗口外跳过、`ReconcileOnStart` 的清理/计数/回滚三态、`ManualRollback`。
- `internal/config`：默认 native、external 缺 `sshPath` 报错。
- 涉及 Windows 行为（Job Object、改名替换）的逻辑尽量抽成纯函数，单测在任意平台都能跑。

## 提交

中文提交信息，`type(scope): 摘要` + bullet 说明**为什么**。不要提交 `dist/`。
改了协议/端口/安全模型，同步更新 `intranet-portal/docs/API.md` 并在 `intranet-portal/docs/TODO.md` 勾掉条目。

## 已知限制（别当成 bug 修）

- 新版本如果连 `main()` 都跑不到（缺 DLL / 立即崩溃），agent 自己无法计数回滚；
  需要人工在服务停止时把 `agent.prev.exe` 改名回 `intranet-agent.exe`。
- exe 必须在**可写目录**（`C:\ProgramData\intranet-agent\`），放 `Program Files` 下更新会失败。
- 更新瞬间所有隧道会断 1–3 秒（进程重启），所以默认只在 `02:00-05:00` 做。
- native 使用 Go 自己的 SSH 实现，不支持 `~/.ssh/config`、ProxyCommand、agent forwarding；
  当前场景不需要。
