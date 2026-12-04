# WebSSH

个人使用的轻量级 Web SSH 工作台。状态：阶段 0（Vaultwarden 接入验证）、阶段 1（单机 Agent）和阶段 2（中继）的功能都已写完，v0.1.0 已发布，Relay 已经过 Cloudflare Tunnel 部署并连通。还没有实测的：两个 Agent 在不同网络时的中继、Linux 和 Windows 上的安装；目前经 Cloudflare 的延迟偏高。进度见[开发计划](docs/开发计划.md)。

- **Agent**：装在自己的电脑上，提供浏览器界面并执行 SSH；同时作为出口节点，让本账号的其他 Agent 经它连入所在网络。
- **Agent 之间的连接**：默认走内嵌的 Tailscale，两台 Agent 优先直连。自建的 **Relay Server**（Docker 部署，经 Cloudflare Tunnel 对外）保留为备用，默认禁用。
- **保险库**：资产和凭据全部存为自建 Vaultwarden 里的加密条目。

## 构建与运行

需要 Go 1.27、Node 25、pnpm 10。

```sh
make all                 # 构建前端并嵌入，产出 bin/webssh-agent 和 bin/webssh-relay
bin/webssh-agent         # 启动后在浏览器打开 http://127.0.0.1:8722
make test                # 单元测试、集成测试、前端类型检查
make cross               # 交叉编译六个平台的 Agent 到 dist/
make relay-image         # 本机架构的 Relay 镜像 webssh-relay:dev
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

## 出口节点

连不到的内网主机，经另一台装了 Agent 的机器（出口节点）转发。Agent 之间默认走内嵌的 Tailscale：

1. 在 Tailscale 后台的访问策略里声明标签 `tag:webssh`，见 [Tailscale 接入方案](docs/Tailscale接入方案.md)第 5 节。
2. 在每台要用这条路的 Agent 上点"节点"，再点"加入 Tailscale 网络"，在浏览器里打开显示的链接登录一次。
3. 在内网里那台机器的 Agent 上点"把本机登记为出口节点"。之后它开机自动上线，不需要输入主密码。
4. 其他 Agent 连接资产时，直连不通就自动经出口节点；标签上显示"直连"、"经 <节点名> · P2P"或"经 <节点名> · DERP(<区域>)"。

也可以在"节点"里把传输方式切到"自建 Relay"，部署步骤见[部署与更新](docs/部署与更新.md)第 1 节。两种传输之间不自动回退。

## 代码结构

| 目录 | 内容 |
|---|---|
| `cmd/agent` | Agent 入口 |
| `cmd/relay` | Relay 入口：读 `relay.toml`、健康检查、新版本提示 |
| `cmd/vaultcheck` | 阶段 0 的验证工具，对 `dev.env` 里的账号做登录、读写和离线检查 |
| `internal/vault` | Bitwarden 客户端、加解密、本地密文缓存 |
| `internal/asset` | 条目与资产的互转 |
| `internal/sshx` | SSH 连接、主机公钥校验、终端 |
| `internal/session` | 会话保持、附着与重放、流量控制、空闲回收 |
| `internal/ipc` | 主进程与会话进程之间的内部接口：套接字、令牌、消息 |
| `internal/hold` | 会话进程：持有终端会话；出口端持有到目标主机的连接或本机的 shell（远程终端） |
| `internal/resume` | 续传协议：载体断开后能接着用的字节流 |
| `internal/localterm` | 本机终端：在伪终端里启动 shell |
| `internal/webapi` | 本地 HTTP / WebSocket 接口、登录、安全校验 |
| `internal/relay` | Relay 服务端：节点登记、配对转发、令牌、限额、心跳 |
| `internal/tunnel` | Agent 间隧道：出口节点（服务端）、发起端拨号与复用；传输可替换 |
| `internal/tsnode` | 内嵌的 Tailscale 节点：入网、登出、在 tailnet 上监听和拨号、路径查询 |
| `internal/node` | 保险库里的配置条目 `webssh:config`、本机出口节点的登记与启动 |
| `internal/config` | 本机配置文件 |
| `internal/logx` | 统一日志：写文件并轮转、内存里保留最近一段供界面读取 |
| `internal/update` | 版本清单签名校验、下载、替换自身、回滚 |
| `internal/service` | 注册和移除登录自启（launchd、systemd、计划任务） |
| `cmd/release` | 发布工具：生成密钥、生成并签名版本清单 |
| `web` | Vue 3 前端，构建产物嵌入 Agent |
| `Dockerfile`、`deploy/` | Relay 镜像和 compose 示例 |

## 文档

| 文档 | 内容 |
|---|---|
| [架构方案](docs/架构方案.md) | 已确认的决定、组成、保险库、中继、路由、会话、更新 |
| [接口与协议](docs/接口与协议.md) | Bitwarden 子集、条目字段、本地接口、终端数据流、Relay 协议、隧道 |
| [部署与更新](docs/部署与更新.md) | Relay 的 Docker 部署、Agent 安装、发布流程、自动更新 |
| [Tailscale 接入方案](docs/Tailscale接入方案.md) | 用内嵌 Tailscale 取代 Relay + Cloudflare：决定、设计、准备工作和验收项。代码已实现，尚未在真实网络上验收 |
| [日志、会话持久化与终端方案](docs/日志与会话持久化方案.md) | 日志与网络诊断、会话进程、续传协议、本机终端与远程终端的决定和设计。远程终端和 Tailscale P2P 的研究还没有做 |
| [开发计划](docs/开发计划.md) | 分阶段任务、验收项、已知风险 |
| [阶段 0 验证记录](docs/阶段0-验证记录.md) | Vaultwarden 接入的实测结果、与草案的差异、风险 |
| [v0.1 技术设计方案](docs/历史/v0.1-技术设计方案.md) | 最初的讨论稿，已被取代 |
