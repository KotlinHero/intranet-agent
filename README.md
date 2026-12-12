# intranet-agent

内网站点机（那台 Win7 台式机）上的常驻服务：从门户拉取"这台机器应该对外提供哪些站点"，
把它们各自拉成一条 `ssh -R 127.0.0.1:<port>:<内网地址>` 隧道，并上报状态。

**没有图形界面。** 站点管理在门户网页上做，这里只负责"收敛到期望状态"。

```
portal ──GET /api/agent/desired（长轮询）──▶ agent ──diff──▶ N 条远程转发
   ▲                                          │
   └──────────POST /api/agent/status──────────┘
```

## ⚠️ 硬约束（改代码前必读）

| 约束 | 说明 |
|---|---|
| **Go 1.20** | 最后一个支持 Windows 7 的版本。`go.mod` 里那行**不要动**。 |
| **不能用 `log/slog`、`slices`、`maps`、内建 `min`/`max`** | 都是 1.21+ 的东西，编译会过但语义/兼容性会把人带沟里 |
| **只用标准库 + `golang.org/x/sys` + `golang.org/x/crypto`** | 单 exe、零运行时依赖才有意义；依赖越少，医院机器上越不容易出事 |
| **native 模式不依赖外部 ssh** | 进程内用 `x/crypto/ssh` 做 `tcpip-forward`；Git for Windows 只是 external 回退模式的可选项 |
| **零入站** | agent 不监听任何端口，只出站：`portal:443` 和 `A:22` |

## 当前状态

| 能力 | 状态 |
|---|---|
| `go.mod` 钉 1.20 + 目录骨架 | ✅ |
| 配置（`agent.json`，原子写） | ✅ |
| 身份（`MachineGuid` → 8 位 agentId） | ✅ |
| `keygen`（生成 ed25519 密钥、写 `.pub`） | ✅ |
| **native 隧道（进程内 SSH 远程转发）** | ✅ 默认 |
| external 隧道（`ssh.exe`，旧实现回退） | ✅ 保留 |
| 门户客户端（`desired` 长轮询 / `status` / `register`） | ✅ |
| 调和循环（期望状态 → 连接集合，指数退避，状态上报） | ✅ |
| Windows 服务（`svc.Run` + `install`/`uninstall` + 崩溃自动重启） | ✅ |
| `check` / `status` 诊断（含真实 SSH 探测） | ✅ |
| 自动更新（下载→sha256→改名替换→退出2→SCM 拉起，失败两次回滚） | ✅ |
| `logs`（含 -f 跟踪）/ `rollback` | ✅ |
| 站点侧响应压缩（隧道前 gzip，隧道提速 2–5x） | ✅ 默认开 |

## SSH 实现：native（默认）vs external

### native（推荐，默认）

- 用 `golang.org/x/crypto/ssh` 的 `Client.Listen("tcp", "127.0.0.1:<port>")` 发起
  `tcpip-forward`，等价于 `ssh -R`；Accept 到 A 上进来的连接后，从本机
  `net.Dial` 到内网 target，双向拷贝。
- **不需要 Git for Windows、ssh.exe、ssh-keygen**，服务里也没有子进程，
  不再需要 Job Object / HideWindow / 孤儿进程治理。
- **主机密钥**：门户在 `desired.uplink.hostKeys` 里下发 A 的 host key，agent 写
  `known_hosts` 后严格校验；门户没配时退回 TOFU（首次接受并记录，之后严格）。
  密钥不匹配会直接失败并在状态里报出来。
- **keepalive**：每 15s 发 `keepalive@openssh.com`，连续 3 次失败或 10s 无响应就断开，
  由 reconcile 退避重连。
- **半关闭**：双向拷贝使用 `CloseWrite`，避免 HTTP keep-alive/大文件导出卡住。
- **一条隧道一个 `ssh.Client`**：某条端口绑定失败或断开不影响其他站点。

### external（旧实现，回退用）

`agent.json` 里 `"sshMode": "external"` 时，起 Git Bash 的 `ssh.exe`：

```
ssh -N -T -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 ...
    -R 127.0.0.1:<port>:<target> tunnel@A
```

只有这个模式需要 `sshPath`，也只有这个模式保留 Job Object（`KILL_ON_JOB_CLOSE`）
和 `CREATE_NO_WINDOW`。Win7 上 Git for Windows 最后可用的版本是 **2.46.2**。

### 配置里的相关字段

```json
{
  "sshMode": "native",
  "sshPath": "C:\\Program Files\\Git\\usr\\bin\\ssh.exe",
  "sshKeyPath": "C:\\ProgramData\\intranet-agent\\id_ed25519",
  "knownHostsPath": "C:\\ProgramData\\intranet-agent\\known_hosts"
}
```

- `sshMode` 缺省 `native`；改 `external` 可回退。
- native 缺省 `knownHostsPath = <配置目录>/known_hosts`。
- `sshPath` 在 native 下忽略。

## 站点侧压缩：gzip 发生在进隧道之前

隧道是整条链路唯一的瓶颈（B 的上行实测 12–76 KB/s），而门户在隧道另一端，它的
gzip 只能压 `A→浏览器` 那一段。所以两种隧道默认都会先在 B 上起一个只监听
`127.0.0.1` 的 HTTP 反代（`internal/compressproxy`），把 `ssh -R` 的转发目标指向它：

```
A:20011 ──SSH──▶ 127.0.0.1:<随机端口>（compressproxy）──▶ <target>
```

- 只压「客户端接受 gzip + 200 + 文本类 MIME/扩展名 + 无 Content-Encoding + 无 Range」的
  响应；101 升级、`text/event-stream`、`no-transform`、已压缩、小于 1 KB 的一律原样透传。
- 删 `Content-Length`、加 `Vary: Accept-Encoding`，其余头（含 `Location`）不动；
  `Host` 原样透传 —— 老 Tomcat 靠它生成绝对跳转。
- 代理启动失败不致命：自动回退直连，站点照常可用（日志里能看到原因）。
- 关闭：`agent.json` 里 `"compress": "off"`（也认 `false`），重启服务生效。

实测压缩比：`font-awesome.css` 39 745 → 7 508 B，`ext-all.js` 717 499 → 约 190–200 KB。
门户 / Caddy 不需要任何改动：它们看到的是标准的 `Content-Encoding: gzip`。

## CLI

```
intranet-agent                       无参数/双击 = 交互式安装（等同于 setup）
intranet-agent setup       [--portal URL] [--agent-token T] [--dir 目录]
                           [--force] [--yes] [--skip-probe]
intranet-agent version
intranet-agent keygen      [--out 路径]
intranet-agent init        --portal URL [--agent-token T] [--ssh-mode native|external]
                           [--ssh-path 路径] [--known-hosts 路径] [--dir 目录]
intranet-agent check       诊断：配置 / 私钥 / 门户 / SSH 握手 / 端口转发权限
intranet-agent install     注册并启动 Windows 服务（管理员）
intranet-agent uninstall   停止并移除服务（管理员）
intranet-agent status      打印各站点隧道状态
intranet-agent logs        [-f]
intranet-agent rollback
intranet-agent run         前台运行（调试用，服务内部也走这条）
```

`keygen` 会同时写 `<私钥>.pub`；登记时 agent 从私钥在进程内推导公钥，
不再依赖 `ssh-keygen`。

## 目录

```
cmd/agent/             CLI 入口与子命令分发
internal/config/       agent.json（原子写）
internal/installer/    一键安装：幂等的 5 步（密钥→复制自身→配置→诊断→服务）
internal/console/      控制台：UTF-8 代码页、自提权、问答、等回车
internal/identity/     MachineGuid → agentId
internal/keyfile/      私钥解析 / 公钥推导（进程内）
internal/sshtunnel/    native（x/crypto/ssh）+ external（ssh.exe）两种实现
internal/compressproxy/ 站点侧 HTTP 反代：响应先 gzip 再进隧道（只监听回环）
internal/reconcile/    每站点一个 supervisor：退避重启、3s 健康判定
internal/portal/       门户客户端（desired / status / register / download）
internal/runner/       主循环：登记 → 拉期望 → 收敛 → 上报；写 known_hosts
internal/update/       下载→校验→改名替换→退出2；计数回滚
internal/logging/      分级日志 + 文件轮转（无 slog）
internal/service/      x/sys/windows/svc 外壳
```

## 构建

```bash
PORTAL=https://intranet.example.com make build     # dist/intranet-agent.exe（amd64）
PORTAL=https://intranet.example.com make build386  # 32 位（老机器）
make vet fmt
go test ./...     # 纯逻辑 + native 转发的进程内 SSH 集成测试
```

`PORTAL` 会以 `-X main.defaultPortal=` 编进二进制，安装时作为默认门户地址（回车即用）；
不传也能跑，只是会多问一次。

交叉编译同样可行：`GOOS=windows GOARCH=amd64 go build ./cmd/agent`，不需要 CGO。
native 模式走 Go 自己的 crypto/SSH 实现，不依赖 Win7 的 SChannel 或外部 OpenSSH。

## 发布（GitHub Actions）

合并 PR 到 `main` 后自动：`gofmt`/`go vet`/`go test` → 构建 amd64 + 386 →
校验 PE 架构与大小 → 通过 ssh 把两个 exe 推到门户的 `<data>/agent/`。
门户 `/agent` 页面和 agent 自动更新立刻能看到（agentdist 每次请求重扫目录，不复位容器）。

产物文件名必须符合 `intranet-agent-<版本>-windows-<arch>.exe`，否则 A 侧接收器会拒收。

**版本号**：合并到 main 用 `0.4.<GITHUB_RUN_NUMBER>`（仓库级单调递增）；打 tag `vX.Y.Z` 时用
tag 值，并额外附一份 GitHub Release。不要用 `0.4.0-dev.9` 这类后缀 —— 门户的
`agentdist.CompareVersions` 只比前 3 段数字、后缀按字典序（`dev.9 > dev.12`），会导致永不升级。

需要配置的仓库 Secrets / Variables（详见 portal 仓库 README 的"自动构建与部署"）：

| 名称 | 类型 | 说明 |
|---|---|---|
| `DEPLOY_HOST` / `DEPLOY_USER` / `DEPLOY_SSH_KEY` / `DEPLOY_KNOWN_HOSTS` | Secret | A 的地址与部署密钥（默认 root 的强制命令密钥，无 shell） |
| `PORTAL_URL` | Variable | `https://<门户域名>`，编译进 exe 当安装时的默认值 |
| `DEPLOY_ENABLED` | Variable | 设为 `false` 可一键停止上传 |

## 部署（一键）

**产物就是安装器**：agent 是控制台子系统程序，双击即弹终端。门户登录后的 `/agent` 页面
（`intranet-portal` 仓库）直接下发这个 exe —— 与自动更新用的是同一个文件，不存在版本漂移。

```
双击 intranet-agent.exe
  → [非管理员] 用 runas 重新拉起自己（UAC）
  → 问三项：门户地址（默认由 PORTAL 编入）、AGENT_TOKEN、数据目录
  → [1/5] 生成 ed25519 密钥（已存在则保留）
  → [2/5] 复制自身到 %ProgramData%\intranet-agent（服务必须从这里运行）
  → [3/5] 写 agent.json（保留 agentId 与已配置的字段）
  → [4/5] 诊断：拉期望状态 + SSH 握手 + 申请转发端口（失败不阻塞安装）
  → [5/5] 注册/重启 Windows 服务
  → 按回车关闭窗口
```

过程同时写入 `<数据目录>\install.log`（默认 `C:\ProgramData\intranet-agent\install.log`，
非管理员时落在 `%TEMP%`）。窗口出现异常时先看这个文件。

> 输出走 `WriteConsoleW` 而不是切代码页：Win7 中文版的控制台在默认光栅字体下切到
> UTF-8（65001）会**整屏不出字**，看起来就是"窗口空着、其实在等你输入门户地址"。

每一步都幂等，重跑只会更新变化的部分 —— "改令牌 / 换门户 / 升级版本"都是同一个动作。
脚本里无交互安装：

```bat
intranet-agent.exe setup --portal https://intranet.example.com --agent-token <T> --yes
```

external 回退时额外加 `--ssh-mode external --ssh-path "C:/Program Files/Git/usr/bin/ssh.exe"`。

仍然可以手工分步（`keygen` → `init` → `check` → `install`），但 `setup` 覆盖同样的能力，
且不会因为"已经装过"而报错。

## 已验证

- native 隧道：在进程内起一个最小 sshd（支持 `tcpip-forward` / `forwarded-tcpip`），
  从 A 侧端口经隧道打通本机 HTTP，`Stop` 后端口释放；主机密钥不匹配会拒绝；TOFU 会落盘。
- 旧流程：`keygen` → `init` → `check` → `run`；门户 → 隧道 → 内网全链路；
  杀 agent 后隧道断开、A 上端口释放。
- 站点侧压缩：进程内 sshd + 假上游，验证"经隧道取回的是 gzip、解压等于原文"、
  `Host` 透传、`compress: off` 时保持原字节；压缩层覆盖 Range/HEAD/SSE/304/
  `no-transform`/已压缩/小响应与流式刷新。
- **B 机（Win7）上的真实压缩效果需要用真机验证一次**（CPU、老应用的异常响应）。
- **A 真机上的 native 转发仍需在 Win7/B 机上线时实测一次**（算法、`restrict,port-forwarding`、
  `GatewayPorts no`）。

## 自动更新的行为

1. 门户 `desired.agent` 里给出 `targetVersion` / `sha256` / `downloadPath`；
2. 只在 `updateWindow`（默认 `02:00-05:00`）内执行，`"always"` 可关掉限制；
3. 下载走已认证的门户客户端，流式算 sha256，校验不过直接丢弃；
4. 当前 exe 改名为 `agent.prev.exe` → 新文件写回原路径 → 写 `update.state` → **退出码 2**；
5. `install` 时配好的 SCM 恢复策略用新 exe 拉起；新版本启动时清理 `agent.prev.exe`；
6. 连续两次没能换成新版本 → 自动回滚并再次退出 2。

**手动更新**：门户 `/agent` 页面上的「立即更新」走同一条流程，只是 `desired.agent` 里多一个
`"force": true` —— agent 跳过 `updateWindow` 立即执行。门户按本机上报的 `arch` 选包，
所以 `desired` 会带 `agentId`、`status` 会带 `arch`；版本追平后门户自动清掉请求。

**注意**：exe 必须放在可写目录（`C:\ProgramData\intranet-agent\`），
放 `Program Files` 下会因为无写权限而更新失败。

## License

MIT —— 见 [LICENSE](LICENSE)。