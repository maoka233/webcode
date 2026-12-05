# webcode 节点包：本机自测与配对

本包只有同一源码构建的程序、说明、manifest，以及实际运行过时才有的原生报告。不包含 CA 私钥、设备私钥、生产配置、工作数据库或命令日志。`manifest.json` 的 `native_validation` 和 `remote_validation` 是两种不同结论，不能互相替代。

## 先验证本机能力

在目标机器解压对应系统/架构的包。无需安装 Go、Python 或 Node.js。Mac 包尚未签名/公证，Windows 包也没有代码签名；系统可能要求用户按其安全流程批准运行，不要关闭系统保护。

Unix 示例（`$HOME` 中应已有父目录，指定一个尚不存在的输出目录）：

```sh
./webcode version
./webcode selftest --out "$HOME/webcode-native-check-01"
```

Windows PowerShell 示例：

```powershell
.\webcode.exe version
.\webcode.exe selftest --out "$HOME\webcode-native-check-01"
```

自测命令会创建一个全新的私有目录，在 loopback 上启动临时双向 TLS 节点，经标准 MCP 网关完成实际读改测、去重、输入、取消、超时与重连恢复。只会结束它自己启动的测试前端；不会读取或改动现有项目、服务、SSH 配置及工作数据库。输出目录存在就拒绝运行，不覆盖之前的证据。

测试使用系统 Shell：Unix 需要 `sh`、`cat`、`sleep`；Windows 使用 `cmd.exe`、`findstr`、`ping`、`more`。遇到工具缺失会返回失败，不会跳过失败项后宣布通过。Unicode/空格工作目录也在自测范围内。自测命令不测试管理员安装、OS 开机服务、桌面权限、其他物理主机连通性或 ChatGPT 登录。

完成时标准输出和 `report.json` 记录系统、架构、主机名、程序 SHA-256、构建信息、工作/任务句柄、逐项结果和实际状态。失败退出码为非零；已经创建输出目录时保留失败报告和诊断日志。已开始的测试命令有时间上限，失败报告不能当作所有进程都已成功完成。

**只回传 `report.json` 即可，不要把整个自测目录当安装包分享。** 目录内含仅用于此次隔离测试的私钥、数据库和日志。

## 本机生成设备私钥和证书申请

在每台设备上为自己的身份创建新目录。下面用 `rn` 和文档保留地址 `192.0.2.10` 演示；实际安装必须先核实主机、网络可达地址和端口，再使用准确值。

```sh
./webcode pki request \
  --out "$HOME/webcode-node-key-01" \
  --role node --name rn --hosts 192.0.2.10
```

`identity.key` 留在此设备上；只将 `identity.csr` 交给受信任的签发端。签发端另行核实该申请来自预期设备。不得仅凭收到一个 CSR 就推定授权。

网关客户端身份使用独立密钥，不申请服务器地址：

```sh
./webcode pki request \
  --out "$HOME/webcode-gateway-key-01" \
  --role gateway --name main
```

本工具为设备配对生成 URI SAN 身份，不实现 SPIFFE 控制平面或自动节点发现。

## 在独立签发端签发

只在受信任的签发机器初始化 CA，**不要在每台节点上复制 CA 私钥**：

```sh
./webcode pki init --out /absolute/private/webcode-ca --days 365
./webcode pki inspect --file /absolute/private/webcode-ca/ca.pem
```

签发时必须明确提供同一角色、名称和完整地址集合。额外地址、替换身份或过长有效期都会拒绝：

```sh
./webcode pki issue \
  --ca /absolute/private/webcode-ca \
  --csr /absolute/received/identity.csr \
  --out /absolute/new/rn-issued-01 \
  --role node --name rn --hosts 192.0.2.10 --days 30
```

签发输出只有 `identity.pem`、公开 `ca.pem` 及清单，不含设备私钥。把这些公开证书返回对应设备；与该设备原来的 `identity.key` 配合。网关的签发使用 `--role gateway --name main`，省略 `--hosts`。叶证书最长 90 天，CA 有效期不能被超出。

生成的私钥是本机文件，不是密码保护的保险库。Unix 输出目录/文件分别使用 0700/0600；Windows 必须保证父目录由当前用户私有 ACL 保护，本工具未实现 Windows ACL 管理。CA 不会导入系统全局信任库；信任只在 webcode 配置中指定。当前没有自动续期、在线吊销、CRL/OCSP 分发或证书热更新。

## 明确目录并配置节点

```sh
./webcode identity \
  --state /absolute/private/node-state \
  --node rn --root /absolute/projects
```

首次会初始化状态，之后返回同一持久实例。保持原状态目录，不要用复制整个状态目录的方式给新机器克隆身份。记录输出的 `instance_id`，网关登记时需要原值。

节点配置示意，路径可以相对配置文件，`allowed_host` 必须和实际客户端请求一致：

```json
{
  "allowed_host": "192.0.2.10:7443",
  "tls": {
    "cert_file": "issued/identity.pem",
    "key_file": "key/identity.key",
    "client_ca_file": "issued/ca.pem",
    "client_uri": "spiffe://rn-next/gateway/main"
  }
}
```

```sh
./webcode serve \
  --state /absolute/private/node-state \
  --config /absolute/config/node.json \
  --listen 192.0.2.10:7443
```

这是前台启动方式，不会自动修改防火墙、隧道、登录项或开机服务。节点按启动用户的 OS 权限执行命令，工作区不是安全沙箱。每个节点的证书服务端身份与客户端网关身份分别校验；认证不能使不可达的内网地址自动变得可达。

远端网关配置 `node_id`、实际 `instance_id`、`https://实际地址:端口/mcp`，以及 CA、网关证书/私钥、目标服务名、`spiffe://rn-next/node/rn`。完整格式见源码仓库 `docs/gateway.md`。

## 验收边界

本机自测通过后，还需要从真正的网关用标准 MCP 到目标节点再完成一次读改测和恢复，才能说“该远程节点已接入”。仅能 SSH 登录、仅成功编译，或仅调用健康检查，均不等于完成该验收。

自测中的前端重启不证明 systemd、launchd、Windows Service 的停止/重启策略会保留 runner；它们的进程管理边界需要分别安装与验证。当前包不自动生成或安装开机服务，不通过弱化系统保护来制造验收成功。
