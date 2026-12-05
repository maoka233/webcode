# webcode 0.2：节点、认证与薄网关


## 0.2.9 补充：无公网 IP 的 CF 节点

现在远程节点还可使用 HTTPS＋独立节点凭据，经 Cloudflare Tunnel 接入；不再必须使用 mTLS／Tailscale。支持与 mTLS 节点混用、可选 Cloudflare Access 服务凭据及 `webcode node-link` 配置生成。见 [Cloudflare 节点配置与验证](cloudflare-nodes-029.md)。下面保留的是早期 mTLS 部署说明；当前工具数量为 13。

## 工作流与分层

```text
网页 MCP 客户端
   │  OAuth（配置真实授权服务器后）
   ▼
webcode gateway：固定 13 工具、配置节点、路由与错误处理
   │  标准 MCP Streamable HTTP；远程节点使用独立 mTLS
   ▼
webcode serve：本机文件、SQLite、工作与独立 runner
```

网关没有任务数据库、不持有当前目录，也不执行目标项目的 Shell。`exec` 仍由节点启动独立 runner，网关停止或替换不改变任务归属。节点直接连接与经网关连接使用同一份工具定义、Schema、实现和真实副作用注解。

本机开发网关允许显式配置的 loopback HTTP 节点；这不等于远程节点可以明文暴露。没有 SSH 执行代码，没有第二个 API 模型，也没有因网页关闭而自动产生新的模型推理。

## 节点身份与迁移

在明确的本机状态目录创建/检查节点身份：

```sh
./bin/webcode identity \
  --state /absolute/private/node-state \
  --node dev-node \
  --root /workspace
```

首次执行会初始化状态；以后必须使用同一目录。输出包含 `node_id`、随机持久的 `instance_id`、root 和版本。不得通过同名节点自动覆盖旧实例身份。

0.1 数据库升级是追加 `meta.instance_id`；已有 work/job、工作区 ID 和去重记录不改名、不清空。`instance_id` 随状态备份而保留，因此不能把同一状态备份克隆成两个独立活动节点：这不是硬件身份证。现有网关配置拒绝重复 node alias、instance 或 endpoint。

网关返回的工作句柄格式为：

```text
rn1:<node_id>:<instance_id>:<local_work_id>
```

这是路由选择器，不是访问凭证。所有文件和 job 调用保留完整句柄；`job_id` 仍是节点原任务 ID。网关在每个请求上发送预期节点与实例头，节点在业务分发前核对；网关还执行只读 context 探测并验证响应身份。若机器服务被换成另一个状态实例，旧工作不能自动落到新实例。

`workspace_open` 新建工作必须给出 `node_id`、绝对 path、operation_id；恢复只需完整 work_id。节点选择与句柄矛盾时拒绝，不存在默认最后节点或跨节点自动故障转移。

## 本机开发网关配置

`--config` 必须是绝对路径，文件大小最多 1 MiB，拒绝未知字段、多个 JSON 对象及无效身份配置。证书路径可相对于配置文件所在目录，不相对于进程工作目录。

```json
{
  "gateway": {
    "request_timeout_ms": 20000,
    "nodes": [
      {
        "node_id": "dev-node",
        "instance_id": "REPLACE_WITH_NODE_IDENTITY_OUTPUT",
        "endpoint": "http://127.0.0.1:7331/mcp",
        "allow_loopback_http": true
      }
    ]
  }
}
```

示例中的占位符必须替换为实际 `inst_...`，程序不会自动信任首次接触的任意节点。启动：

```sh
./bin/webcode gateway \
  --config /absolute/private/gateway.json \
  --listen 127.0.0.1:7332
```

stdio 客户端可将 `--listen ...` 替换为 `--stdio`。stdio 不能悄悄忽略顶层 HTTP OAuth/TLS 配置；需要独立的 stdio 配置，节点端 mTLS 配置仍可使用。

dev-node 的本机开发生命周期：

```sh
./scripts/dev-start.sh
./scripts/dev-gateway.sh start
./scripts/dev-gateway.sh status
./scripts/dev-gateway.sh stop
./scripts/dev-stop.sh
```

这些是 Linux 开发脚本，不安装 systemd/launchd/Windows 服务。网关脚本只信号停止经 PID、程序路径、gateway 子命令和配置路径共同核对的进程，不取消节点任务。

## 远程节点的独立 mTLS

节点 serve 配置示例：

```json
{
  "allowed_host": "node.internal.example:7441",
  "tls": {
    "cert_file": "node.pem",
    "key_file": "node.key",
    "client_ca_file": "gateway-ca.pem",
    "client_uri": "spiffe://rn-next/gateway/main"
  }
}
```

对应的网关节点条目：

```json
{
  "node_id": "mac",
  "instance_id": "REPLACE_WITH_NODE_IDENTITY_OUTPUT",
  "endpoint": "https://node.internal.example:7441/mcp",
  "tls": {
    "ca_file": "node-ca.pem",
    "cert_file": "gateway-client.pem",
    "key_file": "gateway-client.key",
    "server_name": "node.internal.example",
    "server_uri": "spiffe://rn-next/node/mac"
  }
}
```

节点及网关双向验证 CA 链和证书有效期，客户端还验证服务器名称，两端再匹配配置的证书 URI。TLS 最低版本 1.3。网关专用客户端证书与网页用户 OAuth 完全分开；实现不转发浏览器 Authorization 或 Cookie。

证书签发、实际私网/隧道连通、长期证书轮换与各台真机服务安装不在本轮自动完成范围；测试的临时 CA 不能直接拿来长期部署。

## 网页入口的 OAuth 接线

顶层 OAuth 配置可以用于 gateway，也可以用于独立 serve：

```json
{
  "tls": {
    "cert_file": "gateway.pem",
    "key_file": "gateway.key"
  },
  "oauth": {
    "resource": "https://rn.example.com/mcp",
    "issuer": "https://identity.example.com",
    "jwks_url": "https://identity.example.com/jwks",
    "subject": "ACTUAL_OWNER_SUBJECT",
    "scopes": ["rn:control"]
  },
  "gateway": {
    "nodes": []
  }
}
```

示例需要补充真实节点；空 nodes 故意不能启动。非 loopback 监听同时要求 TLS、OAuth 或 mTLS、明确 canonical Host。OAuth resource 会确定入口 Host，不能与 allowed_host 冲突。不得通过设置一个虚假的 Host 或身份信息绕过原有保护。

可选 `jwks_ca_file` 用于显式信任私有授权服务器 CA，不关闭 HTTPS 验证。公开 IdP 通常使用系统信任库，无需此项。

实际挂载：

- `/mcp`：所有 MCP HTTP 请求经过 Bearer 校验。
- `/.well-known/oauth-protected-resource/mcp` 和根级 resource metadata：无需登录即可发现资源、issuer 和 scopes。
- `/healthz`：只返回版本、角色、节点/实例 ID 和认证模式；不返回工作路径、日志、凭证或任务数据。mTLS 监听的健康检查同样需要客户端证书。

这里是 **OAuth resource server**，不是 authorization server。真实用户登录、PKCE、回调、授权确认、客户端注册、续期、撤销等仍由选定的授权服务器和客户端负责。已经用隔离 HTTPS issuer 和真实 CLI 进程验证 token 校验及工作恢复，不等于独立 ChatGPT 登录流程已完成。

### Host 与反向代理

将代理传入的 Host 与配置中的 canonical Host 对齐。外部 HTTPS 节点维持独立认证，网关可在同一台机器上使用回环地址连接节点和 issuer 的 JWKS。保留外部 HTTPS 身份、OAuth audience 和精确 Host 校验。

## 错误、恢复与上限

节点最多 16 个。广域 context 查询最多并发 4 个节点，有一份总超时预算；慢节点返回不可用，在线节点仍可列出。总览每节点最多展示 10 个 work、5 个 recent job、10 个 lease，截断有明确字段；指定 node_id 获取该节点完整的有界 context。

网关目前每次调用创建短生命周期 SDK 逻辑连接，HTTP 连接池可复用，但业务状态不依赖连接。先做只读身份探测，再转发工作请求。这个选择增加了少量协议往返，换取明确恢复边界；后续性能优化不得省掉每请求实例校验。

不会因 transport error 自动重发写入、改选节点或创建新任务。错误说明要求用原 operation_id 重试，或使用原 job_id 查询。operation_id 仍是单节点内唯一，跨节点可独立使用；同节点的其他工作不能用同一 operation_id 表示不同操作。

所有节点响应读取上限 12 MiB；节点文件、图片和 job 输出仍受各自更小上限控制。日志保留仍沿用单任务 64 MiB 截断规则；全局存储回收、过期任务分页、未知结果人工 reconciliation 暂未新增。

请求链使用 `X-RN-Request-ID` 关联网关与节点，日志包含工具名称、处理阶段、HTTP 状态和耗时，不写入认证头、Cookie 或文件正文。编号不是授权依据，不能单凭客户端相同编号判定为同一次业务操作；业务去重仍使用 operation_id。
