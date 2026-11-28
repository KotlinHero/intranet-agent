# intranet-agent

内网站点机（那台 Win7 台式机）上的常驻服务：从门户拉取"这台机器应该对外提供哪些站点"，
把它们各自拉成一条 `ssh -N -R 127.0.0.1:<port>:<内网地址>` 隧道，并上报状态。

**没有图形界面。** 站点管理在门户网页上做，这里只负责"收敛到期望状态"。

```
portal ──GET /api/agent/desired（长轮询）──▶ agent ──diff──▶ N 条 ssh -R 进程
   ▲                                          │
   └──────────POST /api/agent/status──────────┘
```

## ⚠️ 硬约束（改代码前必读）

| 约束 | 说明 |
|---|---|
| **Go 1.20** | 最后一个支持 Windows 7 的版本。`go.mod` 里那行**不要动**。 |
| **不能用 `log/slog`、`slices`、`maps`、内建 `min`/`max`** | 都是 1.21+ 的东西，编译会过但语义/兼容性会把人带沟里 |
| **只用标准库 + `golang.org/x/sys`** | 单 exe、零运行时依赖才有意义；依赖越少，医院机器上越不容易出事 |
| **子进程必须隐藏窗口** | 服务里 `exec.Command` 起 `ssh.exe` 不带 `HideWindow`，会闪黑框（见 `internal/sshtunnel`） |
| **零入站** | agent 不监听任何端口，只出站：`portal:443` 和 `A:22` |

## 当前状态

| 能力 | 状态 |
|---|---|
| `go.mod` 钉 1.20 + 目录骨架 | ✅ |
| 配置（`agent.json`，原子写） | ✅ |
| 身份（`MachineGuid` → 8 位 agentId） | ✅ |
| `keygen`（生成 ed25519 密钥并打印 OpenSSH 公钥） | ✅ |
| `ssh` 子进程封装（隐藏窗口、可停） | ✅ |
| 门户客户端（`desired` 长轮询 / `status` / `register`） | ✅ |
| 调和循环（期望状态 → 进程集合，指数退避，状态上报） | ✅ |
| Windows 服务（`svc.Run` + `install`/`uninstall` + 崩溃自动重启） | ✅ |
| `check` / `status` 诊断 | ✅ |
| 孤儿进程治理（Job Object：agent 死掉时 ssh 一起死） | ✅ |
| 子进程 stderr 回传（认证失败 / 端口被占能看出来） | ✅ |
| `logs` / `rollback` / 自动更新 | ⬜ M3 |

### 已验证（本机 + 真机 A）

- `keygen` → `init` → `check` → `run` 全流程；公钥经 portal 写进 A 的 authorized_keys
- A 上出现 `127.0.0.1:20000` 监听，`curl` 打通到本机假上游
- **门户 → 隧道 → 内网 全链路**：`Host: demo.example.com` 经 portal 反代到
  A 的 `127.0.0.1:20000`，再由 ssh 隧道回到测试机，页面 Host 透传正确
- 网页新增站点 → **150ms 内** agent 收到期望状态、起隧道（长轮询）
- 杀掉 agent → Job Object 生效，ssh 子进程全部退出、A 上端口立即释放

## CLI（目标形态）

```
intranet-agent version                     打印版本
intranet-agent keygen      [--out 路径]    生成 ed25519 密钥，打印可粘贴到 A 的公钥
intranet-agent init        [flags]         写 agent.json（portal 地址 / token / sshPath / 密钥）
intranet-agent check                       诊断：HTTPS、SSH 认证、端口绑定
intranet-agent install                     注册并启动 Windows 服务
intranet-agent uninstall                   停止并移除服务
intranet-agent status                      打印各站点隧道状态
intranet-agent logs        [-f]            查看本地日志
intranet-agent rollback                    回滚到上一个版本
intranet-agent run                         前台运行（调试用，服务内部也走这条）
```

## 目录

```
cmd/agent/             CLI 入口与子命令分发
internal/config/       agent.json（%ProgramData%\intranet-agent）
internal/identity/     MachineGuid → agentId
internal/sshtunnel/    单条 ssh -R 子进程的启停与监督
internal/portal/       门户 API 客户端（Access Service Token）
internal/service/      Windows 服务外壳（golang.org/x/sys/windows/svc）
```

## 构建

```bash
make build        # 产出 dist/intranet-agent.exe（默认 amd64）
make build386     # 32 位（老机器）
make vet fmt
```

交叉编译同样可行：`GOOS=windows GOARCH=amd64 go build ./cmd/agent`，不需要 CGO。

## 部署（M2 完成后的目标形态）

```
scp dist\intranet-agent.exe   B:C:\ProgramData\intranet-agent\
intranet-agent init --portal https://intranet.example.com --token <Access Service Token>
intranet-agent install
```
