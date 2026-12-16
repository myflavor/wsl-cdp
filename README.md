# wsl-cdp

在 WSL2 / 容器里通过 stdio MCP 控制 Windows 侧 Edge 浏览器，并把浏览器生命周期工具叠加到 `chrome-devtools-mcp` 上。

一个 MCP server 同时提供：

- `chrome-devtools-mcp` 的全部页面工具（`navigate_page`、`click`、`take_snapshot` 等）
- 浏览器生命周期工具：`browser_status`、`browser_start`、`browser_stop`
- 调用页面工具前自动懒启动浏览器（未启动时才拉起，不会在对话开始时启动）

## 架构

```
Claude Code (WSL2 / 容器)
   │  stdio (JSON-RPC)
   ▼
wsl-cdp-linux  (Linux 侧 MCP 聚合代理)
   ├─ 启动子进程: npx -y chrome-devtools-mcp@latest --browserUrl http://<wsl-gateway>:9222
   ├─ 拦截 tools/list  → 追加 browser_status / browser_start / browser_stop
   ├─ 拦截 browser_*   → 直接处理
   └─ 其他 tools/call  → 先确保浏览器就绪，再透传给子进程
                              │
                              ├─(WSL interop)→ wsl-cdp-win.exe serve
                              │                   ├─ 启动 msedge.exe --remote-debugging-port=9222
                              │                   │    --user-data-dir=%USERPROFILE%\.wsl-cdp
                              │                   └─ 监听 <wsl-gateway>:9222 → 转发 127.0.0.1:9222
                              │
                              └─(WSL interop)→ wsl-cdp-win.exe stop
                                                  └─ 仅结束命令行含 .wsl-cdp 的 msedge.exe
```

Edge 在 Windows 上只监听 `127.0.0.1:9222`（会忽略 `--remote-debugging-address`），所以需要 Windows 侧 helper 在 WSL 网关 IP 上做 TCP 转发。两个二进制都放在 Linux 侧（`~/.local/bin`），Windows helper 通过 WSL interop 执行。

## 安装

需要 `~/.local/bin` 目录已存在（脚本不会自动创建）：

```bash
mkdir -p ~/.local/bin
curl -sSL https://raw.githubusercontent.com/myflavor/wsl-cdp/main/scripts/install.sh | bash
```

脚本会从 GitHub Releases 下载并安装两个文件：

| 文件 | 说明 |
|------|------|
| `~/.local/bin/wsl-cdp-linux` | Linux 侧 MCP 聚合代理（x86_64 ELF） |
| `~/.local/bin/wsl-cdp-win.exe` | Windows 侧 helper（x86_64 PE，由 `wsl-cdp-linux` 自动定位同目录下的它） |

## .mcp.json 示例

项目 `.mcp.json` 或 Claude Code 全局 MCP 配置（例如放在 `~/.claude-st/` 下被 `claude-st` 自动加载为 `wsl-cdp.mcp.json`）：

```json
{
  "mcpServers": {
    "wsl-cdp": {
      "command": "wsl-cdp-linux"
    }
  }
}
```

`wsl-cdp-linux` 通过 `PATH` 查找；如果客户端启动环境不包含 `~/.local/bin`，把 `command` 改成绝对路径 `/home/<user>/.local/bin/wsl-cdp-linux` 即可。

## 工具行为

| 工具 | 行为 |
|------|------|
| `browser_status` | 探测 `http://<wsl-gateway>:9222/json/version`，返回 `{"running":...,"cdpUrl":...}`，不启动浏览器 |
| `browser_start` | 未运行时拉起 Windows helper 启动 Edge 并等待 CDP 就绪；已运行则直接返回状态 |
| `browser_stop` | 调用 helper 精准结束 `.wsl-cdp` 配置的 Edge 进程，等待端口释放，不影响日常 Edge |
| 其他页面工具 | 转发前自动确保浏览器已启动，失败时返回 `isError: true` 的 MCP 结果 |

- 浏览器数据目录固定为 Windows 当前用户的 `%USERPROFILE%\.wsl-cdp`，日志在 `%USERPROFILE%\.wsl-cdp\wsl-cdp.log`。
- 多个 Claude 会话可以同时使用：`serve` 以 `172.19.0.1:9222` 端口绑定作为单例锁，只有一个 helper 负责启动/转发；浏览器是全局共享的，`browser_stop` 会关闭这个共享实例。
- 关闭 Claude 会话（代理退出）不会关闭浏览器；需要关闭时由 agent 显式调用 `browser_stop`。
- 浏览器被 `browser_stop` 后再次启动时，`chrome-devtools-mcp` 会自动重连，无需重启代理。

## 环境变量（可选）

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `WSL_CDP_HOST` | 读 `/proc/net/route` 默认网关 | Windows 侧 WSL 网关 IP |
| `WSL_CDP_PORT` | `9222` | Edge 调试端口 |
| `WSL_CDP_WIN_EXE` | 与 `wsl-cdp-linux` 同目录的 `wsl-cdp-win.exe` | helper 路径 |
| `WSL_CDP_DATA_DIR` | `%USERPROFILE%\.wsl-cdp`（由 helper 解析） | Windows 侧用户数据目录 |
| `WSL_CDP_CHROME_CMD` | `npx -y chrome-devtools-mcp@latest` | 自定义 chrome-devtools-mcp 启动命令（会自动追加 `--browserUrl`） |

## 从源码编译

在 WSL / Linux 里执行：

```bash
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o ~/.local/bin/wsl-cdp-linux ./cmd/wsl-cdp-linux

GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o ~/.local/bin/wsl-cdp-win.exe ./cmd/wsl-cdp-win

chmod +x ~/.local/bin/wsl-cdp-linux ~/.local/bin/wsl-cdp-win.exe
```

运行单元测试：

```bash
go test ./cmd/wsl-cdp-linux
```

## 发布

推送 tag 即可自动构建并发布 Release：

```bash
git tag v0.1.0
git push origin v0.1.0
```

GitHub Action 会：

- 在 2 个目标上编译（Linux x86_64、Windows x86_64）
- 运行 Linux 侧单元测试
- 创建 GitHub Release 并上传产物：
  - `wsl-cdp-linux-amd64`
  - `wsl-cdp-windows-amd64.exe`
