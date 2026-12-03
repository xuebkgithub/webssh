# WebSSH

个人使用的轻量级 Web SSH 工作台。状态：阶段 0（Vaultwarden 接入验证）和阶段 1（单机 Agent）的功能已完成，部分验收项还需要在真实主机和其他系统上实测；阶段 2（中继）尚未开始。进度见[开发计划](docs/开发计划.md)。

- **Agent**：装在自己的电脑上，提供浏览器界面并执行 SSH；同时作为出口节点，让本账号的其他 Agent 经它连入所在网络。
- **Relay Server**：对接两台 Agent 的连接，只转发密文。用 Docker 部署，经 Cloudflare Tunnel 对外。
- **保险库**：资产和凭据全部存为自建 Vaultwarden 里的加密条目。

## 构建与运行

需要 Go 1.27、Node 25、pnpm 10。

```sh
make all                 # 构建前端并嵌入，产出 bin/webssh-agent
bin/webssh-agent         # 启动后在浏览器打开 http://127.0.0.1:8722
make test                # 单元测试、集成测试、前端类型检查
make cross               # 交叉编译六个平台的 Agent 到 dist/
```

日常使用时注册成登录自启：

```sh
bin/webssh-agent install     # 复制到固定位置、注册自启并启动
bin/webssh-agent uninstall   # 移除，数据目录保留
```

首次打开时填写 Vaultwarden 地址和账号邮箱，再用主密码登录。数据目录默认在用户配置目录下的 `webssh`，可用 `-data` 指定。

集成测试需要一个本机的临时 Vaultwarden，地址写在 `dev.env` 的 `WEBSSH_LOCAL_VW_URL`，没有启动时这部分测试自动跳过：

```sh
docker run -d --name webssh-dev-vaultwarden -p 127.0.0.1:18480:80 \
  -e SIGNUPS_ALLOWED=true -e I_REALLY_WANT_VOLATILE_STORAGE=true \
  -e LOGIN_RATELIMIT_MAX_BURST=1000 -e LOGIN_RATELIMIT_SECONDS=1 vaultwarden/server:latest
```

前端开发：先启动 Agent，再在 `web/` 下执行 `pnpm dev`。

## 代码结构

| 目录 | 内容 |
|---|---|
| `cmd/agent` | Agent 入口 |
| `cmd/vaultcheck` | 阶段 0 的验证工具，对 `dev.env` 里的账号做登录、读写和离线检查 |
| `internal/vault` | Bitwarden 客户端、加解密、本地密文缓存 |
| `internal/asset` | 条目与资产的互转 |
| `internal/sshx` | SSH 连接、主机公钥校验、终端 |
| `internal/session` | 会话保持、附着与重放、流量控制、空闲回收 |
| `internal/webapi` | 本地 HTTP / WebSocket 接口、登录、安全校验 |
| `internal/config` | 本机配置文件 |
| `internal/update` | 版本清单签名校验、下载、替换自身、回滚 |
| `internal/service` | 注册和移除登录自启（launchd、systemd、计划任务） |
| `cmd/release` | 发布工具：生成密钥、生成并签名版本清单 |
| `web` | Vue 3 前端，构建产物嵌入 Agent |

## 文档

| 文档 | 内容 |
|---|---|
| [架构方案](docs/架构方案.md) | 已确认的决定、组成、保险库、中继、路由、会话、更新 |
| [接口与协议](docs/接口与协议.md) | Bitwarden 子集、条目字段、本地接口、终端数据流、Relay 协议、隧道 |
| [部署与更新](docs/部署与更新.md) | Relay 的 Docker 部署、Agent 安装、发布流程、自动更新 |
| [开发计划](docs/开发计划.md) | 分阶段任务、验收项、已知风险 |
| [阶段 0 验证记录](docs/阶段0-验证记录.md) | Vaultwarden 接入的实测结果、与草案的差异、风险 |
| [v0.1 技术设计方案](docs/历史/v0.1-技术设计方案.md) | 最初的讨论稿，已被取代 |
