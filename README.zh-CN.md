# Webcode

[English](README.md) · [断线恢复实验及实测结果](docs/recovery-demo.md)

Webcode 是一个自托管的 MCP 服务，让兼容 MCP 的客户端在你选定的电脑上读写项目文件、运行命令，并在客户端断开后找回任务结果。一个节点就能使用，多台电脑可以共用一个网关。当前源码版本为 **0.2.11-dev**。

## 在本机运行

需要 Git 和 Go。Go 模块声明 Go 1.25，并选用 Go 1.27.1 工具链。以下命令适用于 macOS 或 Linux，在仓库根目录执行：

```sh
mkdir -p bin "$HOME/webcode-projects"
go build -trimpath -o bin/webcode ./cmd/webcode
./bin/webcode version
./bin/webcode serve \
  --node local \
  --root "$HOME/webcode-projects" \
  --state "$HOME/.local/share/webcode/local" \
  --listen 127.0.0.1:7331
```

在同一台电脑的客户端中选择 Streamable HTTP，填入 `http://127.0.0.1:7331/mcp`。健康检查位于 `/healthz`。支持 stdio 的客户端可直接启动 `webcode serve`，沿用上面的 `--node`、`--root` 和 `--state`，把 `--listen 127.0.0.1:7331` 换成 `--stdio`。Windows 可以用相同的 Go 包构建 `webcode.exe`，命令中的目录使用本机绝对路径。

节点使用启动它的操作系统账户权限。项目根目录用于组织工作，Shell 命令仍拥有该账户的文件和网络访问权限。保持开发示例监听本机回环地址，远程连接使用下方的认证配置。

## 一次工作怎样恢复

1. 调用 `context` 查看节点。使用 `workspace_open` 指定绝对项目路径、目标和唯一的 `operation_id`。通过网关时还需指定目标 `node_id`。
2. 保留返回的完整 `work_id`，用它调用 `read`、`search`、`write` 或 `edit`。`read` 会返回文件摘要，可以用它防止覆盖并发修改。
3. 使用 `exec` 启动命令，保存返回的 `job_id`。客户端断开后，重新连接并调用 `job_read` 读取退出状态和增量输出。若提交请求时失去响应，用同一个 `operation_id` 查询或重试原请求。
4. `job_input` 可发送标准输入，`job_cancel` 提交取消请求，`checkpoint` 保存任务说明和证据引用。状态数据库、日志、凭据应放在项目的版本控制目录外。

## 网关与认证

`webcode gateway` 根据配置把请求转给指定节点。节点身份固定在工作句柄中。跨主机连接支持双向 TLS，以及 HTTPS 配合独立节点凭据。单所有者授权服务 `webcode-auth` 提供浏览器同意页、OAuth 授权码、S256 PKCE、动态客户端注册和刷新令牌轮换。

- [节点自测与证书配对](docs/node-quickstart.md) 提供 Windows、macOS 和 Linux 的自测方法，以及私钥、证书申请和签发命令。
- [网关与节点配置](docs/gateway.md) 提供配置示例、节点身份和路由规则。[HTTPS 与 Cloudflare Tunnel 节点](docs/cloudflare-nodes-029.md) 涵盖通过隧道连接远端机器。
- [OAuth 登录](docs/oauth-login.md) 说明如何构建授权服务、配置属于你的 HTTPS 地址，并从 MCP 客户端完成授权。
- [桌面操作](docs/computer-use.md) 介绍可选的观察与操作接口。在 macOS 上可配置原生辅助程序或 [Peekaboo](docs/peekaboo-backend.md) 并授予相应桌面权限。

## 验证

```sh
go test ./...
RN_NEXT_RUNNER_RACE=1 go test -race ./...
go vet ./...
./bin/webcode selftest --out "$(mktemp -d)/result"
```

`selftest` 在独立的临时状态目录中启动本机节点，并通过 MCP 实际验证文件操作、命令、去重、取消和重连。输出包括逐项结果。使用新建的输出目录，因为已有结果不会被覆盖。

## 许可

项目代码采用 [MIT 许可证](LICENSE)。
