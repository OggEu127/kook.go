# 测试指南

## 独立协议契约

运行 `go test -short ./kook -run '^TestOfficialContract' -count=1`。测试仅通过公开接口访问本地模拟服务，用手写的 HTTP 响应和 WebSocket 帧验证自动恢复、共享限流桶和字段解码，无需真实令牌。完整离线套件还包括一次等待 14 秒的限流重试。

## 离线验收

项目支持 Go 1.21.x 与当前稳定 Go。完整离线检查：

```bash
go test -short ./...
go test -race -short ./...
go vet ./...
golangci-lint run ./...
govulncheck ./...
go build ./...
git diff --check
```

锁定的质量工具版本为 golangci-lint 2.12.2 和 govulncheck 1.1.4。依赖应在 Go 1.21 下执行 `go mod tidy`，避免意外提高最低 Go 版本。

## 真实只读集成测试

不带 `-short` 的 `TestKOOKReadOnlyIntegration` 只读取现有资源，不创建、修改或删除 KOOK 数据。运行前安全注入下列环境变量：

```text
KOOK_TOKEN
KOOK_TEST_GUILD_ID
KOOK_TEST_TEXT_CHANNEL_ID
KOOK_TEST_VOICE_CHANNEL_ID
KOOK_TEST_THREAD_CHANNEL_ID
KOOK_TEST_USER_ID
KOOK_TEST_CHAT_CODE
KOOK_TEST_MESSAGE_ID
KOOK_TEST_ROLE_ID
KOOK_TEST_EMOJI_ID
```

然后运行：

```bash
go test ./kook -run '^TestKOOKReadOnlyIntegration$' -count=1 -v
```

不要把凭据写入 `.env`、测试夹具、命令行参数、日志或仓库文件。CI 不运行真实集成测试。

## 显式排除的测试

写入测试只有设置 `KOOK_ENABLE_MUTATION_TESTS=1` 才会执行；OAuth 授权码测试只有设置 `KOOK_ENABLE_OAUTH_TEST=1` 才会执行。它们不属于本项目的默认验收，也不应使用生产服务器或一次性授权码自动运行。
