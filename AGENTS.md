# AGENTS.md — intranet-agent

跑在内网那台 Win7 台式机上的常驻服务。**没有图形界面**：站点在门户网页上管，
这里只干一件事 —— 把门户下发的期望状态收敛成一组 `ssh -N -R` 进程。

系统设计（拓扑、契约、为什么这么分层）在服务端仓库：`intranet-portal/docs/ARCHITECTURE.md`。

## ⛔ 硬约束：Go 1.20，不许动

`go.mod` 里的 `go 1.20` 是**最后能跑 Windows 7 的 Go 版本**。Go 1.21+ 的运行时依赖
Windows 8+ 的 API（`bcryptprimitives!ProcessPrng`），在 Win7 上直接起不来。

连带禁止：

- ❌ `log/slog`（1.21+）、`slices`、`maps`（1.21+）、内建 `min`/`max`（1.21+）
- ❌ 提高 `go` 指令、加 `toolchain` 指令
- ❌ cgo、任何需要编译期工具链的依赖
- ✅ 只用标准库 + `golang.org/x/sys`、`golang.org/x/crypto`（仅 `keygen` 用 ssh 序列化）

依赖用国内代理：`GOPROXY=https://mirrors.aliyun.com/goproxy/,direct`。

## 常用命令

```bash
make build        # dist/intranet-agent.exe（windows/amd64）
make build386     # 32 位（老机器）
make vet fmt
go test ./...     # 纯逻辑单测（reconcile / update），不需要 Windows
```

产物 ~6.6MB，零运行时依赖。本机日常命令：

```bash
intranet-agent keygen --out C:\ProgramData\intranet-agent\id_ed25519
intranet-agent init --portal https://intranet.example.com --agent-token <t> \
                   --ssh-path "C:\Program Files\Git\usr\bin\ssh.exe"
intranet-agent check            # 诊断：配置/ssh/密钥/门户/下发内容
intranet-agent run              # 前台跑（服务模式下由 SCM 调它）
intranet-agent install|uninstall|logs [-f]|rollback|status|version
```

## 目录

```
cmd/agent/           子命令分发；install/uninstall 在 install_windows.go（需管理员）
internal/config/     agent.json（原子写，只存机器级配置）
internal/identity/   MachineGuid → 8 位 agentId；Fingerprint 识别克隆镜像
internal/sshtunnel/  单条 ssh -N -R 子进程；stderr 尾部；Windows Job Object
internal/reconcile/  每站点一个 supervisor：退避重启、3s 健康判定、状态回调
internal/portal/     门户客户端（desired 长轮询 / status / register / download）
internal/runner/     主循环：登记 → 拉期望 → 收敛 → 上报；自动更新入口
internal/update/     下载→校验→改名替换→退出2；计数回滚
internal/logging/    分级日志 + 文件轮转（无 slog）
internal/service/    x/sys/windows/svc 外壳
```

## 硬规则（改了会出事）

1. **一条隧道一个进程**，不要合并成一个 ssh 挂多个 `-R`：增删互不影响，失败互不拖累。
2. **`-R` 显式绑 `127.0.0.1`**：A 上只监听回环，由 portal/cloudflared 访问。
   注意 A 的 `GatewayPorts yes` 会覆盖这个请求（见 portal 仓库 `docs/OPS-LOG.md`）。
3. **子进程必须 `HideWindow: true` + `CREATE_NO_WINDOW`**，否则服务里每次重连都闪黑框。
4. **子进程必须在 Job Object 里**（`KILL_ON_JOB_CLOSE`）。Windows 子进程默认不随父进程退出，
   agent 被杀后 ssh 变孤儿会占着 A 的端口，下次启动必失败（`remote port forwarding failed`）。
5. **`cmd.Wait()` 只能调一次**：`sshtunnel.Running` 在 `Start` 里就起了等待 goroutine，
   其他调用方一律等 `done` 通道；不要在 `Stop` 里再 Wait。
6. **只有活过 `healthyAfter`（3s）才算 running**：ssh 认证失败通常秒退，`Start` 成功没有意义。
7. **自动更新必须先改名再写回**：Windows 不允许覆盖正在运行的 exe（回滚同理）。
   顺序：`rename(当前 → agent.prev.exe)` → `copy(新 → 原路径)` → 写 `update.state` → `exit(2)`。
8. **退出码 2 = 请服务管理器拉起**。`install` 时用 `SetRecoveryActions` 配了 5s/15s/60s 重启，
   别改成 0/1，否则更新后不会自动换版本。
9. **回滚判据**：`pendingVersion != 当前版本` 计一次 attempt，两次就回滚。
   `ReconcileOnStart` 必须在**加载配置之前**调用（新版本连配置都解析不了也要能计一次失败）。
10. **零入站**：agent 不监听任何端口，只出站到 `portal:443` 和 `A:22`。

## 坑（都踩过）

- `restrict` 不阻止"无 pty 执行命令"，A 侧 `authorized_keys` 必须配 `command="/bin/false"`。
- Windows 上 `os.Chmod` 只映射只读位，单测里别断言 0600（`runtime.GOOS` 判断）。
- 同一把私钥如果同时存在于 token 文件和 `.pub`，优先用 `.pub`；都没有则调 `ssh-keygen -y`
  （Git Bash 自带），失败要给出"重新 keygen"的明确提示。
- **克隆镜像**会让多台机器共享同一 `MachineGuid` → agentId 撞车；门户返回 409 时提示用
  `--agent-id` 指定唯一名字，不要自动重试。
- 日志文件超过 5MB 会轮转成 `.1`（只留一份）；`logs -f` 是轮询实现，不依赖任何库。
- 本机测试时 `ok := ...` 别和 `err != nil` 混着写（`Latest()` 返回 `(Artifact, bool)`）。

## 测试要求

- `internal/reconcile`：用假 `Starter`/`Proc` 覆盖启动、参数变化重建、异常退出退避、
  `StopAll`；不要依赖真实 ssh。
- `internal/update`：覆盖版本比较、时间窗（含跨零点）、checksum 不符不改 exe、
  窗口外跳过、`ReconcileOnStart` 的清理/计数/回滚三态、`ManualRollback`。
- 涉及 Windows 行为（Job Object、改名替换）的逻辑尽量抽成纯函数，单测在任意平台都能跑。

## 提交

中文提交信息，`type(scope): 摘要` + bullet 说明**为什么**。不要提交 `dist/`。
改了协议/端口/安全模型，同步更新 `intranet-portal/docs/API.md` 并在 `intranet-portal/docs/TODO.md` 勾掉条目。

## 已知限制（别当成 bug 修）

- 新版本如果连 `main()` 都跑不到（缺 DLL / 立即崩溃），agent 自己无法计数回滚；
  需要人工在服务停止时把 `agent.prev.exe` 改名回 `intranet-agent.exe`。
- exe 必须在**可写目录**（`C:\ProgramData\intranet-agent\`），放 `Program Files` 下更新会失败。
- 更新瞬间所有隧道会断 1–3 秒（进程重启），所以默认只在 `02:00-05:00` 做。
