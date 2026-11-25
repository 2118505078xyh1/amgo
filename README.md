# AMgo — 代理管理

一个纯 Go 编写的 Windows 桌面面板，使用 [mygo](https://github.com/egoist/mygo) 原生 UI 渲染。
单个 exe，无 Node / Electron、无 cgo、无额外运行时依赖。

## 功能

三个固定标签页：

| 页面 | 功能 |
| --- | --- |
| **对话管理** | 汇总本机各 agent 的会话记录，按 agent 过滤、分页浏览；可复制打开命令，支持勾选多条批量删除（会话文件移入回收站） |
| **agent更新** | 检测已安装 agent 的当前版本与 npm 最新版本，生成/执行更新命令，显示最近刷新时间 |
| **全球热门** | 展示 OpenRouter 模型榜、opencode 日榜、OpenRouter 应用榜，带 24 小时缓存 |

界面文字为简体中文，深色程序员风格，主色蓝/青；文本可选中复制。

## 支持的 agent

Pi、OpenCode、Claude Code、Codex、omp、DSH、Argent、ArgentGo、ZCode、Kimi。
会话数据均从各 agent 的标准用户目录读取，不上传、不联网发送。

## 构建

需要 Windows 10/11 与 Go 1.27+。

```bat
build.bat
```

该脚本会执行：

1. `go build -ldflags "-H=windowsgui" -o amgo.exe .`（GUI 子系统，无黑窗口）
2. 把 `amgo.exe` 与 `amgo.ico` 复制到 `%LOCALAPPDATA%\Programs\AMgo\`

图标资源由 `amgo.rc` / `amgo.ico` 经 `windres` 生成 `amgo.syso` 后编译进 exe；
`icon.png` 同时用于窗口标题栏与任务栏图标。若修改了图标，需先用 `windres` 重新生成
`amgo.syso`，例如：

```bat
windres -i amgo.rc -o amgo.syso -O coff
```

## 运行

直接启动 `%LOCALAPPDATA%\Programs\AMgo\amgo.exe`，或从桌面快捷方式打开。

默认使用 CPU 渲染（省内存）。如需显式启用 GPU，可设置环境变量：

```bat
set MYGO_GPU=1
```

## 配置

以下环境变量均可覆盖自动探测结果，不设置时使用各软件的标准安装位置：

| 变量 | 用途 |
| --- | --- |
| `ZCODE_EXE` | ZCode 可执行文件位置，默认 `%LOCALAPPDATA%\Programs\ZCode\ZCode.exe` |
| `DSH_DESKTOP_EXE` | DSH 可执行文件位置 |
| `PI_HOME` / `PI_AGENT_DIR` | Pi 配置与会话目录 |
| `KIMI_BIN` | Kimi 可执行文件位置 |
| `WORKBUDDY_ROOT` / `DSH_HOME` | 相应 agent 的数据根目录 |

程序不会把任何本机绝对路径写死在源码里。

## 隐私

- 会话内容只在本地读取与展示，不上传到任何服务器。
- 「全球热门」只请求 OpenRouter / opencode 的公开榜单接口。
- 仓库中不包含任何真实会话截图、个人路径或密钥。

## 许可证

[Apache License 2.0](LICENSE)。
