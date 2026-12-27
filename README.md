# KOOK Go SDK

一个面向 [KOOK API v3](https://developer.kookapp.cn/doc/reference) 的 Go SDK，封装 HTTP API、WebSocket 事件连接和安全 Webhook 处理。模块保持 v1 路径，最低支持 Go 1.21。

## 使用指南和文档

- [完整使用与部署指南](https://oggeu.com/posts/Docs/kook-go-sdk-usage-guide)
- [可编译示例](examples)
- [测试指南](TESTING.md)
- [安全策略](SECURITY.md)
- [变更记录](CHANGELOG.md)

## 安装

```bash
go get github.com/OggEu127/kook.go@v1.3.1
```

README 描述当前分支。使用已发布版本时，建议固定版本号，并以对应 Git tag 中的文档为准。

## 连接与限流

`Connect()` 在网关不可用时持续重试，可从其他协程调用 `ws.Close()` 停止。断线后默认间隔 8、16 秒尝试恢复，失败后重新获取 Gateway，退避上限为 60 秒。收到服务端重连信令时清空会话。离线事件在 Resume ACK 后派发，缓冲上限由 `MaxEventBuffer` 控制。

客户端在本地令牌桶之外按服务端 Bucket 和全局配额等待。重试取 Reset 和 Retry-After 的较长值。可用请求 context 限制等待时间。

## 快速开始

```go
client, err := kook.NewClientWithError(os.Getenv("KOOK_TOKEN"))
if err != nil {
	log.Fatal(err)
}
defer func() { _ = client.Close() }()

ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()

me, err := client.User.GetMe(ctx)
if err != nil {
	log.Fatal(err)
}
log.Printf("bot: %s (%s)", me.Username, me.ID)
```

`NewClientWithError` 会返回空 Token、nil HTTP client/logger，以及非法重试或限流配置产生的错误。`Client.Close` 可以重复调用；关闭后的请求返回 `ErrClientClosed`。

## WebSocket 事件

普通消息按 `MessageType` 分发，系统事件按 `extra.type` 中的 `SystemEventType` 分发：

KOOK 客户端发送的文本是 KMarkdown（`type=9`）。接收文字消息时，应同时注册 `MessageTypeText`（1）和 `MessageTypeKMD`（9）。

```go
ws, err := kook.NewWebSocketClientWithError(client, false)
if err != nil {
	log.Fatal(err)
}
defer func() { _ = ws.Close() }()

messageHandler := func(event *kook.MessageEvent) {
	content, err := event.TextContent()
	if err == nil {
		log.Println(content)
	}
}
ws.OnMessage(kook.MessageTypeText, messageHandler)
ws.OnMessage(kook.MessageTypeKMD, messageHandler)

if err := ws.Connect(); err != nil {
	log.Fatal(err)
}
// Connect 建立连接后返回；应用应继续运行，退出时调用 Close。
```

WebSocket 使用有界事件队列。只有处理器执行完成后才提交用于恢复连接的 SN；队列溢出、乱序缓冲溢出或序列缺口超时会关闭当前连接并尝试重连。重放可能产生重复事件，因此业务处理器应具备幂等性并尽快返回。

## Webhook

```go
handler, err := kook.NewWebhookHandlerWithError(
	client,
	os.Getenv("KOOK_ENCRYPT_KEY"),
	os.Getenv("KOOK_VERIFY_TOKEN"),
)
if err != nil {
	log.Fatal(err)
}

// 注册 OnMessage、OnSystemEvent 或 OnAnyEvent 后启动服务。
// 退出时使用带截止时间的 context 调用 handler.Shutdown(ctx)。
```

Webhook 默认拒绝空 `verify_token`，限制压缩请求体为 1 MiB、解压后为 8 MiB，并使用容量 256 的单 worker 顺序队列。队列满时返回 503，且不会写入去重状态。内建服务器使用私有 mux 和 HTTP 超时；完整程序见 [webhook_bot](examples/webhook_bot/main.go)。

## 请求、限流与重试

- JSON、multipart 和 Badge 二进制请求共享限流、重试与错误解析逻辑。
- `GET`、`HEAD`、`PUT`、`DELETE` 属于可安全重试的方法。
- `POST`、`PATCH` 默认仅在服务端明确返回 429 时重试；`RetryNonIdempotent` 会放宽限制，也会增加重复写入风险。
- `MaxRetries` 表示首次请求之外的最大重试次数；`MaxRetries: 3` 最多执行 4 次请求。
- `Retry-After` 支持秒数和 HTTP-date，等待可以被 `context` 取消。
- 日志不会输出请求体、响应体或凭据；URL 中的 Token、授权码和 Client Secret 会被脱敏。

## v1.1.1 兼容边界

常见旧位置参数调用和当前 Params 调用可以同时使用；非法参数组合返回 `ValidationError`，不会 panic。`Role`/`Emoji` 与 `GuildRole`/`GuildEmoji` 分别指向同一服务实例。

返回值不兼容的方法保留当前签名，并提供 `UpdateEmojiLegacy`、`HandleFriendRequestLegacy`、`UpdateIntimacyLegacy` 和 `ReplyThreadLegacy`。历史上存在但未被当前官方文档确认的端点只保留编译兼容入口，调用返回可由 `errors.Is(err, kook.ErrUnsupportedEndpoint)` 判断的错误，并且不会发送网络请求。

## 测试

默认离线验收不需要 KOOK 凭据：

```bash
go test -short ./...
go test -race -short ./...
go vet ./...
go build ./...
git diff --check
```

安装 golangci-lint 2.12.2 和 govulncheck 1.1.4 后，可以运行完整检查：

```bash
make verify
```

真实只读集成测试所需环境变量，以及默认禁用的写入测试和 OAuth 测试，见 [TESTING.md](TESTING.md)。不要把 KOOK Token、OAuth 授权码或其他凭据写入仓库、命令行参数或日志。

许可证见 [LICENSE](LICENSE)。
