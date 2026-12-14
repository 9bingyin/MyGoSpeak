# MyGoSpeak 开发约定

- 用简体中文沟通。先看当前 diff，保留已有修改。只改任务需要的代码，不顺手重构无关模块。
- 优先删除重复状态和无用分支，复用现有接口。不要为单个调用点引入通用框架。

## 错误处理

- Go 优先直接返回调用结果或 `return err`；Rust 优先用 `?` 和透明转换。不要为了补充操作名逐层包装错误。
- 仅在多个独立操作都失败时合并错误。回滚成功时返回原错误；清理失败也要完成必要的资源释放和状态更新。
- 自身校验失败才创建领域错误。取消、超时、重试和会话过期要分开判断，不用模糊的错误替换真实原因。
- IPC、FFI 必须转换时保留底层原因。UI 只加一次中文操作说明。不要把签名 URL 写入日志或界面。

## 运行时约束

- MyGo 界面更新回到 UI 线程。耗时操作放到后台，按用户操作顺序记录意图，不让过期结果覆盖新状态。
- 只持久化手动闭麦和扬声器静音，不把自动闭麦当成用户偏好。语音上行使用会话加密，不自动降级成明文。
- 持久化数据读取失败时，不用默认值覆盖原文件。不要手改 MyGo 生成的 `*_native.go` 或 `mygo.rs`。

## 构建

- 在 `nix develop`（或 `direnv`）环境内执行构建；未全局安装 `mygo` 时，用 `go run "github.com/egoist/mygo/cmd/mygo@$(go list -m -f '{{.Version}}' github.com/egoist/mygo)"` 调用与 `go.mod` 一致的版本。
- 当前平台开发运行用 `mygo dev`，构建发布包用 `mygo build`（产物输出到 `build/`）；Linux 上交叉构建 Windows x64 安装包与便携 ZIP 用 `nix run .#windows`。
- 修改原生 Go 接口后先运行 `mygo native check` 重新生成 FFI 文件，单独构建宿主原生库用 `mygo native build -target host ./internal/audioengine` 或 `./internal/liveengine`。

## 验证

- 优先加强现有测试，只为实际回归风险增加用例。临时故障注入用仓库外的 `go test -overlay`。
- 按改动运行 `go test ./...`、`go vet ./...` 和 `git diff --check`。并发改动跑 `go test -race`，界面改动跑 `mygo vet .` 并用 MyGo Tester 检查交互。
- 原生模块改动在对应 `rust/` 目录运行 `cargo test --locked` 和 `cargo clippy --locked --all-targets -- -D warnings`，再用 `mygo native build -target host` 构建对应模块。只格式化改动的手写文件。
