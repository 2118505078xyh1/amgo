package main

// 「全球热门」三块榜单：OpenRouter 模型榜、opencode 每日模型榜、OpenRouter App 榜。
// 移植自 agent-manager/src/worldwide.rs 与 src/worldwide_opencode.rs。
//
// 三张卡各自独立成败：一张挂了不影响另外两张；挂了的那张若有旧缓存则回退旧值，
// 只有三张全部抓取失败且都没有旧缓存时，loadWorldwide 才返回 error。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	modelsURL   = "https://openrouter.ai/api/frontend/v1/rankings/models"
	appsURL     = "https://openrouter.ai/api/frontend/v1/rankings/apps"
	opencodeURL = "https://opencode.ai/stats"

	wwTopN = 5 // 每张卡取前几条（对齐 Rust TOP_N）
	wwDays = 1 // 最近 N 天（用户要的是最近一天）

	wwCacheTTL     = 24 * time.Hour   // 一天一次
	wwFetchTimeout = 20 * time.Second // 抓外网的超时

	// opencode 的 tokens 单位是十亿：页面把 38162 渲染成 38T。
	wwOpencodeScale int64 = 1_000_000_000

	// opencode 统计页会拒绝非浏览器 UA，统一用 Chrome。
	wwUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// ---------------------------------------------------------------- 缓存

// wwCacheItem —— 落盘的条目，用小写 key，形状对齐 Rust 的 {name,tokens,requests}。
type wwCacheItem struct {
	Name     string `json:"name"`
	Tokens   int64  `json:"tokens"`
	Requests int64  `json:"requests"`
}

// wwCacheEntry —— { "at": <ms>, "items": [...] }。
type wwCacheEntry struct {
	At    int64         `json:"at"`
	Items []wwCacheItem `json:"items"`
}

var (
	wwCacheMu sync.Mutex // 保护 wwCache
	wwCache   map[string]wwCacheEntry
	wwOnce    sync.Once // 进程内只从盘上加载一次（对齐 Rust 的 LazyLock）
)

// 缓存文件路径：<stateDir>/worldwide-cache.json。
func wwCacheFile() string {
	return filepath.Join(stateDir(), "worldwide-cache.json")
}

// 确保内存缓存已从磁盘加载一次。
func wwEnsureLoaded() {
	wwOnce.Do(func() {
		wwCache = wwLoadPersisted()
	})
}

// 只收形状正确的三个 key；坏的那条直接丢，不影响别的卡。
func wwLoadPersisted() map[string]wwCacheEntry {
	out := make(map[string]wwCacheEntry)
	data, err := os.ReadFile(wwCacheFile())
	if err != nil {
		return out
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil {
		return out
	}
	for _, key := range []string{"models", "opencode", "apps"} {
		val, ok := doc[key]
		if !ok {
			continue
		}
		var entry wwCacheEntry
		if json.Unmarshal(val, &entry) != nil {
			continue
		}
		if entry.Items == nil {
			entry.Items = []wwCacheItem{}
		}
		out[key] = entry
	}
	return out
}

// 把整份内存缓存原子写回磁盘（临时文件 + rename，不写半截）。
// 写失败不抛 —— 缓存只是优化。调用方须持有 wwCacheMu。
func wwPersistLocked() {
	doc, err := json.Marshal(wwCache)
	if err != nil {
		return
	}
	file := wwCacheFile()
	dir := filepath.Dir(file)
	if mkdirErr := os.MkdirAll(dir, 0o755); mkdirErr != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".ww-cache-*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	defer os.Remove(name) // rename 成功后这里已不存在，无害
	if _, err = tmp.Write(doc); err != nil {
		tmp.Close()
		return
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return
	}
	if err = tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(name, file) // Windows 上 Go 的 Rename 会替换已存在的目标
}

// ---------------------------------------------------------------- 网络

// 统一用标准库 net/http，带超时和浏览器 UA。client 可并发复用。
var wwClient = &http.Client{Timeout: wwFetchTimeout}

func wwFetchText(url string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("构造请求失败：%w", err)
	}
	req.Header.Set("User-Agent", wwUserAgent)
	resp, err := wwClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d %s", resp.StatusCode, url)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取响应失败：%w", err)
	}
	return string(body), nil
}

// ---------------------------------------------------------------- 通用小工具

// wwFlexInt —— OpenRouter 的 token 字段有时是数字、有时是字符串，两种都收。
type wwFlexInt int64

func (f *wwFlexInt) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" || s == `""` || s == "" {
		*f = 0
		return nil
	}
	s = strings.Trim(s, `"`)
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = wwFlexInt(v)
		return nil
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		*f = wwFlexInt(int64(v))
		return nil
	}
	*f = 0
	return nil
}

// wwDayOf —— "2026-10-09 00:00:00" → "2026-10-09"；认不出返回 ""。
func wwDayOf(value string) string {
	if len(value) < 10 {
		return ""
	}
	head := value[:10]
	if head[4] != '-' || head[7] != '-' {
		return ""
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
		if head[i] < '0' || head[i] > '9' {
			return ""
		}
	}
	return head
}

func wwDayMS(day string) int64 {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func wwDayKey(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02")
}

// ---------------------------------------------------------------- 模型榜

// 把 OpenRouter 的按天排行聚合成「最近 wwDays 天」的模型榜。
// 锚点是载荷里最新的一天（字符串比较），不是墙上时间 —— 上游常滞后一天。
func wwParseModels(text string) ([]RankItem, error) {
	var payload struct {
		Data []struct {
			Date                  string    `json:"date"`
			ModelPermaslug        string    `json:"model_permaslug"`
			TotalPromptTokens     wwFlexInt `json:"total_prompt_tokens"`
			TotalCompletionTokens wwFlexInt `json:"total_completion_tokens"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return nil, fmt.Errorf("OpenRouter 模型排行解析失败：%w", err)
	}
	if payload.Data == nil {
		return nil, errors.New("OpenRouter 模型排行载荷里没有 data 数组（接口变了？）")
	}

	latest := ""
	for _, row := range payload.Data {
		if day := wwDayOf(row.Date); day != "" && day > latest {
			latest = day
		}
	}
	if latest == "" {
		return nil, nil // 没有有效日期 → 空榜（不算失败）
	}
	cutoff := wwDayKey(wwDayMS(latest) - int64(wwDays-1)*86400_000)

	totals := make(map[string]int64)
	for _, row := range payload.Data {
		day := wwDayOf(row.Date)
		if day == "" || day < cutoff || day > latest {
			continue
		}
		slug := strings.TrimSpace(row.ModelPermaslug)
		if slug == "" {
			continue
		}
		totals[slug] += int64(row.TotalPromptTokens) + int64(row.TotalCompletionTokens)
	}

	ranked := make([]RankItem, 0, len(totals))
	for slug, tokens := range totals {
		ranked = append(ranked, RankItem{Name: slug, Tokens: tokens})
	}
	// tokens 降序，同分按名字升序（对齐 Rust 的排序键）。
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Tokens != ranked[j].Tokens {
			return ranked[i].Tokens > ranked[j].Tokens
		}
		return ranked[i].Name < ranked[j].Name
	})
	if len(ranked) > wwTopN {
		ranked = ranked[:wwTopN]
	}
	return ranked, nil
}

// ---------------------------------------------------------------- App 榜

// OpenRouter「Top Apps」：data.day（缺了就 week、再 month）里按 rank 排序。
// total_tokens 是字符串，用 wwFlexInt 自己转。
func wwParseApps(text string) ([]RankItem, error) {
	var payload struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return nil, fmt.Errorf("OpenRouter App 排行解析失败：%w", err)
	}
	if payload.Data == nil {
		return nil, errors.New("OpenRouter App 排行载荷里没有 data（接口变了？）")
	}

	var raw json.RawMessage
	for _, key := range []string{"day", "week", "month"} {
		if v, ok := payload.Data[key]; ok && strings.HasPrefix(strings.TrimSpace(string(v)), "[") {
			raw = v
			break
		}
	}
	if raw == nil {
		return nil, errors.New("OpenRouter App 排行里没有 day/week/month 数组")
	}

	var rows []struct {
		Rank          *wwFlexInt `json:"rank"` // 缺省按最大排最后（对齐 Rust i64::MAX）
		TotalTokens   wwFlexInt  `json:"total_tokens"`
		TotalRequests wwFlexInt  `json:"total_requests"`
		App           struct {
			Title string `json:"title"`
		} `json:"app"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("OpenRouter App 排行数组解析失败：%w", err)
	}

	type appRow struct {
		rank     int64
		name     string
		tokens   int64
		requests int64
	}
	ranked := make([]appRow, 0, len(rows))
	for _, row := range rows {
		name := strings.TrimSpace(row.App.Title)
		if name == "" {
			continue
		}
		rank := int64(math.MaxInt64)
		if row.Rank != nil {
			rank = int64(*row.Rank)
		}
		ranked = append(ranked, appRow{
			rank:     rank,
			name:     name,
			tokens:   int64(row.TotalTokens),
			requests: int64(row.TotalRequests),
		})
	}
	// tokens 降序（与界面展示口径一致；OpenRouter 的 rank 并非按 tokens 排，
	// 按 rank 升序会在界面上呈现「乱序」）。同分按请求数降序、再按名字升序。
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].tokens != ranked[j].tokens {
			return ranked[i].tokens > ranked[j].tokens
		}
		if ranked[i].requests != ranked[j].requests {
			return ranked[i].requests > ranked[j].requests
		}
		return ranked[i].name < ranked[j].name
	})
	if len(ranked) > wwTopN {
		ranked = ranked[:wwTopN]
	}
	out := make([]RankItem, 0, len(ranked))
	for _, r := range ranked {
		out = append(out, RankItem{Name: r.name, Tokens: r.tokens, Requests: r.requests})
	}
	return out, nil
}

// ---------------------------------------------------------------- opencode 榜（SSR HTML）

// opencode 没有 JSON 端点：页面是 SolidJS SSR，数据以 `$R[n]=...` 内嵌在
// <script> 里。`leaderboard.daily` 写成 `daily:$R[n]=[$R[k],...]`，每个
// `$R[k]={...}` 对象里含 model/name/provider/tokens。
//
// 解析策略：
//  1. 先把全页所有 `$R[n]={...}` 对象定义收进表；
//  2. 页面有两处 daily：`usage.daily`（按日期分组的图表数据，只有 date/segments）
//     和 `leaderboard.daily`（榜单，含 model/name/tokens）。必须锁定后者；
//  3. 把里面的 `$R[k]` 引用还原成对象，读 model/name/tokens（tokens 乘十亿）；
//  4. 万一 SSR 结构变了、上面拿不到，退而求其次：扫全页 JSON 数组里含
//     model/tokens 的对象。两步都拿不到就返回空，不 panic。
func wwParseOpencode(text string) ([]RankItem, error) {
	defs := wwDollarRDefs(text)

	rows := []RankItem{}
	// 新版页面有两处 daily，先锁定 leaderboard 下的榜单；失败再兼容旧结构。
	body, ok := wwLeaderboardDaily(text, defs)
	if !ok {
		body, ok = wwArrayAfter(text, "daily")
	}
	if ok {
		for _, idx := range wwRefs(body) {
			obj, ok := defs[idx]
			if !ok {
				continue
			}
			model := wwJSStr(obj, "model")
			if model == "" {
				continue
			}
			tokens, ok := wwJSNum(obj, "tokens")
			if !ok {
				continue
			}
			name := wwJSStr(obj, "name")
			if name == "" {
				name = model
			}
			rows = append(rows, RankItem{Name: name, Tokens: int64(math.Round(tokens)) * wwOpencodeScale})
		}
	}
	if len(rows) == 0 {
		// 兜底：直接找页面上含 model/tokens 的 JSON 数组片段。
		rows = wwPlainRows(text)
	}
	if len(rows) == 0 {
		return nil, errors.New("opencode 统计页里没有 leaderboard.daily（页面结构变了？）")
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Tokens != rows[j].Tokens {
			return rows[i].Tokens > rows[j].Tokens
		}
		return rows[i].Name < rows[j].Name
	})
	if len(rows) > wwTopN {
		rows = rows[:wwTopN]
	}
	return rows, nil
}

// wwBalanced —— 从 text[start]==open 扫到配对的 close，返回中间内容。
// 认字符串态（'，"，`）和反斜杠转义 —— 模型名里可能有 ] 或 {。
func wwBalanced(text string, start int, open, close byte) (string, bool) {
	if start < 0 || start >= len(text) || text[start] != open {
		return "", false
	}
	depth := 0
	var quote byte
	for i := start; i < len(text); i++ {
		c := text[i]
		if quote != 0 {
			if c == '\\' {
				i++ // 跳过转义的下一个字符
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = c
			continue
		}
		if c == open {
			depth++
		} else if c == close {
			depth--
			if depth == 0 {
				return text[start+1 : i], true
			}
		}
	}
	return "", false
}

var (
	wwDefRe = regexp.MustCompile(`\$R\[(\d+)\]=\{`)
	wwRefRe = regexp.MustCompile(`\$R\[(\d+)\]`)
)

// 收全页 `$R[n]={...}` 的定义，key 是 n，value 是对象内容（不含外层花括号）。
func wwDollarRDefs(text string) map[int]string {
	out := make(map[int]string)
	for _, m := range wwDefRe.FindAllStringSubmatchIndex(text, -1) {
		idx, err := strconv.Atoi(text[m[2]:m[3]])
		if err != nil {
			continue
		}
		brace := m[1] - 1 // 命中的最后一个字符是 '{'
		if body, ok := wwBalanced(text, brace, '{', '}'); ok {
			out[idx] = body
		}
	}
	return out
}

// 找 `key:$R[n]=[` 那个数组的内容（不含外层方括号）。
func wwArrayAfter(text, key string) (string, bool) {
	// 前面要求词边界，避免匹配到 xxxkey。
	re := regexp.MustCompile(`(?:^|[^0-9A-Za-z_])` + regexp.QuoteMeta(key) + `:\$R\[\d+\]=\[`)
	loc := re.FindStringIndex(text)
	if loc == nil {
		return "", false
	}
	return wwBalanced(text, loc[1]-1, '[', ']')
}

// wwLeaderboardDaily —— 取 `leaderboard:$R[n]={...daily:$R[m]=[...]...}` 里的 daily 数组内容。
// 新版 opencode 统计页有两处 daily，必须锁定 leaderboard 下那一处，否则拿到的
// 是 usage 的 {date,segments} 日期数据，没有 model/tokens 字段。
func wwLeaderboardDaily(text string, defs map[int]string) (string, bool) {
	re := regexp.MustCompile(`(?:^|[^0-9A-Za-z_])leaderboard:\$R\[(\d+)\]=\{`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	idx, err := strconv.Atoi(m[1])
	if err != nil {
		return "", false
	}
	obj, ok := defs[idx]
	if !ok {
		return "", false
	}
	return wwArrayAfter(obj, "daily")
}

// 按出现顺序取出 body 里的所有 `$R[k]` 引用下标。
func wwRefs(body string) []int {
	matches := wwRefRe.FindAllStringSubmatch(body, -1)
	out := make([]int, 0, len(matches))
	for _, m := range matches {
		if idx, err := strconv.Atoi(m[1]); err == nil {
			out = append(out, idx)
		}
	}
	return out
}

// 词边界：pos 前面不是字母/数字/下划线。
func wwBeforeOK(text string, pos int) bool {
	if pos <= 0 {
		return true
	}
	c := text[pos-1]
	return !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_')
}

// 从对象内容里读 `key:"..."`（也兼容 `"key":"..."`），按 JSON 解转义。
func wwJSStr(text, key string) string {
	needles := []string{key + `:"`, `"` + key + `":"`}
	for _, needle := range needles {
		quoted := strings.HasPrefix(needle, `"`)
		pos := strings.Index(text, needle)
		for pos >= 0 && !quoted && !wwBeforeOK(text, pos) {
			next := strings.Index(text[pos+1:], needle)
			if next < 0 {
				pos = -1
			} else {
				pos += 1 + next
			}
		}
		if pos < 0 {
			continue
		}
		var b strings.Builder
		i := pos + len(needle)
		for i < len(text) {
			c := text[i]
			if c == '\\' && i+1 < len(text) {
				b.WriteByte(c)
				b.WriteByte(text[i+1])
				i += 2
				continue
			}
			if c == '"' {
				var s string
				if json.Unmarshal([]byte(`"`+b.String()+`"`), &s) == nil {
					return s
				}
				break
			}
			b.WriteByte(c)
			i++
		}
	}
	return ""
}

// 从对象内容里读 `key:123`（也兼容 `"key":123`）。null / 非数字返回 false。
func wwJSNum(text, key string) (float64, bool) {
	needles := []string{key + ":", `"` + key + `":"`}
	for _, needle := range needles {
		quoted := strings.HasPrefix(needle, `"`)
		pos := strings.Index(text, needle)
		for pos >= 0 && !quoted && !wwBeforeOK(text, pos) {
			next := strings.Index(text[pos+1:], needle)
			if next < 0 {
				pos = -1
			} else {
				pos += 1 + next
			}
		}
		if pos < 0 {
			continue
		}
		rest := text[pos+len(needle):]
		i := 0
		if i < len(rest) && rest[i] == '-' {
			i++
		}
		start := i
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i < len(rest) && rest[i] == '.' {
			i++
			for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
				i++
			}
		}
		if i == start {
			continue
		}
		v, err := strconv.ParseFloat(rest[:i], 64)
		if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v, true
		}
	}
	return 0, false
}

// wwAnyStr / wwAnyFloat —— 给兜底 JSON 数组用的 map 取值助手。
func wwAnyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func wwAnyFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}

// 兜底：扫全页的 JSON 数组，取含 model/tokens 的对象数组（取最长的一个）。
func wwPlainRows(text string) []RankItem {
	best := []RankItem{}
	for i := 0; i < len(text); i++ {
		if text[i] != '[' {
			continue
		}
		body, ok := wwBalanced(text, i, '[', ']')
		if !ok {
			continue
		}
		var arr []map[string]any
		if json.Unmarshal([]byte("["+body+"]"), &arr) != nil || len(arr) == 0 {
			continue
		}
		rows := []RankItem{}
		for _, m := range arr {
			model := wwAnyStr(m["model"])
			name := wwAnyStr(m["name"])
			if name == "" {
				name = model
			}
			if name == "" {
				continue
			}
			tokens, ok := wwAnyFloat(m["tokens"])
			if !ok {
				continue
			}
			rows = append(rows, RankItem{Name: name, Tokens: int64(math.Round(tokens)) * wwOpencodeScale})
		}
		if len(rows) > len(best) {
			best = rows
		}
	}
	return best
}

// ---------------------------------------------------------------- 单卡缓存 + 抓取

type wwCardResult struct {
	items []RankItem
	at    int64 // 数据抓取时刻（Unix ms）；0 表示无数据
	err   error // 抓取/解析失败原因
}

// 命中新鲜缓存就直接用；否则抓取，成功则更新缓存并落盘，失败则回退旧缓存。
// force=true 时跳过「新鲜缓存」短路，强制重抓，但仍保留旧条目作为失败回退。
func wwGetCard(key, url string, parse func(string) ([]RankItem, error), force bool) wwCardResult {
	now := nowMS()

	wwCacheMu.Lock()
	entry, hit := wwCache[key]
	wwCacheMu.Unlock()

	if hit && !force && now-entry.At < wwCacheTTL.Milliseconds() {
		return wwCardResult{items: wwFromCacheItems(entry.Items), at: entry.At}
	}

	var items []RankItem
	text, err := wwFetchText(url)
	if err == nil {
		items, err = parse(text)
	}
	if err == nil {
		wwCacheMu.Lock()
		wwCache[key] = wwCacheEntry{At: now, Items: wwToCacheItems(items)}
		wwPersistLocked()
		wwCacheMu.Unlock()
		return wwCardResult{items: items, at: now}
	}

	// 失败：回退旧缓存（at 仍是旧值），没有旧缓存就留空。
	if hit {
		return wwCardResult{items: wwFromCacheItems(entry.Items), at: entry.At, err: err}
	}
	return wwCardResult{err: err}
}

func wwToCacheItems(items []RankItem) []wwCacheItem {
	out := make([]wwCacheItem, 0, len(items))
	for _, it := range items {
		out = append(out, wwCacheItem{Name: it.Name, Tokens: it.Tokens, Requests: it.Requests})
	}
	return out
}

func wwFromCacheItems(items []wwCacheItem) []RankItem {
	out := make([]RankItem, 0, len(items))
	for _, it := range items {
		out = append(out, RankItem{Name: it.Name, Tokens: it.Tokens, Requests: it.Requests})
	}
	return out
}

func wwNonNil(s []RankItem) []RankItem {
	if s == nil {
		return []RankItem{}
	}
	return s
}

// wwSortDesc —— 兜底排序：不管数据来自新抓取还是磁盘旧缓存，界面一律 tokens 降序。
// （旧版本存下的缓存是 OpenRouter 的 rank 顺序，不重排会在界面上显示成乱序。）
func wwSortDesc(items []RankItem) []RankItem {
	sort.SliceStable(items, func(i, j int) bool { return items[i].Tokens > items[j].Tokens })
	return items
}

// 取各卡里最旧的抓取时间：任一卡回退旧缓存时，整体 FetchedAt 仍是旧的。
func wwMinAt(vals ...int64) int64 {
	var m int64
	for _, v := range vals {
		if v <= 0 {
			continue
		}
		if m == 0 || v < m {
			m = v
		}
	}
	return m
}

// ---------------------------------------------------------------- 对外入口

// loadWorldwide —— 加载三块榜单。force=true 时清缓存强制重抓。
//
// 三个源并发抓取；每张卡独立成败。只有三张都失败且都没有旧缓存时才返回 error。
func loadWorldwide(force bool) (WorldwideData, error) {
	wwEnsureLoaded()

	type job struct {
		key   string
		url   string
		parse func(string) ([]RankItem, error)
	}
	jobs := []job{
		{"models", modelsURL, wwParseModels},
		{"opencode", opencodeURL, wwParseOpencode},
		{"apps", appsURL, wwParseApps},
	}
	res := make([]wwCardResult, len(jobs)) // 每个 goroutine 写自己的下标，无竞争

	var wg sync.WaitGroup
	wg.Add(len(jobs))
	for i, j := range jobs {
		i, j := i, j
		go func() {
			defer wg.Done()
			res[i] = wwGetCard(j.key, j.url, j.parse, force)
		}()
	}
	wg.Wait()

	m, o, a := res[0], res[1], res[2]
	data := WorldwideData{
		Models:    wwSortDesc(wwNonNil(m.items)),
		Opencode:  wwSortDesc(wwNonNil(o.items)),
		Apps:      wwSortDesc(wwNonNil(a.items)),
		FetchedAt: wwMinAt(m.at, o.at, a.at),
	}

	failedNoCache := func(r wwCardResult) bool { return r.err != nil && r.at == 0 }
	if failedNoCache(m) && failedNoCache(o) && failedNoCache(a) {
		return data, errors.New("全球热门榜单全部抓取失败且无缓存可用")
	}
	return data, nil
}
