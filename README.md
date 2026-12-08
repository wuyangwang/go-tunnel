# GoTunnel

轻量级 TCP 反向代理隧道。把手机的 HTTP/HTTPS 代理流量经 VPS 转发到 PC 上的 Charles，
用于手机抓包；**不启动 client / Charles 时手机也能正常上网**（自动降级直连）。

```text
手机 → VPS:4567 → (按来源 IP 授权的客户端 → 本机 Charles) 或 (直连上网)
```

## 使用

### 1. VPS 启动 server

```bash
./gotunnel-server -token my-secret
```

默认监听 `0.0.0.0:4567`。`-token` 必填：既用于 client 认证，也在两端内存中派生同一套 mTLS 证书，无需任何证书文件。
最多同时接受 **20 个 client**（`-max-streams` 限制每个 client 的并发连接数）。

### 2. PC 启动 client

**方式 A：GUI（推荐，Windows）**

运行 `gotunnel_<版本>_windows_amd64.exe`（或安装包 `gotunnel-setup_<版本>_windows_amd64.exe`）。窗口里填服务器 IP/端口、Charles 代理端口、Token，
点中间的大圆按钮连接；连接后按钮显示 `MM:SS` 计时，再点断开。

- 服务器 IP 默认空（必填）、服务器端口默认 4567、Charles 代理端口默认 8890；Token 必须填写，配置保存在 `~/.gotunnel/client-gui.json`。
- 客户端名称随机生成、不可编辑，用于区分多路 client。
- 手机请求会进入窗口里的「App 列表」，点「同意」才把该手机的流量接到这台 PC；
  「释放」可断开某台手机。多个手机可以同时接入。
- 点窗口 X 只隐藏到托盘（连接继续），托盘菜单「退出」才真正断开并退出。
- Charles 代理端口不通时会出现「启动 Charles」按钮，点击会探测常见安装路径并启动 Charles。

**方式 B：命令行**

```powershell
gotunnel-client.exe -server VPS公网IP:4567 -token my-secret
```

默认转发到本机 Charles `127.0.0.1:8890`（端口不同加 `-port 8888`）。
CLI client 也是一路 client，但它会自动同意待批准的手机请求，行为与以前一致。

### 3. 手机

Wi-Fi 代理：主机名填 **VPS 公网 IP**，端口填 **4567**。不需要用户名/密码。

> 注意：Android 的 Wi-Fi 代理只对当前 Wi-Fi 生效；用流量时无效。

抓 HTTPS 还需：Charles 开启 SSL Proxying（`*:443`）、手机安装并信任 Charles 根证书
（`chls.pro/ssl`）、App 允许代理解密。

## 多 client 与授权

- 多个 client 可以同时连接，各自有随机名称；同名 client 会被拒绝，先到者保留。
- 手机按**来源 IP** 分组：GUI client 需要在 App 列表里点「同意」；CLI client 自动同意。
  同意后该 IP 的所有当前和未来请求都走这个 client，不需要逐条批准。
- 同一 IP 最多排队 20 条连接，最多记录 100 个 IP；空闲超过 10 分钟的记录会被清除。
- 没有任何 client 在线时走 fail-open 直连（手机仍能上网，但抓不到包）。
- 明文 HTTP 请求会被注入 `X-Gotunnel-App: <手机IP>`，方便在 Charles 里区分不同手机。
  HTTPS CONNECT 隧道内的加密请求无法注入该头。
- NAT 后多台手机共用同一公网 IP 会被视为同一台设备并绑定到同一个 client。

## 后台运行（server / client 都支持）

```bash
gotunnel-server  start -token my-secret
gotunnel-server  status
gotunnel-server  log -f
gotunnel-server  stop

gotunnel-client.exe start -server VPS公网IP:4567 -token my-secret
gotunnel-client.exe log -f
gotunnel-client.exe stop
```

PID / 日志在 `~/.gotunnel/gotunnel-{server,client}.{pid,log}`。
GUI 的 PID 不走 daemon，直接运行 exe。

## 流量走向

| 情况 | 走向 | 能否抓包 |
|---|---|---|
| 已批准的 client + Charles 都开 | VPS → 隧道 → Charles | 能 |
| client 开、Charles 没开 | client 直连目标（PC 出口） | 不能 |
| client 没开 | server 直连目标（VPS 出口） | 不能 |
| 有 client 在线但无人同意 | 请求排队，直到有人点「同意」 | 同意后能 |

降级支持 HTTP 和 HTTPS CONNECT，手机始终能上网，只是那条流量抓不到包。

**安全提示**：client 没开时 server 是**开放代理**，任何能连到 `VPS:4567` 的人都能使用。
建议用 VPS 防火墙限制来源 IP，或用完即关。

## 构建 / 测试

```bash
go build ./cmd/server
go build ./cmd/client
go tool mygo build -platform windows/amd64 -o "$PWD/out" ./cmd/client-gui
go test ./...
```

GUI 用 `mygo build` 打包（配置在 `cmd/client-gui/mygo.json`，图标在
`cmd/client-gui/resources/icon.png`，可用 `go run ./scripts/genicon` 重新生成）。
产出在 `out/windows-amd64/`：应用 exe 与 NSIS 安装包。Linux 上构建 Windows 安装包需要先装
`nsis`（Windows 上 mygo 会自动下载 NSIS）。

版本号统一定义在 `internal/version/version.go`；`-version` 可查看 server / CLI 版本，
GUI 的设置里显示版本，启动时三者都会打一条带版本的日志。CI 用同一版本号生成 Release tag。

## CI / Release

push 到 `master` 自动跑 CI（vet / gofmt / test / race），通过后自动发布一个 Release，
包含带版本号的独立二进制（server 为 linux-amd64，client CLI 与 GUI client 为 windows-amd64）
和 GUI 的 NSIS 安装包，以及 `SHA256SUMS`；没有证书文件，也没有内嵌密钥。
