package main

// 各 Agent 的对话统一视图。移植自 agent-manager/src/conversations.rs 与 transcripts.rs。
//
// 每个 Agent 的会话存储格式都不一样：
//   - Pi       ~/.pi/agent/sessions/--<cwd>--/*.jsonl   Pi 自己的 JSONL
//   - Claude   ~/.claude/projects/<slug>/*.jsonl        Claude Code JSONL
//   - Codex    ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl
//   - OpenCode ~/.local/share/opencode/opencode.db      SQLite(session_v2 + session_message)
//   - DSH      ~/.dsh/storages/session_projcache/sessions/*.json   只读索引
//   - Argent   ~/.argent/sessions/*.jsonl               header + message 行
//   - ArgentGo ~/.argentgo/sessions/*.jsonl             header/user/usage 行 + .idx 边车
//   - ZCode    ~/.zcode/cli/db/db.sqlite                session 表，只读
//   - Kimi CLI ~/.kimi-code/sessions/<ws>/<id>/state.json
//   - omp      ~/.omp/agent/sessions/--<cwd>--/*.jsonl  title/session/model_change/message
//
// 解析失败的行一律跳过，绝不 panic —— GUI 程序不能因为一条坏记录崩掉。

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动，注册名 "sqlite"
)

const (
	convTitleMax = 180
	convListMax  = 500
)

// ---------------------------------------------------------------- 摘要与缓存

// convSummary —— 一份会话的累计统计（对应 Rust 的 Summary / Meta）。
type convSummary struct {
	id           string
	title        string
	cwd          string
	model        string
	messages     int
	activity     float64
	created      float64
	name         string // Pi 专用：session_info 的名字
	firstMessage string // Pi 专用：首条用户消息
}

type convJSONLCacheEntry struct {
	size    int64
	summary convSummary
}

var (
	convJSONLCacheMu sync.Mutex
	convJSONLCache   = map[string]convJSONLCacheEntry{}
)

func convForgetJSONL(path string) {
	convJSONLCacheMu.Lock()
	delete(convJSONLCache, normPath(path))
	convJSONLCacheMu.Unlock()
}

// convScanJSONL —— 扫一份只追加的 JSONL。文件没变（size 相同）时零 I/O。
func convScanJSONL(file string, absorb func(*convSummary, map[string]any)) convSummary {
	st, err := os.Stat(file)
	if err != nil || st.IsDir() {
		return convSummary{}
	}
	key := normPath(file)

	convJSONLCacheMu.Lock()
	if e, ok := convJSONLCache[key]; ok && e.size == st.Size() {
		convJSONLCacheMu.Unlock()
		return e.summary
	}
	convJSONLCacheMu.Unlock()

	data, err := os.ReadFile(file)
	if err != nil {
		return convSummary{}
	}
	var s convSummary
	for _, raw := range bytes.Split(data, []byte{'\n'}) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		var rec map[string]any
		if json.Unmarshal(line, &rec) != nil || rec == nil {
			continue
		}
		absorb(&s, rec)
	}

	convJSONLCacheMu.Lock()
	if len(convJSONLCache) >= 4096 {
		convJSONLCache = map[string]convJSONLCacheEntry{}
	}
	convJSONLCache[key] = convJSONLCacheEntry{size: st.Size(), summary: s}
	convJSONLCacheMu.Unlock()
	return s
}

func convTouch(s *convSummary, secs float64) {
	if secs <= 0 {
		return
	}
	if s.activity < secs {
		s.activity = secs
	}
	if s.created <= 0 || secs < s.created {
		s.created = secs
	}
}

// ---------------------------------------------------------------- 小工具

func convAsMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func convAsStr(v any) string {
	s, _ := v.(string)
	return s
}

func convAsFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	}
	return 0
}

func convAsInt(v any) int { return int(convAsFloat(v)) }

func convAsBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func convAsArr(v any) []any {
	a, _ := v.([]any)
	return a
}

func convParseMap(s string) map[string]any {
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	return m
}

// convPtr —— 按 /a/b/c 取嵌套字段。
func convPtr(doc map[string]any, path string) any {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	var cur any = doc
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[p]
		if !ok {
			return nil
		}
	}
	return cur
}

// convTidyN —— 折叠空白并截断（rune 边界），到上限补 '…'。
func convTidyN(text string, max int) string {
	// 不按 max 预分配：调用方可能传 MaxInt（convCollapse），max+1 会溢出成负数。
	// 用 len(text) 作为上限；rune 数不会超过字节数。
	capHint := len(text) + 1
	if max > 0 && max < capHint-1 {
		capHint = max + 1
	}
	out := make([]rune, 0, capHint)
	space := false
	for _, ch := range text {
		if unicode.IsSpace(ch) {
			if !space {
				out = append(out, ' ')
				space = true
			}
		} else {
			out = append(out, ch)
			space = false
			if len(out) >= max {
				out = append(out, '…')
				break
			}
		}
	}
	return strings.TrimSpace(string(out))
}

func convTidy(text string) string     { return convTidyN(text, convTitleMax) }
func convCollapse(text string) string { return convTidyN(text, int(^uint(0)>>1)) }

// convIso —— ISO 时间 → Unix 秒。只认 YYYY-MM-DDTHH:MM:SS(.sss)?(Z|±HH:MM)。
func convIso(t string) float64 {
	if len(t) < 19 {
		return 0
	}
	num := func(s string) (int64, bool) {
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil
	}
	y, ok1 := num(t[0:4])
	mo, ok2 := num(t[5:7])
	d, ok3 := num(t[8:10])
	h, ok4 := num(t[11:13])
	mi, ok5 := num(t[14:16])
	se, ok6 := num(t[17:19])
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) {
		return 0
	}
	days := convDaysFromCivil(y, int(mo), int(d))
	secs := days*86400 + h*3600 + mi*60 + se
	rest := t[19:]
	// 跳过小数秒（如 .1951407Z），否则会被下面误当成 ±HH:MM 时区偏移。
	if len(rest) > 0 && rest[0] == '.' {
		i := 1
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		rest = rest[i:]
	}
	if !strings.HasPrefix(rest, "Z") && len(rest) >= 6 {
		sign := int64(1)
		if strings.HasPrefix(rest, "-") {
			sign = -1
		}
		oh, e1 := num(rest[1:3])
		om, e2 := num(rest[4:6])
		if e1 && e2 {
			secs -= sign * (oh*3600 + om*60)
		}
	}
	return float64(secs)
}

// Howard Hinnant 的 days_from_civil。
func convDaysFromCivil(y int64, m, d int) int64 {
	if m <= 2 {
		y--
	}
	era := y / 400
	if y < 0 {
		era = (y - 399) / 400
	}
	yoe := y - era*400
	mp := int64(m)
	if m > 2 {
		mp = int64(m - 3)
	} else {
		mp = int64(m + 9)
	}
	doy := (153*mp+2)/5 + int64(d) - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// convShortID —— 按字符截前 8 个，避免切在 UTF-8 中间。
func convShortID(id string) string {
	r := []rune(id)
	if len(r) > 8 {
		r = r[:8]
	}
	return string(r)
}

func convFileStem(p string) string {
	b := filepath.Base(p)
	return strings.TrimSuffix(b, filepath.Ext(b))
}

func convMtimeSecs(info os.FileInfo) float64 {
	return float64(info.ModTime().UnixNano()) / 1e9
}

// convIsMetaText —— Claude / Codex 的注入消息不能拿来做标题。
func convIsMetaText(text string) bool {
	t := strings.ToLower(strings.TrimLeftFunc(text, unicode.IsSpace))
	prefixes := []string{
		"<environment_context>", "<skills_instructions>", "<user_instructions>",
		"<local-command-caveat>", "<command-name>", "<command-message>",
		"<system-reminder>", "caveat:", "[request interrupted", "## skills",
		"# agents.md", "<turn_aborted>",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// convContentText —— 从 message.content 抽文本（Claude text / Codex input_text|output_text）。
func convContentText(message map[string]any) string {
	content, ok := message["content"]
	if !ok {
		return ""
	}
	if s, ok := content.(string); ok {
		return convTidy(s)
	}
	blocks, ok := content.([]any)
	if !ok {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		bm := convAsMap(b)
		kind := convAsStr(bm["type"])
		if kind != "text" && kind != "input_text" && kind != "output_text" {
			continue
		}
		parts = append(parts, convAsStr(bm["text"]))
	}
	return convTidy(strings.Join(parts, " "))
}

// Pi 的 text_of：只收 content 数组里 type=="text" 的块，最后折叠空白（不截断）。
func convPiTextOf(message map[string]any) string {
	var sb strings.Builder
	switch c := message["content"].(type) {
	case string:
		sb.WriteString(c)
	case []any:
		for _, b := range c {
			bm := convAsMap(b)
			if convAsStr(bm["type"]) == "text" {
				sb.WriteString(convAsStr(bm["text"]))
				sb.WriteByte(' ')
			}
		}
	}
	return convCollapse(sb.String())
}

// ---------------------------------------------------------------- 对外入口

// scanConversations —— 扫描全部 10 个 agent 的会话，按 Modified 降序。
func scanConversations() []Session {
	all := make([]Session, 0, 256)
	scanners := []func() []Session{
		scanPi, scanClaude, scanCodex, scanOpenCode,
		scanDsh, scanArgent, scanArgentgo, scanZcode, scanKimi, scanOmp,
	}
	for _, fn := range scanners {
		all = append(all, fn()...)
	}
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].Modified > all[j].Modified
	})
	return all
}

// convLabel —— agent id → 展示名，对齐 Rust Agent::label。
func convLabel(agentID string) string {
	switch agentID {
	case "pi":
		return "Pi"
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "opencode":
		return "OpenCode"
	case "dsh":
		return "DSH"
	case "argent":
		return "Argent"
	case "argentgo":
		return "ArgentGo"
	case "zcode":
		return "ZCode"
	case "kimicli":
		return "Kimi CLI"
	case "omp":
		return "omp"
	}
	return ""
}

// ---------------------------------------------------------------- Pi

func convHeaderOf(file string) map[string]any {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)
	line, err := br.ReadString('\n')
	if err != nil && len(line) == 0 {
		return nil
	}
	m := convParseMap(strings.TrimSpace(line))
	if convAsStr(m["type"]) != "session" {
		return nil
	}
	return m
}

// convAbsorbPi —— Pi 转录：session_info / model_change / message。
func convAbsorbPi(s *convSummary, rec map[string]any) {
	switch convAsStr(rec["type"]) {
	case "session_info":
		// 最后一条说了算（空串 = 清掉名字）。
		s.name = strings.TrimSpace(convAsStr(rec["name"]))
	case "model_change":
		m := convAsStr(rec["modelId"])
		if m == "" {
			m = convAsStr(rec["model"])
		}
		if m != "" {
			s.model = m
		}
	case "message":
		s.messages++
		m := convAsMap(rec["message"])
		if mo := convAsStr(m["model"]); mo != "" {
			s.model = mo
		}
		var at float64
		if ts, ok := m["timestamp"].(float64); ok && !math.IsNaN(ts) && !math.IsInf(ts, 0) {
			at = ts / 1000.0
		} else {
			at = convIso(convAsStr(rec["timestamp"]))
		}
		if at > s.activity {
			s.activity = at
		}
		if s.firstMessage == "" && convAsStr(m["role"]) == "user" {
			if t := convPiTextOf(m); t != "" {
				s.firstMessage = t
			}
		}
	}
}

type convPiDesc struct {
	path, id, cwd, created, title, model string
	messageCount                         int
	modified                             float64
	size                                 int64
}

// convDescribePi —— 头行 + 摘要 → 一行展示数据（对应 transcripts::describe）。
func convDescribePi(file string) *convPiDesc {
	st, err := os.Stat(file)
	if err != nil || st.IsDir() {
		return nil
	}
	header := convHeaderOf(file)
	if header == nil {
		return nil
	}
	meta := convScanJSONL(file, convAbsorbPi)

	cwd := convAsStr(header["cwd"])
	created := convAsStr(header["timestamp"])
	id := convAsStr(header["id"])
	if id == "" {
		stem := convFileStem(file)
		if i := strings.LastIndex(stem, "_"); i >= 0 {
			id = stem[i+1:]
		} else {
			id = stem
		}
	}

	title := meta.name
	if title == "" {
		title = meta.firstMessage
	}
	if title == "" {
		title = "(没有消息)"
	}

	modified := meta.activity
	if modified <= 0 {
		modified = convIso(created)
	}
	if modified <= 0 {
		modified = convMtimeSecs(st)
	}

	return &convPiDesc{
		path: file, id: id, cwd: cwd, created: created,
		title: title, model: meta.model,
		messageCount: meta.messages, modified: modified, size: st.Size(),
	}
}

// scanPi —— 扫 sessionsRoot 下（含根层平铺）的 Pi 转录，最多 500 条。
func scanPi() []Session {
	root := sessionsRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	files := make([]string, 0, 64)
	for _, e := range entries {
		p := filepath.Join(root, e.Name())
		if e.IsDir() {
			sub, err := os.ReadDir(p)
			if err != nil {
				continue
			}
			for _, se := range sub {
				if !se.IsDir() && strings.HasSuffix(strings.ToLower(se.Name()), ".jsonl") {
					files = append(files, filepath.Join(p, se.Name()))
				}
			}
		} else if strings.HasSuffix(strings.ToLower(e.Name()), ".jsonl") {
			files = append(files, p)
		}
	}

	seen := map[string]bool{}
	out := make([]Session, 0, len(files))
	for _, f := range files {
		k := normPath(f)
		if seen[k] {
			continue
		}
		seen[k] = true
		d := convDescribePi(f)
		if d == nil {
			continue
		}
		s := Session{
			Agent: "pi", ID: d.id, Title: d.title, Cwd: d.cwd, Model: d.model,
			Messages: d.messageCount, Modified: d.modified, Size: d.size, Path: d.path,
		}
		if s.Title == "" {
			if s.ID == "" {
				s.Title = "Pi 会话"
			} else {
				s.Title = "Pi · " + convShortID(s.ID)
			}
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Modified > out[j].Modified })
	if len(out) > convListMax {
		out = out[:convListMax]
	}
	return out
}

// ---------------------------------------------------------------- Claude

func convAbsorbClaude(s *convSummary, rec map[string]any) {
	if convAsBool(rec["isSidechain"]) {
		return
	}
	if ts := convAsStr(rec["timestamp"]); ts != "" {
		convTouch(s, convIso(ts))
	}
	if s.cwd == "" {
		s.cwd = convAsStr(rec["cwd"])
	}
	if s.id == "" {
		s.id = convAsStr(rec["sessionId"])
	}
	switch convAsStr(rec["type"]) {
	case "user":
		if m := convAsMap(rec["message"]); m != nil {
			s.messages++
			if s.title == "" {
				t := convContentText(m)
				if t != "" && !convIsMetaText(t) {
					s.title = t
				}
			}
		}
	case "assistant":
		if m := convAsMap(rec["message"]); m != nil {
			s.messages++
			if mo := convAsStr(m["model"]); mo != "" {
				s.model = mo
			}
		}
	}
}

func scanClaude() []Session {
	root := claudeProjectsDir()
	projects, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]Session, 0, 32)
	for _, project := range projects {
		dir := filepath.Join(root, project.Name())
		if !project.IsDir() {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			file := filepath.Join(dir, e.Name())
			if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".jsonl") {
				continue
			}
			sum := convScanJSONL(file, convAbsorbClaude)
			if sum.messages == 0 && sum.activity <= 0 {
				continue
			}
			st, err := os.Stat(file)
			if err != nil {
				continue
			}
			id := sum.id
			if id == "" {
				id = convFileStem(file)
			}
			title := sum.title
			if title == "" {
				title = "Claude · " + convShortID(id)
			}
			out = append(out, Session{
				Agent: "claude", ID: id, Title: title, Cwd: sum.cwd, Model: sum.model,
				Messages: sum.messages, Modified: sum.activity, Size: st.Size(), Path: file,
			})
		}
	}
	return out
}

// ---------------------------------------------------------------- Codex

// convCodexIDFromFile —— rollout-...-<uuid>.jsonl → <uuid>。
func convCodexIDFromFile(file string) string {
	stem := convFileStem(file)
	rest := strings.TrimPrefix(stem, "rollout-")
	if len(rest) < 36 {
		return ""
	}
	cand := rest[len(rest)-36:]
	for i, c := range cand {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return ""
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return ""
			}
		}
	}
	return cand
}

func convAbsorbCodex(s *convSummary, rec map[string]any) {
	if ts := convAsStr(rec["timestamp"]); ts != "" {
		convTouch(s, convIso(ts))
	}
	kind := convAsStr(rec["type"])
	p := convAsMap(rec["payload"])
	switch kind {
	case "session_meta":
		if s.id == "" {
			s.id = convAsStr(p["id"])
			if s.id == "" {
				s.id = convAsStr(p["session_id"])
			}
		}
		if s.cwd == "" {
			s.cwd = convAsStr(p["cwd"])
		}
	case "turn_context":
		if m := convAsStr(p["model"]); m != "" {
			s.model = m
		}
	case "event_msg":
		if convAsStr(p["type"]) == "thread_settings_applied" {
			if ts := convAsMap(p["thread_settings"]); ts != nil {
				if m := convAsStr(ts["model"]); m != "" {
					s.model = m
				}
			}
		}
	case "response_item":
		if convAsStr(p["type"]) != "message" {
			return
		}
		switch convAsStr(p["role"]) {
		case "user":
			s.messages++
			if s.title == "" {
				t := convContentText(p)
				if t != "" && !convIsMetaText(t) {
					s.title = t
				}
			}
		case "assistant":
			s.messages++
		}
	}
}

// convDirsJSONL —— 递归收集最多 maxDepth 层内的 .jsonl（Codex 按日期分目录）。
func convDirsJSONL(root string, maxDepth int) []string {
	out := make([]string, 0, 64)
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxDepth {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if e.IsDir() {
				walk(p, depth+1)
			} else if strings.EqualFold(filepath.Ext(e.Name()), ".jsonl") {
				out = append(out, p)
			}
		}
	}
	walk(root, 0)
	return out
}

func scanCodex() []Session {
	files := convDirsJSONL(codexSessionsDir(), 5)
	out := make([]Session, 0, len(files))
	for _, file := range files {
		sum := convScanJSONL(file, convAbsorbCodex)
		if sum.messages == 0 && sum.activity <= 0 {
			continue
		}
		id := convCodexIDFromFile(file)
		if id == "" {
			id = sum.id
		}
		st, err := os.Stat(file)
		if err != nil {
			continue
		}
		title := sum.title
		if title == "" {
			if id == "" {
				title = "Codex 会话"
			} else {
				title = "Codex · " + convShortID(id)
			}
		}
		out = append(out, Session{
			Agent: "codex", ID: id, Title: title, Cwd: sum.cwd, Model: sum.model,
			Messages: sum.messages, Modified: sum.activity, Size: st.Size(), Path: file,
		})
	}
	return out
}

// ---------------------------------------------------------------- SQLite 公共

// convOpenSQLiteRO —— 只读打开 SQLite；打不开就返回 error（调用方静默跳过）。
func convOpenSQLiteRO(path string) (*sql.DB, error) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil, fmt.Errorf("找不到数据库：%s", path)
	}
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func convDBText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	return ""
}

func convDBInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	case []byte:
		n, _ := strconv.ParseInt(string(x), 10, 64)
		return n
	}
	return 0
}

// ---------------------------------------------------------------- OpenCode

func convOpencodeIDValid(id string) bool {
	if !strings.HasPrefix(id, "ses_") {
		return false
	}
	for _, c := range id {
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func convOpencodeFirstUser(data string) string {
	v := convParseMap(data)
	if v == nil {
		return ""
	}
	if t := convAsStr(v["text"]); t != "" {
		return convTidy(t)
	}
	if md := convAsMap(v["metadata"]); md != nil {
		if t := convAsStr(md["displayText"]); t != "" {
			return convTidy(t)
		}
	}
	return ""
}

func scanOpenCode() []Session {
	db, err := convOpenSQLiteRO(opencodeDBPath())
	if err != nil {
		return nil
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT s.id, s.title, s.directory, s.model, s.time_updated,
		       (SELECT COUNT(*) FROM session_message m
		        WHERE m.session_id = s.id AND m.type IN ('user','assistant')) AS n,
		       (SELECT m.data FROM session_message m
		        WHERE m.session_id = s.id AND m.type = 'user'
		        ORDER BY m.seq LIMIT 1) AS first_user,
		       (SELECT COALESCE(SUM(LENGTH(m.data)),0) FROM session_message m
		        WHERE m.session_id = s.id) AS bytes
		FROM session_v2 s WHERE s.parent_id IS NULL
		ORDER BY s.time_updated DESC LIMIT 200`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make([]Session, 0, 128)
	for rows.Next() {
		var c0, c1, c2, c3, c4, c5, c6, c7 any
		if rows.Scan(&c0, &c1, &c2, &c3, &c4, &c5, &c6, &c7) != nil {
			continue
		}
		id := convDBText(c0)
		if id == "" {
			continue
		}
		titleRaw := convDBText(c1)
		title := ""
		if strings.TrimSpace(titleRaw) == "" {
			title = convOpencodeFirstUser(convDBText(c6))
			if title == "" {
				title = "OpenCode · " + convShortID(id)
			}
		} else {
			title = convTidy(titleRaw)
		}
		model := ""
		if m := convParseMap(convDBText(c3)); m != nil {
			model = convAsStr(m["id"])
		}
		n := convDBInt(c5)
		if n < 0 {
			n = 0
		}
		updated := convDBInt(c4)
		if updated < 0 {
			updated = 0
		}
		out = append(out, Session{
			Agent: "opencode", ID: id, Title: title, Cwd: convDBText(c2), Model: model,
			Messages: int(n), Modified: float64(updated) / 1000.0, Path: "",
			Size: convDBInt(c7),
		})
	}
	return out
}

// ---------------------------------------------------------------- DSH（只读索引）

// convDshVal —— rows[key].val。
func convDshVal(rows map[string]any, key string) any {
	m := convAsMap(rows[key])
	if m == nil {
		return nil
	}
	return m["val"]
}

func convDshTitle(rows map[string]any) string {
	if t := strings.TrimSpace(convAsStr(convDshVal(rows, "title"))); t != "" {
		return convTidy(t)
	}
	outline := convAsMap(convDshVal(rows, "turnOutline"))
	for _, turn := range convAsArr(outline["turns"]) {
		tm := convAsMap(turn)
		p := strings.TrimSpace(convAsStr(tm["prompt"]))
		if p != "" {
			return convTidy(p)
		}
	}
	return ""
}

func convDshModel(rows map[string]any) string {
	last := convAsMap(convAsMap(convDshVal(rows, "modelSelection"))["lastUsed"])
	provider := strings.TrimSpace(convAsStr(last["provider"]))
	model := strings.TrimSpace(convAsStr(last["model"]))
	switch {
	case provider == "" && model == "":
		return ""
	case provider == "":
		return model
	case model == "":
		return provider
	default:
		return provider + "/" + model
	}
}

func scanDsh() []Session {
	root := dshSessionCacheDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]Session, 0, len(entries))
	for _, e := range entries {
		file := filepath.Join(root, e.Name())
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".json") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		doc := convParseMap(string(data))
		if doc == nil {
			continue
		}
		rows := convAsMap(convPtr(doc, "/record/rows"))
		if rows == nil {
			continue
		}
		// subagent 的 projcache 不是顶层会话，跳过。
		if strings.TrimSpace(convAsStr(convPtr(doc, "/record/rows/subagent/val/identity/mode"))) != "" {
			continue
		}
		// 空白会话 DSH 自己也不展示。
		meta := convAsMap(convDshVal(rows, "sessionListMetadata"))
		if convAsBool(meta["blank"]) {
			continue
		}
		st, err := os.Stat(file)
		if err != nil {
			continue
		}
		id := convFileStem(file)
		if id == "" {
			continue
		}
		title := convDshTitle(rows)
		if title == "" {
			title = "DSH · " + convShortID(id)
		}
		stats := convAsMap(convDshVal(rows, "sessionStats"))
		last := convAsFloat(meta["lastPromptAt"])
		created := convAsFloat(convPtr(doc, "/record/identity/createdAt"))
		modified := convMtimeSecs(st)
		if created > 0 {
			modified = created / 1000.0
		}
		if last > 0 {
			modified = last / 1000.0
		}
		out = append(out, Session{
			Agent: "dsh", ID: id, Title: title,
			Cwd:   convAsStr(convPtr(doc, "/record/identity/cwd")),
			Model: convDshModel(rows), Messages: convAsInt(stats["turns"]),
			Modified: modified, Size: st.Size(), Path: file,
		})
	}
	return out
}

// ---------------------------------------------------------------- Argent

func scanArgent() []Session {
	root := filepath.Join(argentHome(), "sessions")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]Session, 0, len(entries))
	for _, e := range entries {
		file := filepath.Join(root, e.Name())
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		lines := bytes.Split(data, []byte{'\n'})
		if len(lines) == 0 {
			continue
		}
		header := convParseMap(strings.TrimSpace(string(lines[0])))
		if convAsStr(header["kind"]) != "header" {
			continue
		}
		id := convFileStem(file)
		if id == "" {
			continue
		}
		hdata := convAsMap(header["data"])
		title := strings.TrimSpace(convAsStr(hdata["title"]))
		if title == "" {
			title = "Argent · " + convShortID(id)
		} else {
			title = convTidy(title)
		}
		modified := convAsFloat(header["created_at"]) / 1000.0
		users := 0
		for _, raw := range lines[1:] {
			rec := convParseMap(strings.TrimSpace(string(raw)))
			if convAsStr(rec["kind"]) != "message" {
				continue
			}
			if convAsStr(convAsMap(rec["message"])["role"]) == "user" {
				users++
			}
			if ms := convAsFloat(rec["created_at"]); ms > 0 {
				modified = ms / 1000.0
			}
		}
		// 与 Rust 一致：不足 3 轮的会话不展示（Rust 还会排队移入回收站，这里只跳过）。
		if users < 3 {
			continue
		}
		st, err := os.Stat(file)
		if err != nil {
			continue
		}
		if modified <= 0 {
			modified = convMtimeSecs(st)
		}
		out = append(out, Session{
			Agent: "argent", ID: id, Title: title, Cwd: convAsStr(hdata["cwd"]),
			Messages: users, Modified: modified, Size: st.Size(), Path: file,
		})
	}
	return out
}

// ---------------------------------------------------------------- ArgentGo

// convArgentgoIdx —— 读 <session>.jsonl.idx 边车里的 meta（title / updated / turns）。
// 边车只是加速用的索引，读不到就回退读 jsonl 本体，绝不影响展示。
func convArgentgoIdx(file string) map[string]any {
	data, err := os.ReadFile(file + ".idx")
	if err != nil {
		return nil
	}
	doc := convParseMap(string(data))
	if doc == nil {
		return nil
	}
	return convAsMap(doc["meta"])
}

// scanArgentgo —— 扫 ~/.argentgo/sessions/*.jsonl。
// 格式：每行 {"id","parent","ts","kind","data"}；kind 有 header / user / usage / turn / stats。
// 标题优先取 .idx 的 meta.title，其次 header.data.title；时间取 .idx 的 meta.updated
// 或最后一条记录的 ts；消息数取 user 行数（与界面其它 agent 的口径一致）。
func scanArgentgo() []Session {
	root := filepath.Join(argentgoHome(), "sessions")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]Session, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".jsonl") {
			continue
		}
		file := filepath.Join(root, e.Name())
		id := convFileStem(file)
		if id == "" {
			continue
		}
		st, err := os.Stat(file)
		if err != nil || st.IsDir() {
			continue
		}

		title, model := "", ""
		modified := 0.0
		turns := 0
		if meta := convArgentgoIdx(file); meta != nil {
			title = strings.TrimSpace(convAsStr(meta["title"]))
			turns = convAsInt(meta["turns"])
			if u := convAsStr(meta["updated"]); u != "" {
				modified = convIso(u)
			}
		}

		users := 0
		if data, rerr := os.ReadFile(file); rerr == nil {
			for i, raw := range bytes.Split(data, []byte{'\n'}) {
				rec := convParseMap(strings.TrimSpace(string(raw)))
				if rec == nil {
					continue
				}
				if ts := convAsStr(rec["ts"]); ts != "" {
					if sec := convIso(ts); sec > modified {
						modified = sec
					}
				}
				if i == 0 && convAsStr(rec["kind"]) == "header" {
					if title == "" {
						title = strings.TrimSpace(convAsStr(convAsMap(rec["data"])["title"]))
					}
					continue
				}
				switch convAsStr(rec["kind"]) {
				case "user":
					users++
				case "usage":
					if m := convAsStr(convAsMap(rec["data"])["model"]); m != "" {
						model = m
					}
				}
			}
		}

		msgs := users
		if msgs == 0 {
			msgs = turns
		}
		if title == "" {
			title = "ArgentGo · " + convShortID(id)
		} else {
			title = convTidy(title)
		}
		if modified <= 0 {
			modified = convMtimeSecs(st)
		}
		out = append(out, Session{
			Agent: "argentgo", ID: id, Title: title,
			Model: model, Messages: msgs, Modified: modified, Size: st.Size(), Path: file,
		})
	}
	return out
}

// ---------------------------------------------------------------- ZCode（SQLite 只读）

func scanZcode() []Session {
	dbPath := filepath.Join(homeDir(), ".zcode", "cli", "db", "db.sqlite")
	db, err := convOpenSQLiteRO(dbPath)
	if err != nil {
		return nil
	}
	defer db.Close()

	rows, err := db.Query(`
		select s.id, s.directory, s.title, s.time_created, s.time_updated,
		       (select count(*) from message m where m.session_id = s.id)
		from session s where s.time_deleted is null
		order by s.time_updated desc limit 300`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make([]Session, 0, 128)
	for rows.Next() {
		var id, dir, title, created, updated, n any
		if rows.Scan(&id, &dir, &title, &created, &updated, &n) != nil {
			continue
		}
		sid := convDBText(id)
		t := strings.TrimSpace(convDBText(title))
		if t == "" {
			t = "ZCode · " + convShortID(sid)
		} else {
			t = convTidy(t)
		}
		cnt := convDBInt(n)
		if cnt < 0 {
			cnt = 0
		}
		ts := convDBInt(updated)
		if tc := convDBInt(created); tc > ts {
			ts = tc
		}
		if ts < 0 {
			ts = 0
		}
		out = append(out, Session{
			Agent: "zcode", ID: sid, Title: t, Cwd: convDBText(dir),
			Messages: int(cnt), Modified: float64(ts) / 1000.0, Path: sid,
		})
	}
	return out
}

// ---------------------------------------------------------------- Kimi CLI

func scanKimi() []Session {
	root := filepath.Join(kimiHome(), "sessions")
	workspaces, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]Session, 0, 64)
	for _, ws := range workspaces {
		wsPath := filepath.Join(root, ws.Name())
		if !ws.IsDir() {
			continue
		}
		dirs, err := os.ReadDir(wsPath)
		if err != nil {
			continue
		}
		for _, d := range dirs {
			dirPath := filepath.Join(wsPath, d.Name())
			if !d.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dirPath, "state.json"))
			if err != nil {
				continue
			}
			state := convParseMap(string(data))
			if state == nil {
				continue
			}
			id := d.Name()
			title := strings.TrimSpace(convAsStr(state["title"]))
			if title == "" {
				title = "Kimi · " + convShortID(id)
			} else {
				title = convTidy(title)
			}
			msgs := 0
			if wire, err := os.ReadFile(filepath.Join(dirPath, "agents", "main", "wire.jsonl")); err == nil {
				for _, line := range bytes.Split(wire, []byte{'\n'}) {
					if bytes.Contains(line, []byte("\"role\":\"user\"")) {
						msgs++
					}
				}
			}
			st, err := os.Stat(dirPath)
			if err != nil {
				continue
			}
			out = append(out, Session{
				Agent: "kimicli", ID: id, Title: title, Cwd: ws.Name(),
				Messages: msgs, Modified: convMtimeSecs(st), Size: st.Size(), Path: dirPath,
			})
		}
	}
	return out
}

// ---------------------------------------------------------------- omp

func convAbsorbOmp(s *convSummary, rec map[string]any) {
	switch convAsStr(rec["type"]) {
	case "session":
		if s.id == "" {
			s.id = convAsStr(rec["id"])
		}
		if s.cwd == "" {
			s.cwd = convAsStr(rec["cwd"])
		}
	case "title", "title_change":
		if t := convAsStr(rec["title"]); strings.TrimSpace(t) != "" {
			s.title = convTidy(t)
		}
		if ts := convAsStr(rec["updatedAt"]); ts != "" {
			if sec := convIso(ts); sec > s.activity {
				s.activity = sec
			}
		}
	case "model_change":
		s.model = convAsStr(rec["model"])
	case "message":
		if convAsStr(convAsMap(rec["message"])["role"]) == "user" {
			s.messages++
		}
		if ts := convAsStr(rec["timestamp"]); ts != "" {
			if sec := convIso(ts); sec > s.activity {
				s.activity = sec
			}
		}
	}
}

func scanOmp() []Session {
	root := filepath.Join(ompHome(), "agent", "sessions")
	workspaces, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]Session, 0, 64)
	for _, ws := range workspaces {
		wsPath := filepath.Join(root, ws.Name())
		if !ws.IsDir() {
			continue
		}
		entries, err := os.ReadDir(wsPath)
		if err != nil {
			continue
		}
		for _, e := range entries {
			file := filepath.Join(wsPath, e.Name())
			// 同名的 *.jsonl/ 目录（里面是 changes.jsonl）不算会话文件。
			if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".jsonl") {
				continue
			}
			sum := convScanJSONL(file, convAbsorbOmp)
			if sum.messages == 0 {
				continue
			}
			id := sum.id
			if id == "" {
				id = convFileStem(file)
			}
			if id == "" {
				continue
			}
			title := sum.title
			if title == "" {
				title = "omp · " + convShortID(id)
			}
			st, err := os.Stat(file)
			if err != nil {
				continue
			}
			modified := sum.activity
			if modified <= 0 {
				modified = convMtimeSecs(st)
			}
			out = append(out, Session{
				Agent: "omp", ID: id, Title: title, Cwd: sum.cwd, Model: sum.model,
				Messages: sum.messages, Modified: modified, Size: st.Size(), Path: file,
			})
		}
	}
	return out
}

// ---------------------------------------------------------------- 打开 / 删除

// convQuoteCmdArg / convBuildCmdline —— 对齐 Rust launch::build_cmdline（批处理安全写法）。
func convQuoteCmdArg(value string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(value, "%", "%%"), "\"", "\\\"")
	if escaped != "" {
		safe := true
		for _, c := range escaped {
			ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				strings.ContainsRune("_.:\\/+@=,-[]~", c)
			if !ok {
				safe = false
				break
			}
		}
		if safe {
			return escaped
		}
	}
	return "\"" + escaped + "\""
}

func convBuildCmdline(parts []string) string {
	q := make([]string, len(parts))
	for i, p := range parts {
		q[i] = convQuoteCmdArg(p)
	}
	return strings.Join(q, " ")
}

func convNpmBin(name string) string {
	candidate := filepath.Join(homeDir(), "AppData", "Roaming", "npm", name+".cmd")
	if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
		return candidate
	}
	return name
}

func convClaudeBin() string {
	candidate := filepath.Join(homeDir(), ".local", "bin", "claude.exe")
	if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
		return candidate
	}
	return "claude"
}

func convPiBin() string {
	dir := filepath.Join(agentDir(), "bin")
	for _, name := range []string{"pi.cmd", "pi.ps1"} {
		candidate := filepath.Join(dir, name)
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	return "pi"
}

func convArgentBin() string {
	if v := strings.TrimSpace(os.Getenv("ARGENT_BIN")); v != "" {
		return v
	}
	return "argent"
}

// convArgentgoBin —— ARGENTGO_BIN > ~/.local/bin/argentgo.exe > PATH 上的 argentgo。
func convArgentgoBin() string {
	if v := strings.TrimSpace(os.Getenv("ARGENTGO_BIN")); v != "" {
		return v
	}
	native := filepath.Join(homeDir(), ".local", "bin", "argentgo.exe")
	if st, err := os.Stat(native); err == nil && !st.IsDir() {
		return native
	}
	return "argentgo"
}

func convKimiExe() string {
	if v := strings.TrimSpace(os.Getenv("KIMI_BIN")); v != "" {
		return v
	}
	native := filepath.Join(kimiHome(), "bin", "kimi.exe")
	if st, err := os.Stat(native); err == nil && !st.IsDir() {
		return native
	}
	npm := filepath.Join(homeDir(), "AppData", "Roaming", "npm", "kimi.cmd")
	if st, err := os.Stat(npm); err == nil && !st.IsDir() {
		return npm
	}
	return "kimi"
}

func convOmpExe() string {
	if v := strings.TrimSpace(os.Getenv("OMP_BIN")); v != "" {
		return v
	}
	native := filepath.Join(homeDir(), ".bun", "bin", "omp.exe")
	if st, err := os.Stat(native); err == nil && !st.IsDir() {
		return native
	}
	return "omp"
}

func convZcodeExe() string {
	p := `C:\Program Files\ZCode\ZCode.exe`
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return "ZCode.exe"
}

// convValidSessionFile —— 路径必须落在 root 内且是 .jsonl/.json 文件。
func convValidSessionFile(root, path string) string {
	if path == "" {
		return ""
	}
	file := normPath(path)
	base := normPath(root)
	ext := strings.ToLower(filepath.Ext(file))
	if ext != ".jsonl" && ext != ".json" {
		return ""
	}
	if file == base || !strings.HasPrefix(file, base+`\`) {
		return ""
	}
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return ""
	}
	return filepath.Clean(path)
}

// convOpenCommand —— 生成「复制打开」的命令行文本；DSH 只能给协议 URI。
func convOpenCommand(s Session) string {
	switch s.Agent {
	case "pi":
		f := convValidSessionFile(sessionsRoot(), s.Path)
		if f == "" {
			return ""
		}
		return convBuildCmdline([]string{convPiBin(), "--session", f})
	case "claude":
		f := convValidSessionFile(claudeProjectsDir(), s.Path)
		if f == "" {
			return ""
		}
		return convBuildCmdline([]string{convClaudeBin(), "--resume", convFileStem(f)})
	case "codex":
		f := convValidSessionFile(codexSessionsDir(), s.Path)
		if f == "" {
			return ""
		}
		id := convCodexIDFromFile(f)
		if id == "" {
			return ""
		}
		return convBuildCmdline([]string{convNpmBin("codex"), "resume", id})
	case "opencode":
		if !convOpencodeIDValid(s.ID) {
			return ""
		}
		return convBuildCmdline([]string{convNpmBin("opencode"), "--session", s.ID})
	case "dsh":
		// dsh://open 只聚焦主窗口，没有按会话深链。
		return "dsh://open"
	case "argent":
		f := convValidSessionFile(filepath.Join(argentHome(), "sessions"), s.Path)
		if f == "" {
			return ""
		}
		return convBuildCmdline([]string{convArgentBin(), "-r", f})
	case "argentgo":
		if s.ID == "" {
			return ""
		}
		parts := []string{convArgentgoBin(), "--session", s.ID}
		if s.Cwd != "" {
			parts = append(parts, "-C", s.Cwd)
		}
		return convBuildCmdline(parts)
	case "zcode":
		return convBuildCmdline([]string{convZcodeExe()})
	case "kimicli":
		return convBuildCmdline([]string{convKimiExe(), "-S", s.ID})
	case "omp":
		return convBuildCmdline([]string{convOmpExe(), "-r", s.ID})
	}
	return ""
}

// convSendToRecycleBin —— PowerShell + Microsoft.VisualBasic 移到回收站，隐藏窗口。
func convSendToRecycleBin(path string, isDir bool) error {
	method := "DeleteFile"
	if isDir {
		method = "DeleteDirectory"
	}
	esc := strings.ReplaceAll(path, "'", "''")
	script := fmt.Sprintf(
		"Add-Type -AssemblyName Microsoft.VisualBasic; "+
			"[Microsoft.VisualBasic.FileIO.FileSystem]::%s('%s', "+
			"[Microsoft.VisualBasic.FileIO.UIOption]::OnlyErrorDialogs, "+
			"[Microsoft.VisualBasic.FileIO.RecycleOption]::SendToRecycleBin)",
		method, esc)
	cmd := exec.Command("powershell.exe",
		"-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("移入回收站失败：%v", err)
	}
	if _, err := os.Stat(path); err == nil {
		return errors.New("移入回收站失败：文件仍然存在")
	}
	convForgetJSONL(path)
	return nil
}

// convCanDelete —— 该会话能否从界面删除。DSH / ZCode 的会话只存在它们自己的数据里。
func convCanDelete(s Session) bool {
	return s.Agent != "dsh" && s.Agent != "zcode"
}

// convDelete —— 把会话移到回收站。跨目录 / 非会话文件 / 仅存于数据库的会话一律拒绝。
func convDelete(s Session) error {
	switch s.Agent {
	case "opencode":
		if !convOpencodeIDValid(s.ID) {
			return errors.New("会话 ID 无效，拒绝删除")
		}
		// 用 opencode 自带命令删除（同时清理数据库里的消息/part 等关联数据）
		c := exec.Command(convNpmBin("opencode"), "session", "delete", s.ID)
		if s.Cwd != "" {
			c.Dir = s.Cwd
		}
		c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		out, err := c.CombinedOutput()
		if err != nil {
			return fmt.Errorf("opencode 删除失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	case "dsh":
		return errors.New("DSH 会话只有索引缓存与数据库，不能按文件删除")
	case "zcode":
		return errors.New("ZCode 会话在它自己的数据库里，请在 ZCode 内删除")
	}

	var root string
	switch s.Agent {
	case "pi":
		root = sessionsRoot()
	case "claude":
		root = claudeProjectsDir()
	case "codex":
		root = codexSessionsDir()
	case "argent":
		root = filepath.Join(argentHome(), "sessions")
	case "argentgo":
		root = filepath.Join(argentgoHome(), "sessions")
	case "omp":
		root = filepath.Join(ompHome(), "agent", "sessions")
	case "kimicli":
		root = filepath.Join(kimiHome(), "sessions")
	default:
		return errors.New("未知 Agent，拒绝删除")
	}

	target := normPath(s.Path)
	base := normPath(root)
	if target == "" || base == "" {
		return errors.New("拒绝操作：路径无效")
	}
	if target == base || !strings.HasPrefix(target, base+`\`) {
		return errors.New("拒绝操作：路径不在该 Agent 的会话目录内")
	}
	info, err := os.Stat(s.Path)
	if err != nil {
		return fmt.Errorf("会话文件不存在：%s", s.Path)
	}
	if s.Agent == "kimicli" {
		// Kimi CLI 的一条会话是 state.json 所在的目录，不是单个 jsonl。
		if !info.IsDir() {
			return errors.New("拒绝操作：Kimi CLI 会话路径不是目录")
		}
	} else {
		if info.IsDir() {
			return errors.New("拒绝操作：会话路径不是文件")
		}
		ext := strings.ToLower(filepath.Ext(target))
		if ext != ".jsonl" && ext != ".json" {
			return errors.New("拒绝操作：不是 .jsonl/.json 会话文件")
		}
	}
	if err := convSendToRecycleBin(s.Path, info.IsDir()); err != nil {
		return err
	}
	// ArgentGo 的 .idx / .append.lock 边车跟着主文件一起进回收站，避免留下过期索引。
	if s.Agent == "argentgo" {
		for _, suffix := range []string{".idx", ".append.lock"} {
			side := s.Path + suffix
			if _, e := os.Stat(side); e == nil {
				_ = convSendToRecycleBin(side, false)
			}
		}
	}
	return nil
}
