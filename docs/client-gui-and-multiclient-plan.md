# 方案与实现：GUI client + server 多 client 授权

> 状态：**已实现**。本文记录最终落地方案；早期草案中的 `ui.ScrollView`、`-default-client`
> 等设计均已废弃。

## 目标

1. 新增 MyGo Native UI 的 Windows GUI client：一键连接/断开、连接计时、日志、App 授权列表、托盘常驻。
2. server 支持多个 client 同时注册；手机连接按来源 IP 分组，由 client 批准后才建立隧道。
3. 没有 client 在线时保持 fail-open 直连。
4. CLI client 保持旧行为：自动批准待处理的手机请求。

## 一、协议（`internal/protocol`）

- 认证行：`GOTUNNEL/<version>[ <token>[ <base64url(name)>]]`。名称是可选标签，不参与授权。
  空 token 但带名称时仍保留 token 槽位（`GOTUNNEL/1  <name>`），避免字段错位。
- 名称 1–64 字符，只允许字母（含中文）、数字、`-`、`_`，禁止控制字符。
- 控制流：client 建 yamux 后主动开一条 stream，首行 `GOTUNNEL-CTRL/1`，之后双向 newline-JSON：
  - server → client：`{"type":"state","apps":[...]}`，每 2 秒全量推送。
  - client → server：`{"type":"approve"|"release","id":"<手机IP>"}`。

## 二、Server（`internal/server`）

- `sessions map[string]*session` 按名称注册；同名拒绝、先到者保留；最多 20 个 client（`MaxClients`）。
- `apps map[string]*appEntry` 按来源 IP 分组手机连接：
  - 首次请求进入 pending；在线 client 从控制流看到待批准列表。
  - 第一个 approve 的 client 绑定该 IP；此后该 IP 的所有连接自动走该 client。
  - release 或绑定 client 断开后回到 pending。
  - 每 IP 最多排队 20 条；最多 100 个 IP；空闲 10 分钟清除。
- 无任何 client 在线时走 `serveDirect()` fail-open。
- 明文 HTTP 请求注入 `X-Gotunnel-App: <手机IP>` 头，便于 Charles 区分；CONNECT/HTTPS 隧道内不注入。
- 日志全部带 `name=` / `ip=`；告警走 30 秒限流。
- 每个 client 的并发流上限仍为 `MaxStreams`（默认 256）。

## 三、Client（`internal/client`）

- `Options.Name` 作为注册名；`OnState` 回调连接状态；`OnApps` 回调 App 列表；`Commands` 接收 approve/release。
- `ManualApprove=false`（默认、CLI）：收到 pending 列表即自动 approve。
- `ManualApprove=true`（GUI）：只展示列表，等 UI 发命令。
- 复用原有 TLS、mTLS、Charles 转发/fail-open 逻辑；断线最多重连 3 次，之后停止并报错。
- TLS 配置选择逻辑抽到 `internal/clientcfg`，CLI 与 GUI 共用。

## 四、GUI（`cmd/client-gui`）

- MyGo v0.10.0 Native UI，单窗口单页面（540×640），可编辑字段收进「编辑」modal：
  - 主界面只保留：居中的圆形主按钮、状态徽标、右上角两个文字链接（编辑 / Charles 状态）、App 列表、日志。
  - 服务器 IP 默认空；服务器端口 4567、Charles 代理端口 8890 有默认值。
  - modal 内可编辑：服务器 IP、端口、Charles 代理端口、Token（明文输入框）。
  - 随机名称只读；连接前校验 IP/端口/Token 非空。
  - 圆形主按钮：未连接「连接」/ 连接中 / 已连接 `MM:SS`；再点断开。
  - App 列表：pending 项显示来源 IP、等待秒数、排队数 +「同意」；已绑定项显示 client 名 +「释放」。
  - 日志面板：`ui.Scroll` 跟随底部，500 条环形缓冲，100ms 批量刷新；`c.Toast` 轻提示。
  - Charles 代理端口每 2 秒拨号检测；不通时显示「启动 Charles」，点击探测常见安装路径启动，找不到 toast。
- 主题：跟随系统亮/暗；主色科技蓝 `#2563EB`（暗色 `#3B82F6`），中性灰底、6px 圆角。
- 点 X → `OnClose.PreventDefault` + `Hide()`，连接继续；托盘菜单「显示窗口 / 断开-连接 / 退出」。
  退出走 `RoleQuit` + `OnBeforeQuit`：cancel 连接、销毁托盘；注册 `OnWindowAllClosed(func(){})` 保持驻留。
- Windows 单实例（本机 TCP 45789），第二次启动唤回已有窗口。
- 配置存 `~/.gotunnel/client-gui.json`（含 token，仅本机，权限 0600）。
- 打包：`mygo build` + `cmd/client-gui/mygo.json` + 内嵌 logo `resources/icon.png`；产出应用 exe 与 NSIS 安装包。

## 五、测试

- `internal/protocol`：三段认证/两段兼容/非法名称/控制消息。
- `internal/server`：多 client 共存、同名拒绝、数量上限、人工批准与 header 注入、fail-open。
- `internal/guilog`：环形缓冲。
- `go test ./...`、`go vet`、`gofmt`、`go build ./...`、`go tool mygo build -platform windows/amd64`。
- GUI 实际启动截图检查（亮/暗主题、连接/断开/错误态）——见 README/发布流程。

## 六、限制与后续

- 名称仅标签、可冒充；未来按名称路由必须绑定 token/mTLS 身份。
- 按来源 IP 分组：NAT 后多台手机共用公网 IP 会绑定同一 client。
- HTTPS CONNECT 隧道内无法注入 `X-Gotunnel-App`，只有明文 HTTP 能区分手机。
- pending 请求会一直等待批准（不超时），手机端可能先超时；这是当前设计取舍。
- 后续：Android App 注入名称，实现按 `app名称 → client名称` 的真实路由。
