# MyGoSpeak 开发约定

## 错误处理

- Go 直接返回调用结果或 `return err`，Rust 用 `?` 透明转换，不为补充操作名逐层包装错误。
- 仅在多个独立操作都失败时合并错误；回滚成功返回原错误，清理失败也要完成资源释放和状态更新。
- 仅自身校验失败时创建领域错误；取消、超时、重试和会话过期分开判断，不用模糊错误覆盖真实原因。
- IPC/FFI 必须转换时保留底层原因；UI 只加一次中文说明；不把签名 URL 写入日志或界面。服务器欢迎消息和公告中的链接可保留 MyGo Markdown 原生悬停提示，无需单独隐藏签名参数。

## 运行时约束

- 依赖与 UI：优先使用依赖库的原生能力；界面优先使用 MyGo 原生组件与 API，不自行重造已有功能。
- UI 线程：MyGo 界面更新回到 UI 线程；耗时操作放后台，按操作顺序记录意图，不让过期回调覆盖新状态。
- 持久化与语音：只持久化手动闭麦和扬声器静音，不持久化自动闭麦；语音上行必须加密，不降级明文；读取配置/状态/档案失败时不覆盖原文件。
- 生成文件：不要手改 MyGo 生成的 `*_native.go` 和 `mygo.rs`。

## 构建

- 在 `nix develop`（或 `direnv`）内执行命令；未安装 `mygo` 时用 `go run "github.com/egoist/mygo/cmd/mygo@$(go list -m -f '{{.Version}}' github.com/egoist/mygo)"`。
- 开发运行：`mygo dev`；Linux 和 macOS 本机构建发布包：`nix run .#native`（输出到 `build/`）；Linux 交叉构建 Windows x64 / ARM64 安装包与便携 ZIP：`nix run .#windows`、`nix run .#windows-arm64`。
- 原生模块：改完原生 Go 接口先跑 `mygo native check` 重新生成 FFI，单独构建宿主原生库用 `mygo native build -target host ./internal/audioengine` 或 `./internal/liveengine`。

## 验证

改动完成及提交前，使用 `nix fmt` 格式化，执行 `git diff --check`，并按涉及范围运行：

- Go：`go test ./...`、`go vet ./...`、`golangci-lint run ./...`；涉及并发加跑 `CGO_ENABLED=1 go test -race`，涉及界面加跑 `mygo vet .` 与 MyGo Tester，涉及条件编译按对应 `GOOS`/`GOARCH` 检查。
- Rust：在对应 crate 目录运行 `cargo test --locked`、`cargo clippy --locked --all-targets -- -D warnings`，并用 `mygo native build -target host` 构建受影响模块。
- Nix：`nix flake check --all-systems --no-build`。
