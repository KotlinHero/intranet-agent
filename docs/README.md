此仓库只放客户端。**系统设计在服务端仓库**：

- `intranet-portal/docs/ARCHITECTURE.md` —— 拓扑、契约、使用流程、决策清单
- `intranet-portal/docs/API.md` —— 门户 ↔ agent 的 HTTP 契约

改动本仓库前必读的两节：

| 章节 | 为什么 |
|---|---|
| ARCHITECTURE §11 客户端技术栈重估 | 解释为什么钉 Go 1.20、为什么不要 GUI、为什么只出站不入站 |
| ARCHITECTURE §10 配置归属 | 哪些配置在门户（站点/端口/上行目标），哪些必须留在本机（sshPath/密钥/token） |
