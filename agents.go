package main

// agents.go —— Agent 检测与版本检测（移植自 agent-manager/src/agents.rs + pi.rs）。
//
// 这一页负责三件事：
//   * 检测本机装了哪些 agent（配置文件在不在），顺带读出当前模型 / effort；
//   * 从本机可执行文件拿现版本、从 npm registry / nightly feed 拿最新版本；
//   * 生成「复制更新命令」文本，以及打开 DSH 官方安装包下载页。
//
// 约定：网络失败一律静默（Latest 留空），不弹窗、不写 Error；子进程一律
// HideWindow，避免闪出控制台窗口。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// agentDef —— 一个「配置文件存在 = 已安装」的 agent（对应 Rust Agent）。
type agentDef struct {
	id    string
	name  string
	file  string // 相对主目录，用 "/" 分隔
	shape string // top / nested / toml / yaml-nested
}

// agentsRegistry —— Pi 系加上 rpi。
var agentsRegistry = []agentDef{
	{id: "pi", name: "Pi", file: ".pi/agent/settings.json", shape: "nested"},
	{id: "rpi", name: "rpi", file: ".rpi/agent/settings.json", shape: "rpi"},
	{id: "opencode", name: "OpenCode", file: ".config/opencode/opencode.json", shape: "top"},
	{id: "claude-code", name: "Claude Code", file: ".claude/settings.json", shape: "top"},
	{id: "codex", name: "Codex", file: ".codex/config.toml", shape: "toml"},
	{id: "omp", name: "omp", file: ".omp/agent/config.yml", shape: "yaml-nested"},
}

// agentOp —— 可更新 agent 的元数据（对应 Rust AgentOp）。
type agentOp struct {
	apiID   string // pi / claude / codex / opencode / omp
	agentID string // 对应 agentsRegistry 里的 id
	pkg     string // npm 包名（查最新版本）
	update  string // 自更新子命令
}

var agentOps = []agentOp{
	{apiID: "pi", agentID: "pi", pkg: "@earendil-works/pi-coding-agent", update: "update"},
	// rpi 是原生 bin（不走 npm），最新版优先读 ~/.rpi/agent/update-check.json。
	{apiID: "rpi", agentID: "rpi", pkg: "", update: "update"},
	{apiID: "claude", agentID: "claude-code", pkg: "@anthropic-ai/claude-code", update: "update"},
	{apiID: "codex", agentID: "codex", pkg: "@openai/codex", update: "update"},
	{apiID: "opencode", agentID: "opencode", pkg: "@opencode/cli", update: "upgrade"},
	{apiID: "omp", agentID: "omp", pkg: "@oh-my-pi/pi-coding-agent", update: "update"},
}

const (
	kimiPackage = "@moonshot-ai/kimi-code"
	dshFeedURL  = "https://download.deepseek.com/dsh-desk/feeds/win-x64/nightly.yml"
)

// ============================================================ 检测入口

// detectAgents —— 检测全部 agent，共 9 行：
//
//	pi / rpi / opencode / claude-code / codex / omp（配置文件存在 = installed），
//	再追加 dsh / zcode / kimicli。
//
// 版本检测（网络 + 子进程）并发跑，别串行拖到面板超时。
func detectAgents() []AgentStatus {
	rows := make([]AgentStatus, 0, 9)
	for _, def := range agentsRegistry {
		rows = append(rows, detectConfigAgent(def))
	}

	// 三个「非配置文件型」agent 的可执行文件位置。
	dshPath := dshExePath()
	zcodePath := zcodeExePath()
	kimiPath := kimiExePath()
	rows = append(rows,
		AgentStatus{ID: "dsh", Name: "DSH", Installed: dshPath != "", Path: dshPath},
		AgentStatus{ID: "zcode", Name: "ZCode", Installed: isAgentFile(zcodePath), Path: zcodePath},
		AgentStatus{ID: "kimicli", Name: "Kimi CLI", Installed: isAgentFile(kimiPath), Path: kimiPath},
	)

	// 并发取版本：每个 goroutine 只写自己那一行，互不干扰。
	var wg sync.WaitGroup
	for i := range rows {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rows[idx] = detectOne(rows[idx])
		}(i)
	}
	wg.Wait()

	// 「复制更新命令」是纯字符串拼接，放在版本检测之后统一填。
	for i := range rows {
		rows[i].UpdateCmd = updateCommandText(rows[i].ID)
	}
	return rows
}

// detectOne —— 唯一从本机拿现版本的入口：按 id 分派。
//
// 只填 Version / Latest / Updatable；Error 留给配置文件解析用（网络失败静默）。
func detectOne(a AgentStatus) AgentStatus {
	var current, latest string
	switch a.ID {
	case "pi":
		current = agentBinVersion(agentBinPath("pi"), 20*time.Second)
		latest = npmLatestVersion("@earendil-works/pi-coding-agent")
	case "rpi":
		current = agentBinVersion(rpiExePath(), 20*time.Second)
		latest = rpiLatestVersion()
	case "claude", "claude-code":
		current = agentBinVersion(agentBinPath("claude"), 20*time.Second)
		latest = npmLatestVersion("@anthropic-ai/claude-code")
	case "codex":
		current = agentBinVersion(agentBinPath("codex"), 20*time.Second)
		latest = npmLatestVersion("@openai/codex")
	case "omp":
		current = agentBinVersion(agentBinPath("omp"), 20*time.Second)
		latest = npmLatestVersion("@oh-my-pi/pi-coding-agent")
	case "opencode":
		current = agentBinVersion(agentBinPath("opencode"), 20*time.Second)
		latest = npmLatestVersion("@opencode/cli")
	case "kimicli":
		current = agentBinVersion(kimiExePath(), 10*time.Second)
		latest = npmLatestVersion(kimiPackage)
	case "zcode":
		// ZCode 的更新源是 localhost 代理，拿不到公网最新版：latest 恒空。
		current = zcodeVersionOf()
	case "dsh":
		if p := dshExePath(); p != "" {
			current = dshVersionOf(p)
		}
		latest = dshFeedCached().version
	default:
		return a
	}

	a.Version = strings.TrimSpace(current)
	a.Latest = strings.TrimSpace(latest)
	a.Updatable = a.Version != "" && a.Latest != "" && versionNewer(a.Latest, a.Version)
	return a
}

// versionNewer —— latest 是否确实比 current 新。
//
// 不能用简单的字符串不等来判断「可更新」：像 DSH 这类通道，本机装的是 0.2.3-alpha.2
// 而 feed 里「最新」是 0.2.2-rc.5（更旧），字符串不等会把「可降级」误报成「可更新」。
// 这里做足够用的语义比较：先比点分数字，再按 semver 预发布规则（有后缀 < 无后缀）。
// 解析不出数字时退回字符串不等。
func versionNewer(latest, current string) bool {
	ln, lp := splitVersion(latest)
	cn, cp := splitVersion(current)
	if len(ln) == 0 || len(cn) == 0 {
		return latest != "" && current != "" && latest != current
	}
	n := len(ln)
	if len(cn) > n {
		n = len(cn)
	}
	for i := 0; i < n; i++ {
		a, b := 0, 0
		if i < len(ln) {
			a = ln[i]
		}
		if i < len(cn) {
			b = cn[i]
		}
		if a != b {
			return a > b
		}
	}
	// 数字部分相同：有预发布后缀的比正式版旧。
	if lp == cp {
		return false
	}
	if lp == "" {
		return true
	}
	if cp == "" {
		return false
	}
	return lp > cp
}

// splitVersion —— "v1.2.3-beta.1+build" → ([1,2,3], "beta.1")。
func splitVersion(v string) ([]int, string) {
	v = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "v"))
	if v == "" {
		return nil, ""
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	pre := ""
	if i := strings.IndexByte(v, '-'); i >= 0 {
		pre = v[i+1:]
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			return nil, ""
		}
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return nil, ""
			}
			n = n*10 + int(c-'0')
		}
		nums = append(nums, n)
	}
	return nums, pre
}

// detectConfigAgent —— 配置文件在不在 = 装没装；在的话顺带读模型 / effort。
// 只认固定几种配置形状，读不出来不猜（对齐 Rust detect）。
func detectConfigAgent(def agentDef) AgentStatus {
	path := filepath.Join(homeDir(), filepath.FromSlash(def.file))
	st := AgentStatus{ID: def.id, Name: def.name, Installed: isAgentFile(path), Path: path}
	// 配置在但可执行文件不在 —— 那就是卸载残留（例：别的工具顺手写了 ~/.claude/settings.json），
	// 不算装。claude-code 就是踩过这个坑：UI 里一直留着一个卸干净的 Claude。
	if st.Installed && def.id == "claude-code" && !agentBinaryExists("claude") {
		st.Installed = false
		return st
	}
	if !st.Installed {
		return st
	}
	text, err := os.ReadFile(path)
	if err != nil {
		st.Error = "读不了文件"
		return st
	}
	switch def.shape {
	case "top", "nested":
		var v map[string]interface{}
		if e := json.Unmarshal(text, &v); e != nil {
			st.Error = fmt.Sprintf("JSON 解析失败：%v", e)
		} else if def.shape == "top" {
			st.Model = agentJSONPath(v, "model")
			st.Effort = agentJSONPath(v, "effort")
		} else {
			st.Model = agentJSONPath(v, "models.default")
			st.Effort = agentJSONPath(v, "models.effort")
		}
	case "toml":
		st.Model = tomlAgentGet(string(text), "model")
		st.Effort = tomlAgentGet(string(text), "model_reasoning_effort")
	case "rpi":
		var v map[string]interface{}
		if e := json.Unmarshal(text, &v); e != nil {
			st.Error = fmt.Sprintf("JSON 解析失败：%v", e)
		} else {
			st.Model = agentJSONPath(v, "defaultModel")
			st.Effort = agentJSONPath(v, "defaultThinkingLevel")
		}
	case "yaml-nested":
		st.Model = yamlChildAgentGet(string(text), "modelRoles", "default")
	}
	return st
}

// ============================================================ 更新命令 / 更新动作

// updateCommandText —— 给「复制命令」按钮用的完整命令行。
//
//   - kimicli -> "<kimi.exe路径>" update -y
//   - zcode   -> ""（由 app 内 updater 更新，前端不显示复制按钮）
//   - 其它    -> "<bin路径> <update子命令>"；opencode 是 upgrade，其它是 update
func updateCommandText(id string) string {
	if id == "kimicli" {
		return quoteAgentArg(kimiExePath()) + " update -y"
	}
	if id == "zcode" {
		return ""
	}
	op := findAgentOp(id)
	if op == nil {
		return ""
	}
	return quoteAgentArg(agentBinPath(op.apiID)) + " " + op.update
}

// updateAgent —— 执行更新动作。
//
// DSH 是 300 MB 的 NSIS 安装包，不走命令行自更新：读 nightly.yml 的 path，
// 用 rundll32 打开官方下载页，由用户自己跑安装程序。其它 agent 跑各自的
// 自更新子命令（3 分钟超时）；zcode 由 app 内 updater 更新。
func updateAgent(id string) error {
	if id == "dsh" {
		feed := dshFeedCached()
		if feed.version == "" {
			return fmt.Errorf("读取不到 DSH 最新版本（nightly feed 不通）")
		}
		if feed.url == "" {
			return fmt.Errorf("nightly feed 里没有 %s 的安装包地址", feed.version)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", feed.url)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		// rundll32 通常会立刻退出；超时说明浏览器已经接手，不算失败。
		if err := cmd.Run(); err != nil && ctx.Err() == nil {
			return fmt.Errorf("打开下载页失败：%v", err)
		}
		return nil
	}
	if id == "zcode" {
		return fmt.Errorf("ZCode 由应用内更新器更新，无需在此执行")
	}
	if id == "kimicli" {
		if _, _, failed := runAgentCmd(kimiExePath(), []string{"update", "-y"}, 180*time.Second, nil); failed {
			return fmt.Errorf("Kimi CLI 更新失败")
		}
		return nil
	}
	op := findAgentOp(id)
	if op == nil {
		return fmt.Errorf("没有这个 agent：%s", id)
	}
	if _, _, failed := runAgentCmd(agentBinPath(op.apiID), []string{op.update}, 180*time.Second, nil); failed {
		return fmt.Errorf("%s 更新命令失败", op.apiID)
	}
	return nil
}

// findAgentOp —— 兼容 claude / claude-code 两种写法。
func findAgentOp(id string) *agentOp {
	for i := range agentOps {
		if agentOps[i].apiID == id || agentOps[i].agentID == id {
			return &agentOps[i]
		}
	}
	return nil
}

// ============================================================ 可执行文件解析

// agentBinPath —— 这个 agent 的可执行文件（找不到就退回命令名本身）。
// pi 优先 ~/.pi/agent/bin/pi.{cmd,ps1}；claude 优先 ~/.local/bin/claude.exe；
// omp 优先 ~/.bun/bin/omp.exe。
func agentBinPath(id string) string {
	switch id {
	case "pi":
		dir := filepath.Join(agentDir(), "bin")
		for _, name := range []string{"pi.cmd", "pi.ps1"} {
			p := filepath.Join(dir, name)
			if isAgentFile(p) {
				return p
			}
		}
		return "pi"
	case "claude", "claude-code":
		native := filepath.Join(homeDir(), ".local", "bin", "claude.exe")
		if isAgentFile(native) {
			return native
		}
		return npmGlobalBinPath("claude")
	case "omp":
		bun := filepath.Join(homeDir(), ".bun", "bin", "omp.exe")
		if isAgentFile(bun) {
			return bun
		}
		return npmGlobalBinPath("omp")
	case "kimi":
		return kimiExePath()
	case "rpi":
		return rpiExePath()
	default:
		return npmGlobalBinPath(id)
	}
}

// rpiExePath —— 原生 bin：%LOCALAPPDATA%\Programs\rpi\rpi.exe > PATH 里的 rpi。
func rpiExePath() string {
	if v := strings.TrimSpace(os.Getenv("RPI_EXE")); v != "" {
		return v
	}
	p := filepath.Join(localAppDataDir(), "Programs", "rpi", "rpi.exe")
	if isAgentFile(p) {
		return p
	}
	return "rpi"
}

// agentBinaryExists —— 可执行文件真的在不在（绝对路径看文件，命令名查 PATH）。
func agentBinaryExists(id string) bool {
	p := agentBinPath(id)
	if p == "" {
		return false
	}
	if filepath.IsAbs(p) {
		return isAgentFile(p)
	}
	_, err := exec.LookPath(p)
	return err == nil
}

// npmGlobalBinPath —— npm 全局安装目录里的 .cmd；找不到就用命令名本身。
func npmGlobalBinPath(name string) string {
	p := filepath.Join(appDataDir(), "npm", name+".cmd")
	if isAgentFile(p) {
		return p
	}
	return name
}

// kimiExePath —— KIMI_BIN > ~/.kimi-code/bin/kimi.exe > npm 全局 > "kimi"。
func kimiExePath() string {
	if v := strings.TrimSpace(os.Getenv("KIMI_BIN")); v != "" {
		return v
	}
	p := filepath.Join(kimiHome(), "bin", "kimi.exe")
	if isAgentFile(p) {
		return p
	}
	return npmGlobalBinPath("kimi")
}

// zcodeExePath —— ZCode 的 exe 位置。
// 优先 ZCODE_EXE 环境变量；否则用标准的每用户安装位置
// %LOCALAPPDATA%\Programs\ZCode\ZCode.exe，不写死任何机器上的盘符。
func zcodeExePath() string {
	if v := strings.TrimSpace(os.Getenv("ZCODE_EXE")); v != "" {
		return v
	}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		return filepath.Join(local, "Programs", "ZCode", "ZCode.exe")
	}
	return filepath.Join(homeDir(), "AppData", "Local", "Programs", "ZCode", "ZCode.exe")
}

// ============================================================ 现版本（本机子进程）

// agentBinVersion —— 跑 <bin> --version，用正则 \d+(\.\d+)+ 抠出版本号。
// stdout 为空时退而读 stderr；任何失败都当「未知」（Version=""）。
func agentBinVersion(bin string, timeout time.Duration) string {
	if bin == "" {
		return ""
	}
	stdout, stderr, failed := runAgentCmd(bin, []string{"--version"}, timeout, nil)
	if failed {
		return ""
	}
	text := stdout
	if strings.TrimSpace(text) == "" {
		text = stderr
	}
	return firstAgentVersion(text)
}

var agVersionRE = regexp.MustCompile(`\d+(?:\.\d+)+`)

func firstAgentVersion(text string) string { return agVersionRE.FindString(text) }

// DSH 的 --version 输出常常夹杂 Electron / 更新器的日志，例如：
//
//	Staging percentage: 1, percentage: 0.021424560114141684, user id: …
//	Update for version 0.2.3-alpha.2 is not available (latest version: 0.2.2-rc.5, downgrade …)
//
// 如果只是「第一个像版本的数字」，就会把百分比 0.0214… 当成版本号。
// 因此这里优先匹配带 "version" 关键字的行，其次只接受整行就是一个三段式版本号的行，
// 既保留 -rc.3 这类预发布后缀，又不会被百分比 / 时间戳误导。
var (
	dshVersionLineRE = regexp.MustCompile(`(?i)\bversion[:\s]+v?(\d+\.\d+(?:\.\d+)?(?:[-+][0-9A-Za-z.\-]+)?)`)
	dshBareVersionRE = regexp.MustCompile(`^v?(\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.\-]+)?)$`)
)

func dshExtractVersion(text string) string {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if m := dshVersionLineRE.FindStringSubmatch(line); m != nil {
			return m[1]
		}
		if m := dshBareVersionRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			return m[1]
		}
	}
	return ""
}

// dshVersionOf —— 从 DSH 拿到现版本。
// 优先试已知 cli.js 路径（ELECTRON_RUN_AS_NODE，约 40ms）；找不到则退回
// 直接跑 "<exe> --version"：DSH 会打印 "Update for version X is not available" 之类的
// 行后启动本地 web server 不退出，所以这里流式读输出，一旦抓到版本号立即 kill 进程，
// 不会卡满超时，也不会在界面上弹窗。
func dshVersionOf(exe string) string {
	if exe == "" {
		return ""
	}
	// 1) 读安装目录里的静态版本文件：零进程、零网络，DSH 开着也照样准。
	//    0.2.x 是 resources/runtime/primary-runtime/runtime.json 的 desktopVersion，
	//    旧版是 resources/app.asar 内 package.json 的 version。
	if v := dshVersionFromDisk(exe); v != "" {
		return v
	}
	// 2) 已知 cli.js 路径（ELECTRON_RUN_AS_NODE，约 40ms）。
	cli := filepath.Join(filepath.Dir(exe), "resources", "app.asar", "dsh", "node_modules",
		"@deepseek-ai", "dsh-desktop-host", "lib", "cli.js")
	if isAgentFile(cli) {
		args := []string{"--expose-internals", cli, "--version"}
		stdout, stderr, failed := runAgentCmd(exe, args, 20*time.Second,
			map[string]string{"ELECTRON_RUN_AS_NODE": "1"})
		if !failed {
			v := dshExtractVersion(stdout)
			if v == "" {
				v = dshExtractVersion(stderr)
			}
			if v != "" {
				return v
			}
		}
	}
	// 3) 兜底：直接 --version，流式读，抓到版本就 kill。
	return dshVersionFromStream(exe)
}

// dshVersionFromDisk —— 从 DSH 安装目录的静态文件里读现版本。
//
// 为什么需要它：DSH 已经在运行时，再启动一个 "<exe> --version" 会因为单实例 /
// 缓存目录被占用而直接退出（只打印 Electron 的 ERROR 行），拿不到版本号，
// 面板上就显示「未知」。静态文件不受这个影响。
func dshVersionFromDisk(exe string) string {
	root := filepath.Dir(exe)
	// 新版：{"desktopVersion":"0.2.3-alpha.2", ...}
	if data, err := os.ReadFile(filepath.Join(root, "resources", "runtime", "primary-runtime", "runtime.json")); err == nil {
		var doc struct {
			DesktopVersion string `json:"desktopVersion"`
		}
		if json.Unmarshal(data, &doc) == nil {
			if v := strings.TrimSpace(doc.DesktopVersion); v != "" {
				return v
			}
		}
	}
	// 旧版：app.asar 的 package.json（asar 头是 pickle：u32 size + json 头）。
	if v := asarPackageVersion(filepath.Join(root, "resources", "app.asar")); v != "" {
		return v
	}
	return ""
}

// asarPackageVersion —— 从 app.asar 头里取出 /package.json 的 version。
// 只解析 asar 的索引，不整块读文件（app.asar 可能上百 MB）。
func asarPackageVersion(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	var head [8]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return ""
	}
	headerSize := int64(binary.LittleEndian.Uint32(head[4:8]))
	if headerSize <= 0 || headerSize > 64<<20 {
		return ""
	}
	buf := make([]byte, headerSize)
	if _, err := io.ReadFull(f, buf); err != nil || len(buf) < 8 {
		return ""
	}
	jsonLen := int64(binary.LittleEndian.Uint32(buf[4:8]))
	if jsonLen <= 0 || jsonLen > headerSize-8 {
		return ""
	}
	var index struct {
		Files map[string]struct {
			Offset string `json:"offset"`
			Size   int64  `json:"size"`
		} `json:"files"`
	}
	if json.Unmarshal(buf[8:8+jsonLen], &index) != nil {
		return ""
	}
	pkg, ok := index.Files["package.json"]
	if !ok || pkg.Size <= 0 || pkg.Size > 1<<20 {
		return ""
	}
	off, err := strconv.ParseInt(pkg.Offset, 10, 64)
	if err != nil || off <= 0 {
		return ""
	}
	base := int64(8) + headerSize
	body := make([]byte, pkg.Size)
	if _, err := f.ReadAt(body, base+off); err != nil {
		return ""
	}
	var doc struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.Version)
}

// dshVersionFromStream —— 启动 "<exe> --version"，逐行读 stdout/stderr，
// 抓到形如 x.y.z 的版本号就立即终止进程并返回；最多等 8 秒。
func dshVersionFromStream(exe string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := buildAgentExecCmd(ctx, exe, []string{"--version"})
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ""
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return ""
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	result := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if v := dshExtractVersion(sc.Text()); v != "" {
				select {
				case result <- v:
				default:
				}
				return
			}
		}
		select {
		case result <- "":
		default:
		}
	}()
	select {
	case v := <-result:
		return v
	case <-ctx.Done():
		return ""
	}
}

// zcodeVersionOf —— reg.exe query 卸载注册表项，取 DisplayName 里 "ZCode " 之后的版本号。
// latest 恒空、updatable=false，所以这里只负责 current。
func zcodeVersionOf() string {
	if !isAgentFile(zcodeExePath()) {
		return ""
	}
	args := []string{"query", `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall`, "/s", "/f", "ZCode"}
	out, errOut, _ := runAgentCmd("reg.exe", args, 10*time.Second, nil)
	for _, line := range strings.Split(strings.ReplaceAll(out+errOut, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "DisplayName") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(t, "DisplayName"))
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "REG_SZ"))
		if strings.HasPrefix(rest, "ZCode ") {
			return strings.TrimSpace(strings.TrimPrefix(rest, "ZCode "))
		}
	}
	return ""
}

// dshExePath —— DSH_DESKTOP_EXE > dsh:// 协议注册项 > 常见安装路径。
// 简化：注册表读取走 reg.exe（不引入 golang.org/x/sys 依赖）。
func dshExePath() string {
	if v := strings.TrimSpace(os.Getenv("DSH_DESKTOP_EXE")); v != "" && isAgentFile(v) {
		return v
	}
	if p := dshExeFromRegistry(); p != "" && isAgentFile(p) {
		return p
	}
	candidates := []string{
		filepath.Join(homeDir(), "AppData", "Local", "Programs", "DeepSeek Harness", "DeepSeek Harness.exe"),
		`C:\Program Files\DeepSeek Harness\DeepSeek Harness.exe`,
	}
	for _, p := range candidates {
		if isAgentFile(p) {
			return p
		}
	}
	return ""
}

// dshExeFromRegistry —— 从 `dsh://` 协议命令里抠出带引号的 exe 路径。
func dshExeFromRegistry() string {
	args := []string{"query", `HKCU\Software\Classes\dsh\shell\open\command`, "/ve"}
	out, _, _ := runAgentCmd("reg.exe", args, 10*time.Second, nil)
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		i := strings.Index(line, "REG_SZ")
		if i < 0 {
			continue
		}
		v := strings.TrimSpace(line[i+len("REG_SZ"):])
		if strings.HasPrefix(v, `"`) {
			if j := strings.Index(v[1:], `"`); j >= 0 {
				return v[1 : 1+j]
			}
		}
		if j := strings.Index(v, " %"); j >= 0 {
			v = v[:j]
		}
		return strings.TrimSpace(v)
	}
	return ""
}

// ============================================================ 最新版本（网络 + 缓存）

type agLatestEntry struct {
	at      int64
	version string
}

const agLatestTTLMS int64 = 60 * 60 * 1000 // 1 小时

var (
	agLatestMu    sync.Mutex
	agLatestCache = map[string]agLatestEntry{}
)

// npmLatestVersion —— npm registry 最新版本，缓存 1 小时。
//
// 简化：不写 Rust 里的 curl / npm view 两级兜底，GET 不通就直接留空（静默）。
func npmLatestVersion(pkg string) string {
	agLatestMu.Lock()
	if e, ok := agLatestCache[pkg]; ok && nowMS()-e.at < agLatestTTLMS {
		v := e.version
		agLatestMu.Unlock()
		return v
	}
	agLatestMu.Unlock()

	url := "https://registry.npmjs.org/" + strings.ReplaceAll(pkg, "/", "%2f") + "/latest"
	version := fetchLatestVersionFromURL(url)

	agLatestMu.Lock()
	agLatestCache[pkg] = agLatestEntry{at: nowMS(), version: version}
	agLatestMu.Unlock()
	return version
}

// fetchLatestVersionFromURL —— accept: application/json，8s 超时，读 .version。
func fetchLatestVersionFromURL(url string) string {
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return ""
	}
	return strings.TrimSpace(body.Version)
}

// rpiLatestVersion —— rpi 的最新版：
//
//  1. 先读 rpi 自己启动时写下的 ~/.rpi/agent/update-check.json（零网络，最贴它自己的口径）；
//  2. 文件不在/是大老的痕迹时，回退 GitHub releases/latest 的 tag（缓存 1 小时）。
//
// 注意：不能用 `rpi update` 去探版本 —— 那会真的执行更新。
func rpiLatestVersion() string {
	const cacheKey = "rpi"
	agLatestMu.Lock()
	if e, ok := agLatestCache[cacheKey]; ok && nowMS()-e.at < agLatestTTLMS {
		v := e.version
		agLatestMu.Unlock()
		return v
	}
	agLatestMu.Unlock()

	version := ""
	if data, err := os.ReadFile(filepath.Join(rpiAgentDir(), "update-check.json")); err == nil {
		var body struct {
			RpiLatest string `json:"rpiLatest"`
		}
		if json.Unmarshal(data, &body) == nil {
			version = strings.TrimSpace(body.RpiLatest)
		}
	}
	if version == "" {
		version = fetchGithubLatestTag(`https://api.github.com/repos/bigfish1913/pi-rust/releases/latest`)
	}

	if version != "" {
		agLatestMu.Lock()
		agLatestCache[cacheKey] = agLatestEntry{at: nowMS(), version: version}
		agLatestMu.Unlock()
	}
	return version
}

// fetchGithubLatestTag —— GitHub releases/latest 的 tag_name，去掉前缀 v。
func fetchGithubLatestTag(url string) string {
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	var body struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(body.TagName), "v")
}

// DSH nightly feed：version + path（安装包地址）。只在拿到版本时缓存 1 小时。
type agDshFeed struct {
	version string
	url     string
}
type agDshFeedEntry struct {
	at   int64
	feed agDshFeed
}

var (
	agDshFeedMu    sync.Mutex
	agDshFeedCache *agDshFeedEntry
)

func dshFeedCached() agDshFeed {
	agDshFeedMu.Lock()
	if agDshFeedCache != nil && agDshFeedCache.feed.version != "" && nowMS()-agDshFeedCache.at < agLatestTTLMS {
		f := agDshFeedCache.feed
		agDshFeedMu.Unlock()
		return f
	}
	agDshFeedMu.Unlock()

	doc := fetchTextValue(dshFeedURL, 10*time.Second)
	var f agDshFeed
	if doc != "" {
		f.version = yamlScalarValue(doc, "version")
		f.url = yamlScalarValue(doc, "path")
	}
	if f.version != "" {
		agDshFeedMu.Lock()
		agDshFeedCache = &agDshFeedEntry{at: nowMS(), feed: f}
		agDshFeedMu.Unlock()
	}
	return f
}

// fetchTextValue —— 抓纯文本（nightly.yml），失败返回空串。
func fetchTextValue(url string, timeout time.Duration) string {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	return string(b)
}

// yamlScalarValue —— 从 `key: value` / `key: >-` + 下一行的 YAML 片段里取标量。
func yamlScalarValue(doc, key string) string {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, key) {
			continue
		}
		rest := t[len(key):]
		if !strings.HasPrefix(rest, ":") {
			continue
		}
		v := strings.TrimSpace(rest[1:])
		if v == "" || v == ">" || v == ">-" || v == "|" || v == "|-" {
			for j := i + 1; j < len(lines); j++ {
				x := strings.TrimSpace(lines[j])
				if x != "" {
					return strings.Trim(x, `"'`)
				}
			}
			return ""
		}
		return strings.Trim(v, `"'`)
	}
	return ""
}

// ============================================================ 子进程 / 文本小工具

// runAgentCmd —— 执行子进程，返回 stdout、stderr、是否失败。
// .cmd/.bat/.ps1 以及 PATH 上的裸名走 cmd /C，否则 Windows 直接 spawn 会 EINVAL。
func runAgentCmd(bin string, args []string, timeout time.Duration, extraEnv map[string]string) (string, string, bool) {
	if bin == "" {
		return "", "", true
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := buildAgentExecCmd(ctx, bin, args)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if len(extraEnv) > 0 {
		env := os.Environ()
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), stderr.String(), true
	}
	return stdout.String(), stderr.String(), false
}

func buildAgentExecCmd(ctx context.Context, bin string, args []string) *exec.Cmd {
	lower := strings.ToLower(bin)
	needsShell := runtime.GOOS == "windows" &&
		(strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat") || strings.HasSuffix(lower, ".ps1") ||
			(!strings.Contains(lower, "/") && !strings.Contains(lower, `\`)))
	if needsShell {
		parts := make([]string, 0, len(args)+1)
		parts = append(parts, bin)
		parts = append(parts, args...)
		quoted := make([]string, 0, len(parts))
		for _, p := range parts {
			quoted = append(quoted, quoteAgentArg(p))
		}
		return exec.CommandContext(ctx, "cmd", "/C", strings.Join(quoted, " "))
	}
	return exec.CommandContext(ctx, bin, args...)
}

// quoteAgentArg —— 含空格 / 引号的参数用双引号包起来。
func quoteAgentArg(s string) string {
	if s == "" {
		return `""`
	}
	if strings.ContainsAny(s, " \t\r\n\"") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

func isAgentFile(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// agentJSONPath —— 取嵌套路径的字符串值，"models.default" -> v["models"]["default"]。
func agentJSONPath(v interface{}, path string) string {
	cur := v
	for _, seg := range strings.Split(path, ".") {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return ""
		}
		cur, ok = m[seg]
		if !ok {
			return ""
		}
	}
	s, _ := cur.(string)
	return s
}

// tomlAgentGet —— 只认 `key = "value"` 这一种顶层形状，别的形状读不到就返回空。
func tomlAgentGet(text, key string) string {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") || !strings.HasPrefix(t, key) {
			continue
		}
		rest := strings.TrimSpace(t[len(key):])
		if strings.HasPrefix(rest, "=") {
			return strings.Trim(strings.TrimSpace(rest[1:]), `"'`)
		}
	}
	return ""
}

// yamlChildAgentGet —— 读 YAML 里 `parent:` 块下一层的 `child:` 标量（只处理一层缩进）。
// omp 的 `modelRoles:\n  default: xxx` 就是这种形状。
func yamlChildAgentGet(text, parent, child string) string {
	inBlock := false
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		t := strings.TrimRight(line, " \t\r")
		trimmed := strings.TrimSpace(t)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "-") {
			continue
		}
		indented := strings.HasPrefix(t, " ") || strings.HasPrefix(t, "\t")
		if !indented {
			inBlock = trimmed == parent+":"
			continue
		}
		if !inBlock || !strings.HasPrefix(trimmed, child) {
			continue
		}
		rest := strings.TrimSpace(trimmed[len(child):])
		if strings.HasPrefix(rest, ":") {
			return strings.Trim(strings.TrimSpace(rest[1:]), `"'`)
		}
	}
	return ""
}
