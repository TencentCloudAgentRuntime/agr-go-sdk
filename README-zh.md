# 腾讯云 Agent Runtime Go SDK

[English](README.md)

这是腾讯云 Agent Runtime（AGR）的原生 Go SDK。`Client` 是凭证、地域、传输策略和
一级资源的产品入口。当前版本提供受管理的 `Sandbox` 生命周期和数据面操作、基于已有
域名和 Token 的 `SandboxConnection` 直连数据面能力、Deployment 控制面与
HTTP/SSE/WebSocket 连接、Tool 管理、镜像预热任务、SessionSpace/Session/Event、
Registry/Record/Version 与 Skill 包传输，以及 Experimental 阶段的 Volume 和
VolumeTemplate 管理能力。

这是一个新的 Go module，不是 `ags-go-sdk` 的原地升级版本。现有用户应先阅读
[从 ags-go-sdk 迁移](MIGRATING_FROM_AGS_GO_SDK-zh.md)。后续一级资源只有在公开服务契约和
用户旅程通过评审后才会加入；仓库不提供占位 API。

## 使用条件

- Go 1.22 或更高版本。
- 已开通腾讯云 Agent Sandbox。
- 目标地域中已有可用的 Sandbox Tool。
- 运行环境可以访问腾讯云 API 和沙箱数据面。

## 安装

```bash
go get github.com/TencentCloudAgentRuntime/agr-go-sdk
```

## 鉴权

控制面和 Metrics 使用腾讯云凭证：

```bash
export TENCENTCLOUD_REGION=ap-guangzhou
export TENCENTCLOUD_SECRET_ID=your-secret-id
export TENCENTCLOUD_SECRET_KEY=your-secret-key
# 使用腾讯云临时凭证时设置：
export TENCENTCLOUD_TOKEN=your-session-token
```

通过 `Client` 访问时，SDK 按需经控制面获取沙箱实例和 Deployment 访问材料。如果调用方
已持有运行时主机名和实例 Token（例如来自 AGS `AcquireSandboxInstanceToken` 或 E2B 网关），
可通过 `NewSandboxConnection` 直接走 HTTPS 访问文件与命令能力，无需云凭证；Token 在
格式化输出中会被脱敏，且不会写入 URL。

## 快速开始

单一云身份场景可以使用 `sandbox` 包。它读取并缓存上述环境配置：

```go
package main

import (
	"context"
	"log"
	"time"

	agr "github.com/TencentCloudAgentRuntime/agr-go-sdk"
	"github.com/TencentCloudAgentRuntime/agr-go-sdk/sandbox"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	lifetime := 10 * time.Minute
	sb, err := sandbox.Create(ctx, sandbox.CreateOptions{
		Tool:    sandbox.ToolRef{ID: "your-tool-id"},
		Timeout: &lifetime,
		Env:     map[string]string{"APP_ENV": "demo"},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer sb.Close() // 只释放本地资源

	result, err := sb.Commands().Run(ctx, "sh", agr.CommandOptions{
		Args: []string{"-lc", "printf 'hello from sandbox'"},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("exit=%d stdout=%s", result.ExitCode, result.Stdout)

	cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	if err := sb.Delete(cleanup); err != nil {
		log.Fatal(err)
	}
}
```

## 显式 Client 与多云身份

需要明确传入凭证、地域或传输配置时，使用 `agr.Client`。一个 Client 只绑定一个逻辑
云身份。同一进程使用多个云账号时，应为每套凭证分别创建 Client。

```go
client, err := agr.NewClient(
	agr.WithRegion("ap-guangzhou"),
	agr.WithCredentialProvider(provider),
)
if err != nil {
	return err
}

sb, err := client.Sandboxes().Connect(ctx, sandboxID)
if err != nil {
	return err
}
defer sb.Close()
```

快捷入口和显式 Client 都返回 `*agr.Sandbox`，并调用同一套控制面、Metrics、生命周期
和数据面实现。

如果 Sandbox 使用自定义数据面域名后缀，在对应 Client 上设置
`agr.WithSandboxDomain("ap-guangzhou.example.com")`。传入完整主机名后缀，不带协议和端口。
此时 `sb.GetHost(8080)` 返回 `8080-<sandbox-id>.ap-guangzhou.example.com`，SDK 内部文件、
命令和 Code 连接也使用同一后缀。`WithControlPlaneEndpoint` 单独设置云 API 地址；
`WithDataPlaneDomain` 仍只影响 Deployment。自定义域名需要实际可用的 DNS、TLS 和路由；
`GetHost` 不探测 Tool 是否开放 8080 端口。参见
[显式 Client Cookbook](examples/cookbook/02_explicit_client/main.go)。

读取小型 UTF-8 文件可用 `sb.Files().ReadText(ctx, path, agr.ReadOptions{}, maxBytes)`：
SDK 会关闭流，并在超过显式大小上限时报错；`maxBytes` 必须为正且不超过 16 MiB。
大文件或二进制文件继续使用流式 `Read`。跨页遍历沙箱可用
`iterator := client.Sandboxes().Iterate(options)`，调用 `iterator.Next(ctx)` 直到 `io.EOF`，
并使用 `defer iterator.Close()`。迭代器最多保留一页，可取消，不保证变化中的远端列表具有
快照语义；需要自行控制游标时继续使用 `ListPage`。参见
[文件 Cookbook](examples/cookbook/01_default/main.go) 和
[列表 Cookbook](examples/cookbook/05_cursor_list/main.go)。

Tool 和预热任务是账号级控制面资源，只通过显式 Client 提供：

```go
tools, err := client.Tools().List(ctx, agr.ToolListOptions{Limit: 20})
if err != nil {
	return err
}

task, err := client.PreCacheImages().Create(ctx, agr.CreatePreCacheImageOptions{
	Image:        "ccr.ccs.tencentyun.com/example/runtime:v1",
	RegistryType: agr.ImageRegistryPersonal,
})
```

Deployment 也只通过显式 Client 使用。控制操作返回不可变快照；`Connect` 返回绑定一个
Tool 端口的本地连接：

```go
deployment, err := client.Deployments().WaitFor(ctx, deploymentID, agr.DeploymentActive)
if err != nil {
	return err
}
connection, err := client.Deployments().Connect(ctx, deployment.ID, agr.DeploymentConnectOptions{Port: 8080})
if err != nil {
	return err
}
defer connection.Close() // 只关闭本地 HTTP/SSE/WebSocket 操作

response, err := connection.Do(ctx, agr.DeploymentRequest{Method: http.MethodGet, Path: "/health"})
```

普通 HTTP 和流式读取 SSE 都使用 `Do`。`DialWebSocket` 返回 SDK 自有、支持 context 的
WebSocket handle。访问 Token、目标 authority 和 affinity 状态不进入公共 API，请求也不能
选择其他主机。完整流程见 [Deployment Cookbook](examples/cookbook/08_deployment/main.go)。

`Client` 的边界有意大于 Sandbox。后续一级资源只有在服务契约、生命周期、错误、测试和
Cookbook 用户旅程齐备后才会作为同级服务加入；仓库不发布占位服务。

## 已有 Token 直连数据面

如果应用已经持有运行中沙箱的 `envd` 域名和实例 Token（例如调用 AGS
`AcquireSandboxInstanceToken` 或直接取自 E2B 网关返回的 `envdAccessToken`），可以使用
`agr.NewSandboxConnection` 直接通过 HTTPS 执行 `Files()` 和 `Commands()`，不查云、不探测、
不恢复、不续期。通过 `TokenProvider` 可在 Token 轮换后继续复用同一个 `http.Transport` 连接池，
通过 `HTTPClient` 可注入自定义传输层（例如仅用 `tcp4` 拨号并保留 Host、TLS SNI 和证书校验）：

```go
conn, err := agr.NewSandboxConnection(agr.SandboxConnectionOptions{
	Host:          sandboxHost, // 仅主机名或 host:port，不带协议
	TokenProvider: agr.SandboxTokenProviderFunc(fetchCurrentToken),
	HTTPClient:    customHTTPClient,
})
if err != nil {
	return err
}
defer conn.Close() // 只释放本地流，不修改远端沙箱，也不关闭调用方 Transport

result, err := conn.Commands().Run(ctx, "/bin/sh", agr.CommandOptions{
	Args: []string{"-c", "echo ok"},
})
```

完整示例见 [直连数据面 Cookbook](examples/cookbook/13_direct_connection/main.go)。

`client.Volumes()` 和 `client.VolumeTemplates()` 当前处于 **Experimental** 阶段（对应
控制面 schema 仍依赖 patch）。一个 Tool mount 只能选择 `StorageSource`、`ToolVolumeRef` 或
`ToolVolumeTemplateRef` 中的一种来源。`${metadata.session_id}` 等模板复用键会原样发送。
删除 Sandbox 或 Tool 不会隐式删除独立 Volume；Retain 策略产生的 Volume 也需要显式清理。
完整流程见 [持久卷 Cookbook](examples/cookbook/09_persistent_volume/main.go)。

`client.SessionSpaces()` 和 `client.Sessions()` 管理 Session 空间、Session 和 Event。
调用方必须使用 `SessionRef{SpaceID, UserID, SessionID}` 标识 Session，SDK 不补全默认
Space 或 User。CustomState、StateDelta、事件 Metadata、Extensions 和函数载荷必须是有界
JSON 对象。SDK 不重试 AppendEvent。完整流程见
[Session 与 Event Cookbook](examples/cookbook/10_session_events/main.go)。

`client.Registries()` 管理 Registry 和 Record。Record 必须通过
`client.Registries().Records(registryID)` 绑定明确的 Registry，不存在隐式默认 Registry。
Version ID 与 Label 使用互斥选择器。描述符和审计 JSON 会被复制并限制在 1 MiB 内。
`Preview` 是只读操作，`Sync` 是显式 mutation，SDK 不自动重试。Registry 支持 CUSTOM、
MCP/A2A/AG-UI 的 MANUAL 或 URL_IMPORT、内联 Skill 文本和 `TAR_PACKAGE`。Skill 包通过
有界流式接口上传和下载，并在本地校验 SHA-256；短期预签名 URL 始终留在 SDK 内部，SDK
不会解压下载内容。完整流程见 [Registry 元数据 Cookbook](examples/cookbook/11_registry_records/main.go)
和 [Skill 包 Cookbook](examples/cookbook/12_registry_skill_package/main.go)。

## 能力

| 范围 | API |
| --- | --- |
| Sandbox 控制面 | `Create`、`Connect`、`Get`、偏移量 `List`、游标 `ListPage`/`Iterate`、`Pause`、`Resume`、`WaitFor`、`Update`、`Delete` |
| 数据面直连 | `NewSandboxConnection`（`Files`、`Commands`、按请求 `SandboxTokenProvider`、自定义 `http.Client`、连接池复用） |
| 文件 | 流式 `Read`/`Write`、有界 UTF-8 `ReadText`、`Stat`、`Exists`、`List`、`MakeDir`、`Move`、`Remove`、`Watch` |
| 命令 | `Run`、`Start`、`List`、`Connect`、有界输出、输入和信号 |
| Code | `Run`、受管理 Context、显式外部 Context 引用、有界回调 |
| PTY | 启动屏障、输入、窗口调整、有界事件流 |
| Metrics | 十项类型化指标，支持 `Start`、`End`、采样周期和部分成功 |
| Tool | `Create`、精确 `Get`、偏移量 `List`、`Update`、`WaitFor`、幂等 `Delete` |
| 镜像预热 | 按镜像、摘要和镜像仓库类型执行 `Create`、`Get` |
| Deployment 控制面 | `Create`、`Get`、`List`、`Update`、`WaitFor`、`Delete`、`WaitDeleted` |
| Deployment 数据面 | 直连受管 HTTP/SSE `Do`、支持 context 的 WebSocket、Token 刷新、affinity |
| SessionSpace | `Create`、精确 `Get`、偏移量 `List`、`Update`、`Delete` |
| Session 与 Event | Session `Create`、精确 `Get`、偏移量 `List`、`Update`、`Delete`；Event `AppendEvent`、`ListEvents` |
| Registry | Registry 与 Record CRUD/List、Version 审批和 Label、审计日志、显式 `Preview`/`Sync`、有界 Skill 包上传下载 |
| Experimental Volume | `Create`、精确 `Get`、偏移量 `List`、`Update`、`Delete` |
| Experimental VolumeTemplate | `Create`、精确 `Get`、偏移量 `List`、`Update`、`Delete`、Tool reuse-key 挂载 |

## 生命周期规则

- `Sandbox.Close()` 和 `SandboxConnection.Close()` 只释放本地 reader、流和观察任务，
  不删除远端实例，也不关闭调用方提供的 HTTP Transport。
- `Sandbox.Delete(ctx)` 显式停止远端实例，NotFound 按幂等成功处理。
- Pause 在提交控制面请求前使当前数据面 generation 失效。Resume 获取新的连接材料。旧
  reader、handle、watch、PTY、Code execution 和受管理 Context 不会恢复。
- context 取消只停止本地观察，不能证明远端 mutation 或进程已撤销。
- SDK 不自动重试 mutation。
- Tool mutation 回执只表示服务已受理，不是 SDK 拼装的 `ToolInfo` 快照。`ToolInfo` 和预热
  结果都是值对象，不需要 `Close`。
- 删除 Tool 不会级联删除 Sandbox。应先删除依赖实例，再删除本次流程创建的 Tool ID。
- 创建预热任务不表示镜像已就绪。应使用返回的完整镜像、摘要和仓库类型引用轮询 `Get`。
  稳定输入只支持 `enterprise` 和 `personal`；服务行为未验证前不承诺 `custom`。
- `DeploymentConnection.Close()` 取消本连接正在进行的 HTTP/SSE/WebSocket 操作，不删除
  Deployment。删除是异步操作，调用方应显式调用 `Delete` 和 `WaitDeleted`。
- Deployment Token 按需获取并由 SDK 内部刷新和脱敏，不作为公共参数或返回值。服务返回
  401 时，SDK 将响应交给调用方并使缓存 Token 失效，不自动重放请求。
- Registry 与 Record 是账号级控制面值对象，不需要 `Close`。删除 Registry 前应先删除其
  Record。Registry mutation、`Sync` 和 Skill 包上传不自动重试。下载失败时目标 Writer
  可能已写入前缀；需要原子替换时应先写临时文件。

Create 和 Resume 接受 30 秒至 24 小时的整秒 Timeout。Update 最低为 300 秒。Connect
先读取实例状态：PAUSED 使用 Resume 规则，RUNNING 使用 Update 规则。SDK 会原样发送
合法值；已部署的 Cloud 策略仍可能拒绝 30～299 秒，此时 SDK 返回原始结构化服务错误，
不会提升参数或自动重试。

## 错误处理

使用 `errors.As` 读取 `*agr.Error`。稳定字段包括 `Code`、`Reason`、`Operation`、
`RequestID`、`Retryable`、`InstanceID`、`ResourceType`、`ResourceID` 和可选 mutation
证据。格式化错误不会输出凭证、授权头、资源 ID、Cause 或响应正文。

## 开发

```bash
make verify
```

默认测试不会访问云端。真实云测试必须显式启用，具体变量和清理要求见
[贡献指南](CONTRIBUTING-zh.md)。协议与控制面来源记录在 [`contracts/`](contracts/) 中。
v2 控制面 manifest 固定 CLI revision 和来源 channel，记录有效契约哈希，以及各 Action
所属资源、成熟度、typed route、请求/响应类型和引用对象闭包。

1.0 之前采用单轨版本发布（`v0.x.y`），不再拆分 `-preview.N` 预发布版本，也不提供运行时
Preview 开关、环境变量切换、请求级 Channel 或 Go build tag。控制面 schema 仍依赖 patch
的能力在 GoDoc 中标注为 **Experimental** 并在 `contracts/control-plane.json` 中记录成熟度；
`v1.0.0` 及以上版本的发布门禁会拒绝未转正的实验性 Action 或字段。

实现边界见 [架构说明](ARCHITECTURE-zh.md)，更多示例见
[Cookbook](examples/cookbook/README.md)。安全问题请按 [安全策略](SECURITY.md) 报告。

## 许可证

本项目使用 Apache License 2.0。详见 [LICENSE](LICENSE)、[NOTICE](NOTICE) 和
[SOURCE_ATTRIBUTION.md](SOURCE_ATTRIBUTION.md)。
