# WebSSH

个人使用的 Web SSH 工作台：在自己的电脑上装一个 Agent，用浏览器打开终端，连接保存在自建 Vaultwarden 里的主机。

功能都已写完，macOS、Linux、Windows 上都实测过，两台不同网络的机器经 Tailscale 互连也已验收。当前版本 v0.8.0。还没验收的事项见[开发计划](docs/开发计划.md)最后一节。

## 它能做什么

- **连接 SSH 主机**：密码或私钥登录，多标签终端。一个标签里可以左右并排最多 4 个终端（分屏），每个是独立的会话，可以是不同的主机。同一个会话可以在几个浏览器里同时打开，但只有一处能输入（控制端），其余是旁观，可以随时接管；侧栏顶部"设置"旁边的"会话管理"窗口能看到每个会话有几处附着、本端是什么角色，也能在同一个窗口里查看和接入其他 Agent 上的会话（v0.9.9 起）。资产可以带启动命令：每次新开它的终端，Agent 按设定的等待时间依次把命令敲进去（v0.9.9 起）。首次连接确认主机公钥指纹，之后严格校验。
- **资产存在保险库里**：主机地址、凭据、已信任的主机公钥都是自建 Vaultwarden 里的加密条目，用官方 Bitwarden 客户端也能查看和编辑。登录和解锁用的就是 Bitwarden 主密码。断网时可用本地密文缓存解锁，只读。
- **经出口节点进内网**：本机连不到的主机，经另一台装了 Agent 的机器（出口节点）转发。直连不通时自动改走出口节点，标签上显示当前走的路径。
- **会话不随 Agent 重启丢失**：每个终端由独立的会话进程持有。Agent 重启、自动更新、浏览器刷新、两台 Agent 之间网络中断后，都能接回原来的会话。到目标主机的连接断开时自动重连。
- **接入另一台 Agent 上的会话**：在一台 Agent 的界面里查看本账号另一台 Agent 上正在运行的终端会话，接入进去旁观或接管，那台 Agent 重启、更新或网络中断时接入自动恢复。那台机器上有开关，默认允许，只能在它自己的浏览器里关。
- **本机终端和远程终端**：打开 Agent 所在机器自己的 shell，或本账号另一台 Agent 所在机器的 shell。远程终端是那台机器自己的一个会话：那台机器的浏览器可以在会话管理窗口里直接打开、接管它，不绕经打开它的那台 Agent（两台都要 v0.9.8 或更新）。三个开关都默认关闭，只能在那台机器自己的浏览器里打开。
- **局域网访问**：打开开关后，局域网里的其他设备用主密码登录使用（HTTP，明文）。设置里会列出该用的网址。
- **自动更新**：Agent 检查签名的版本清单，下载、自检、替换自身，起不来时回滚。更新不会断开已有的终端。
- **文件管理**（v0.7.0 起）：在浏览器里浏览资产上的文件，上传文件和文件夹（分段，断了接着传，刷新页面后重新选文件也能接着传）、下载（目录和多选打成 zip）、新建目录、改名、移动、删除、改权限。传输有任务列表，可以暂停、继续、取消；到主机的连接断了，重连后任务自己接着传。文件标签可以开成双栏，另一栏是别的主机、Agent 所在机器的磁盘，或者本账号另一台 Agent 所在机器的磁盘（那台机器要自己允许），两边互相复制（也可以跨标签复制粘贴），数据由 Agent 直接传，不经过浏览器。用的是主机的 SFTP，文件会话有自己的 SSH 连接；每个文件操作都记进 `files.log`，可以按机器查。
- **端口转发**（v0.9.0 起）：把出口节点内网里的端口转到本机，TCP、UDP、SOCKS5 动态转发都支持，网页类的可以一键打开。转发是保险库里的资产，每条可以指定在哪几台机器上监听、用哪个端口、是否自动启动、是否开给那台机器的局域网；锁定后运行中的转发继续。会话管理窗口的"端口转发"视图集中列出这台机器上每条转发的状态、连接数和流量，可以在那里启动和停止；同一个窗口里也能查看、启动、停止本账号其他 Agent 上的转发（两台都要 v0.9.10 或更新，对方可以在"设置 → 访问"里关掉）。
- **保险库的备用线路**（v0.9.0 起）：直连 Vaultwarden 不通的机器可以经自建的 Relay 中转，自动切换。Relay 可以配成只见密文的盲管道。
- **管理自建的 Relay**（v0.9.11 起）：多人共用一台 Relay 时，管理员在自己的 Agent 界面里看每个用户的节点、流量和中转，关闭中转，断开或停用用户。Relay 的管理端口只对它那台机器开放，Agent 经它旁边的一台出口节点去连。v0.9.12 起还能看到每条中转里的会话（终端、文件、转发的每条连接）并断开其中一个。

  **升级前请知道**：v0.9.12 起，Agent 会把经 Relay 的每条连接的**目标地址**（主机和端口）和**名称**（资产或转发在保险库里的名称）报给 Relay，持有 Relay 管理令牌的人都能看到，包括别的用户的。在此之前，Relay 和它的管理员不知道任何人连的是哪台机器。终端里的内容、凭据、文件内容仍然看不到；经 Tailscale 直连的不经过 Relay，不上报。这个版本没有关掉上报的开关。
- **日志和网络诊断**：界面里按级别和模块查看日志；查看本机的 NAT 类型、到各出口节点走的是 P2P 还是中继。

没有的功能：在线编辑文件、跳板机、反向的端口转发（把本机端口开到出口节点那边）、团队共享。分屏只有左右并排，没有上下排列和嵌套。

## 组成

| 部分 | 说明 |
|---|---|
| Agent | 一个可执行文件，装在自己的电脑上。提供浏览器界面，执行 SSH，同时可以充当出口节点。SSH 永远由 Agent 执行，凭据不会到浏览器 |
| Vaultwarden | 用户自建，为 WebSSH 单独开一个账号。Agent 自己实现了 Bitwarden 客户端协议的一个子集 |
| Agent 之间的连接 | 默认走内嵌的 Tailscale，两台 Agent 优先直连，不用另装 Tailscale 客户端。上面再跑一层 Agent 之间的 SSH，对端身份只由这一层校验 |
| Relay Server（可选） | 自建的备用传输，Docker 部署，经 Cloudflare Tunnel 对外；Linux 上也可以用 `webssh-relay install` 装成系统服务，`webssh-relay update` 更新。默认不用，延迟比 Tailscale 高 |

## 安装和使用

从 GitHub Releases 下载对应平台的 `webssh-agent`，然后：

```sh
./webssh-agent install     # 复制到固定位置、注册自启并启动
./webssh-agent uninstall   # 移除，数据目录保留
```

Linux 上注册的是 systemd 系统服务（开机启动，不依赖有人登录），这两条命令要用 root 运行。

在浏览器打开 `http://127.0.0.1:8722`，首次填写 Vaultwarden 地址和账号邮箱，再用主密码登录。也可以不安装，直接运行 `./webssh-agent`。

不开浏览器也能管理运行中的 Agent，`webssh-agent help` 列出全部命令。在没有界面的服务器上部署一个出口节点：

```sh
./webssh-agent setup -server https://vault.example.com -email me@example.com
./webssh-agent login          # 提示输入主密码
./webssh-agent tailnet join   # 打印登录链接，在任意设备的浏览器里打开
./webssh-agent node enroll    # 把本机登记为出口节点
./webssh-agent status
```

这些命令经数据目录里的本机套接字和 Agent 通信，能读数据目录的用户才能用。Linux 上 Agent 是 root 的系统服务，命令前要加 `sudo`。每条命令都接受 `-data <目录>` 和 `-json`。

| 参数 | 含义 |
|---|---|
| `-data <目录>` | 数据目录，默认在用户配置目录下的 `webssh`。也可以用环境变量 `WEBSSH_DATA` |
| `-log <文件>` | 日志文件，默认是数据目录下的 `agent.log` |
| `-version` | 显示版本后退出 |

### 经出口节点连接内网主机

1. 在 Tailscale 后台的访问策略里声明标签 `tag:webssh`，见 [Tailscale 接入方案](docs/Tailscale接入方案.md)第 5 节。
2. 在每台要用这条路的 Agent 上打开"设置 → 节点与中继"，点"加入 Tailscale 网络"，在浏览器里打开显示的链接登录一次。
3. 在内网里那台机器的 Agent 上点"把本机登记为出口节点"。之后它开机自动上线，不需要输入主密码。
4. 其他 Agent 连接资产时，直连不通就自动经出口节点。标签上显示"直连"、"经 <节点名> · P2P"或"经 <节点名> · DERP(<区域>)"。

也可以把传输方式切到"自建 Relay"，部署步骤见[部署与更新](docs/部署与更新.md)第 1 节。两种传输之间不自动回退。

### 本机终端和远程终端

在"设置 → 访问"里有三个开关，都只能在 Agent 所在机器自己的浏览器（`127.0.0.1`）里修改：

| 开关 | 作用 |
|---|---|
| 本机终端和文件 | 资产列表顶部的"终端"里出现"本机终端"，也可以打开这台机器的文件 |
| 允许局域网设备使用本机终端和文件 | 局域网访问打开时，局域网设备也能用 |
| 允许其他 Agent 打开本机终端和文件 | 本账号的其他 Agent 在"终端"里看到这台机器，可以打开它的 shell 和文件（文件要两边都是 v0.7.0 或更新）。这台机器要先登记为出口节点 |

打开第三个开关后，能解锁保险库的人就能以运行 Agent 的用户身份在这台机器上执行命令、读写文件。

同一页还有两个默认打开的开关，同样只能在这台机器自己的浏览器里修改："允许其他 Agent 查看和接入本机的终端会话"，和"允许其他 Agent 查看和启停本机的端口转发"（v0.9.10 起；命令行是 `webssh-agent config set peer-forwards off`）。后者关掉后，其他 Agent 在会话管理窗口里看不到也启停不了这台机器上的转发，正在运行的转发不受影响。

## 构建

需要 Go 1.27、Node 25、pnpm 10。

```sh
make all            # 构建前端并嵌入，产出 bin/webssh-agent 和 bin/webssh-relay
make test           # go vet、全部测试（带 -race）、前端类型检查
make cross          # 交叉编译六个平台的 Agent 到 dist/
make relay-image    # 本机架构的 Relay 镜像 webssh-relay:dev
```

前端开发：先启动 Agent，再在 `web/` 下执行 `pnpm dev`。

`make test` 只跑不依赖外部服务的测试，十几秒跑完。要连 Vaultwarden 的集成测试（`internal/vault` 的 `TestIntegrationLifecycle`、`internal/webapi` 和 `cmd/agent` 的几乎全部，共 22 个，要几分钟）默认不跑，用 `make test-all`，或者设 `WEBSSH_INTEGRATION=1` 后 `go test`，发布前跑一遍。它们需要一个本机的临时 Vaultwarden，地址写在 `dev.env` 的 `WEBSSH_LOCAL_VW_URL`，没有启动时仍然跳过：

```sh
docker run -d --name webssh-dev-vaultwarden -p 127.0.0.1:18480:80 \
  -e SIGNUPS_ALLOWED=true -e I_REALLY_WANT_VOLATILE_STORAGE=true \
  -e LOGIN_RATELIMIT_MAX_BURST=1000 -e LOGIN_RATELIMIT_SECONDS=1 \
  -e UNAUTHENTICATED_RATELIMIT_MAX_BURST=1000 -e UNAUTHENTICATED_RATELIMIT_SECONDS=1 vaultwarden/server:latest
```

发布由版本标签（`v主.次.修订`）触发，流程见[部署与更新](docs/部署与更新.md)第 3 节。

## 代码结构

| 目录 | 内容 |
|---|---|
| `cmd/agent` | Agent 入口：主进程、`session` 子命令（会话进程）、`install` / `uninstall`、管理用的子命令（`cli.go`） |
| `cmd/relay` | Relay 入口：读 `relay.toml`、健康检查、新版本提示、管理接口和管理命令（`admin.go`）、装成系统服务（`service.go`）、配置模板（`config.go`、`relay.toml.example`）、安装记录（`record.go`）、更新命令（`update.go`） |
| `cmd/release` | 发布工具：生成密钥、生成并签名版本清单 |
| `cmd/vaultcheck` | 阶段 0 的验证工具，对 `dev.env` 里的账号做登录、读写和离线检查 |
| `internal/vault` | Bitwarden 客户端、加解密、本地密文缓存、到服务器的线路（直连或经 Relay） |
| `internal/asset` | 条目与资产的互转（SSH 主机和端口转发） |
| `internal/forward` | 端口转发：本机的监听器（TCP、UDP、SOCKS5）、状态和计数 |
| `internal/sshx` | SSH 连接、主机公钥校验、终端 |
| `internal/session` | 主进程里的会话表：附着与重放、流量控制、空闲回收 |
| `internal/ipc` | 主进程与会话进程之间的内部接口：套接字、令牌、消息 |
| `internal/hold` | 会话进程：持有终端会话或文件会话；出口端持有到目标主机的连接或本机的 shell |
| `internal/files` | 文件端点：SFTP 上的文件操作、分段上传、下载、传输任务 |
| `internal/resume` | 续传协议：载体断开后能接着用的字节流 |
| `internal/localterm` | 在伪终端里启动本机的 shell |
| `internal/webapi` | 本地 HTTP / WebSocket 接口、登录、安全校验、选路、终端的三个开关、到 Relay 管理端口的转交（`relayadmin.go`） |
| `internal/tunnel` | Agent 间隧道：出口节点（服务端）、发起端拨号与复用、协议版本协商、UDP 通道 |
| `internal/tsnode` | 内嵌的 Tailscale 节点：入网、登出、监听和拨号、路径查询、网络诊断 |
| `internal/relay` | Relay 服务端：节点登记、配对转发、令牌、多人共用时的用户表和按用户隔离（`users.go`）、中转和流量统计（`stats.go`）、管理端口的接口和审计（`admin.go`、`audit.go`）、限额、心跳、保险库中转 |
| `internal/node` | 保险库里的配置条目 `webssh:config`、本机出口节点的登记与启动 |
| `internal/config` | 本机配置文件 |
| `internal/logx` | 统一日志：写文件并轮转、内存里保留最近一段供界面读取 |
| `internal/update` | 版本清单签名校验、下载、替换自身、回滚 |
| `internal/service` | 注册和移除自启（launchd 用户代理、systemd 系统服务、计划任务） |
| `web` | Vue 3 + Naive UI 前端，构建产物嵌入 Agent |
| `Dockerfile`、`deploy/` | Relay 镜像和 compose 示例 |

## 文档

| 文档 | 内容 |
|---|---|
| [架构方案](docs/架构方案.md) | 最初的决定（D1 到 D17）、组成、保险库、出口节点与中继、选路、发布 |
| [Tailscale 接入方案](docs/Tailscale接入方案.md) | Agent 间传输改为内嵌 Tailscale（D18 到 D23）、后台的准备工作、验收项 |
| [日志、会话持久化与终端方案](docs/日志与会话持久化方案.md) | 日志与网络诊断、会话进程、续传、本机终端与远程终端（D24 到 D38） |
| [命令行与文件管理方案](docs/命令行与文件管理方案.md) | 管理用的子命令、文件管理（SFTP）、按机器查日志（D39 到 D52）。Agent 和 Relay 的命令行、文件管理、传输任务、本机磁盘、其他 Agent 的磁盘和主机之间互传、命令行的 `ls` 和 `cp` 都已实现（v0.7.0） |
| [网络诊断与连接状态方案](docs/网络诊断与连接状态方案.md) | 按传输方式的网络诊断、终端的连接状态、保险库同步的超时与重试、更新的加速前缀和代理（D53 到 D63），都已实现（v0.8.0） |
| [端口转发与保险库中转方案](docs/端口转发与保险库中转方案.md) | 端口转发资产（TCP、UDP、SOCKS5）、Relay 中转 Vaultwarden 流量（D64 到 D78）、和 FRP 的对照、实现情况和还没验证的事项 |
| [接口与协议](docs/接口与协议.md) | Bitwarden 子集、条目字段、本地接口、终端数据流、Relay 协议、Agent 间隧道、内部接口、续传协议、远程终端的帧 |
| [部署与更新](docs/部署与更新.md) | Relay 的 Docker 部署和系统服务安装、Agent 安装、发布流程、自动更新 |
| [开发计划](docs/开发计划.md) | 各阶段的任务、验收结果、已知风险，最后一节是还没做和还没验收的事项 |
| [阶段 0 验证记录](docs/阶段0-验证记录.md) | Vaultwarden 接入的实测结果和需要留意的风险 |
| [v0.1 技术设计方案](docs/历史/v0.1-技术设计方案.md) | 最初的讨论稿，已被取代 |
