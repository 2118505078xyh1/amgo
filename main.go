// AMgo —— 代理管理的 Go + mygo native UI 移植版。
// 三个页签：对话 / 更新 / 全球热门。数据层与渲染解耦，全部在 goroutine 里加载。
package main

import (
	_ "embed"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// 窗口图标（蓝青渐变 + 白色星形）。SetIcon 让标题栏/任务栏显示统一图标。
//
//go:embed icon.png
var windowIconPNG []byte

const (
	tabChat = iota
	tabAgents
	tabWorldwide
)

var tabLabels = []string{"对话管理", "agent更新", "全球热门"}

// 会话筛选：id -> label。空 id = 全部。
var convAgentLabels = []struct{ id, label string }{
	{"", "全部"}, {"pi", "Pi"}, {"rpi", "rpi"}, {"claude", "Claude"}, {"codex", "Codex"},
	{"opencode", "OpenCode"}, {"dsh", "DSH"}, {"argent", "Argent"},
	{"argentgo", "ArgentGo"}, {"zcode", "ZCode"}, {"kimicli", "Kimi CLI"}, {"omp", "omp"},
}

const (
	convShowMax  = 300
	convPageSize = 9
)

type app struct {
	win *mygo.Window

	tab int

	// 对话
	sessions      []Session
	convLoaded    bool
	convLoading   bool
	convErr       string
	convQ         string
	convFilter    string
	convPage      int
	convCounts    map[string]int
	pendingDelete []Session        // 待确认删除（单选 / 多选统一走这里）
	convSelected  map[string]*bool // 多选勾选状态，key = sessionKey
	convUpdatedAt int64

	// 更新
	agents        []AgentStatus
	agentsLoaded  bool
	agentsLoading bool
	agentsErr     string
	agentsAt      int64

	// 全球热门
	ww        WorldwideData
	wwLoaded  bool
	wwLoading bool

	// toast
	toast      string
	toastErr   bool
	toastUntil time.Time

	convList ui.ListState
	agList   ui.ListState
}

func main() {
	// 用 CPU 渲染替代 D3D11：省约 35MB WS / 46MB Private（实测）。
	// 用户显式设置 MYGO_GPU 时尊重其选择（如 "1" 强制 GPU）。
	if os.Getenv("MYGO_GPU") == "" {
		_ = os.Setenv("MYGO_GPU", "0")
	}
	a := &app{convFilter: "", convCounts: map[string]int{}, convSelected: map[string]*bool{}}
	// 初始页签可用 AMGO_TAB 指定（对话/更新/全球热门），方便截图与调试。
	switch strings.ToLower(strings.TrimSpace(envOr("AMGO_TAB", ""))) {
	case "agents", "update", "更新":
		a.tab = tabAgents
	case "worldwide", "全球热门":
		a.tab = tabWorldwide
	}
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:         "代理管理",
			Width:         1000,
			Height:        660,
			MinWidth:      800,
			MinHeight:     480,
			TitleBarStyle: mygo.TitleBarHidden,
			Content:       ui.View(a.view),
		})
		// 任务栏 / 窗口图标：用蓝青图标替换默认图标。
		_ = a.win.SetIcon(windowIconPNG)
		a.reloadAll()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}

// ---------- 数据加载（后台） ----------

func (a *app) reloadAll() {
	a.reloadConversations()
	a.reloadAgents()
	a.reloadWorldwide(false)
}

func (a *app) reloadConversations() {
	a.convLoading = true
	go func() {
		sessions := scanConversations()
		sort.Slice(sessions, func(i, j int) bool { return sessions[i].Modified > sessions[j].Modified })
		counts := map[string]int{}
		for _, s := range sessions {
			counts[s.Agent]++
		}
		// 只保留仍然存在的会话的勾选状态，避免 convSelected 随刷新无限增长。
		valid := make(map[string]bool, len(sessions))
		for _, s := range sessions {
			valid[sessionKey(s)] = true
		}
		a.win.Update(func() {
			a.sessions = sessions
			a.convCounts = counts
			for k := range a.convSelected {
				if !valid[k] {
					delete(a.convSelected, k)
				}
			}
			a.convLoaded = true
			a.convLoading = false
			a.convUpdatedAt = nowMS()
		})
	}()
}

func (a *app) reloadAgents() {
	a.agentsLoading = true
	go func() {
		agents := detectAgents()
		a.win.Update(func() {
			a.agents = agents
			a.agentsLoaded = true
			a.agentsLoading = false
			a.agentsAt = nowMS()
		})
	}()
}

func (a *app) reloadWorldwide(force bool) {
	a.wwLoading = true
	go func() {
		data, err := loadWorldwide(force)
		a.win.Update(func() {
			if err == nil {
				a.ww = data
				a.wwLoaded = true
			} else {
				a.toastMsg("排行榜读取失败："+err.Error(), true)
			}
			a.wwLoading = false
		})
	}()
}

func (a *app) toastMsg(text string, err bool) {
	a.toast = text
	a.toastErr = err
	a.toastUntil = time.Time{}
}

// ---------- 视图 ----------

func (a *app) view(c *ui.Context) {
	t := c.Theme()
	ico := icons

	// toast 过期（4 秒）
	if !a.toastUntil.IsZero() && c.Now().After(a.toastUntil) {
		a.toast = ""
		a.toastUntil = time.Time{}
	}

	// 在根容器统一开启选中：所有后代文字共享一个选区，可拖选跨行 + Ctrl+C 复制。
	root := ui.Column(c).Fill().Background(t.Background).Selectable()
	root.Children(func() {
		// 自定义标题栏行：logo + 标题，与系统窗口控件（最小化/最大化/关闭）同一行，可拖动窗口。
		bar := c.TitleBar()
		ui.Row(c).Gap(11).AlignItems(ui.Center).Height(max(bar.Height, 40)).
			Padding(0, bar.Right+16, 0, bar.Left+16).DragWindow().Children(func() {
			// 左上角 logo：描边星光，与界面其它图标、桌面/任务栏图标同款同色。
			logo := ui.Box(c).Size(26, 26).Radius(8).Gradient(brandIndigo, brandViolet, 135).Center()
			logo.Children(func() { ui.Icon(c, ico.spark).FontSize(15).TextColor(ui.Hex("#FFFFFF")) })
			ui.Text(c, "代理管理").FontSize(14).Bold()
		})

		// 导航 + 刷新
		ui.Row(c).Gap(12).AlignItems(ui.Center).Padding(8, 22, 14, 22).Children(func() {
			ui.Spacer(c)

			tabIcons := []*ui.SVG{ico.chat, ico.layers, ico.globe}
			for i, label := range tabLabels {
				active := i == a.tab
				nav := ui.Row(c).Gap(7).AlignItems(ui.Center).Padding(8, 14).Radius(10).Cursor(ui.CursorPointer).Label(label)
				if active {
					nav = nav.Gradient(brandIndigo, brandViolet, 135).Shadow(0, 4, 12, 0, ui.RGBA(37, 99, 235, 0.35))
				} else {
					nav = nav.Background(t.Surface).Border(1, t.Border)
				}
				ic := tabIcons[i]
				fg, fgMuted := t.Text, t.TextMuted
				if active {
					fg = ui.Hex("#FFFFFF")
					fgMuted = ui.Hex("#FFFFFF")
				}
				nav.Children(func() {
					ui.Icon(c, ic).FontSize(14).TextColor(fgMuted)
					ui.Text(c, label).FontSize(13).Bold().TextColor(fg)
				})
				idx := i
				if nav.Clicked() {
					a.tab = idx
				}
			}
			ui.Spacer(c).Width(4)
			refresh := ui.Button(c, "").Padding(8, 12).Radius(10).Label("刷新")
			refresh.Children(func() { ui.Icon(c, ico.refresh).FontSize(15); ui.Text(c, "刷新").FontSize(12) })
			if refresh.Clicked() {
				switch a.tab {
				case tabChat:
					a.reloadConversations()
				case tabAgents:
					a.reloadAgents()
				case tabWorldwide:
					a.reloadWorldwide(true)
				}
			}
		})
		ui.Box(c).Fill().Height(1).Background(t.Border)

		// toast（浮动提示条）
		if a.toast != "" {
			col := t.Success
			if a.toastErr {
				col = t.Danger
			}
			if a.toastUntil.IsZero() {
				a.toastUntil = c.Now().Add(4 * time.Second)
			}
			ui.Row(c).Gap(8).AlignItems(ui.Center).Margin(10, 22, 0, 22).Padding(10, 14).Radius(10).
				Background(t.Surface).Border(1, t.Border).Children(func() {
				ui.Icon(c, ico.check).FontSize(14).TextColor(col)
				ui.Text(c, a.toast).FontSize(12).TextColor(col).Wrap()
			})
		}

		switch a.tab {
		case tabChat:
			a.chatView(c)
		case tabAgents:
			a.agentsView(c)
		case tabWorldwide:
			a.worldwideView(c)
		}
	})
}

// ---------- 对话页 ----------

// sessionKey —— 会话在多选状态里的唯一标识（agent + id + 路径）。
func sessionKey(s Session) string {
	return s.Agent + "|" + s.ID + "|" + s.Path
}

// selectedFlag —— 返回稳定的 *bool 供 ui.Checkbox 绑定（map 值不能取地址）。
func (a *app) selectedFlag(s Session) *bool {
	key := sessionKey(s)
	if p, ok := a.convSelected[key]; ok {
		return p
	}
	p := new(bool)
	a.convSelected[key] = p
	return p
}

// selectedSessions —— 当前勾选中的会话，按原始列表顺序返回。
func (a *app) selectedSessions() []Session {
	out := make([]Session, 0, 8)
	for _, s := range a.sessions {
		if !convCanDelete(s) {
			continue
		}
		if p, ok := a.convSelected[sessionKey(s)]; ok && *p {
			out = append(out, s)
		}
	}
	return out
}

// clearSelection —— 清掉所有勾选。保留指针本身，避免正在绑定的 Checkbox 失效。
func (a *app) clearSelection() {
	for _, p := range a.convSelected {
		*p = false
	}
}

func (a *app) chatView(c *ui.Context) {
	t := c.Theme()
	ico := icons

	matched := a.filteredSessions()
	pageCount := (len(matched) + convPageSize - 1) / convPageSize
	if pageCount < 1 {
		pageCount = 1
	}
	if a.convPage >= pageCount {
		a.convPage = pageCount - 1
	}
	start := a.convPage * convPageSize
	end := start + convPageSize
	if end > len(matched) {
		end = len(matched)
	}
	pageRows := matched[start:end]

	ui.Column(c).Fill().Children(func() {
		// 筛选 chips + 分页 同一行
		ui.Row(c).Gap(10).AlignItems(ui.Center).Padding(12, 22, 8, 22).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Grow(1).Children(func() {
				for _, ag := range convAgentLabels {
					if ag.id != "" && a.convCounts[ag.id] == 0 {
						continue
					}
					label := ag.label
					if ag.id != "" {
						label = fmt.Sprintf("%s  %d", ag.label, a.convCounts[ag.id])
					}
					active := ag.id == a.convFilter
					chip := ui.Row(c).Gap(6).AlignItems(ui.Center).Padding(6, 12).Radius(999).Cursor(ui.CursorPointer).Label(label)
					if active {
						col := icoColorForAgent(ag.id, brandIndigo)
						chip = chip.Background(col).Shadow(0, 3, 8, 0, ui.RGBA(0, 0, 0, 0.15))
					} else {
						chip = chip.Background(t.Surface).Border(1, t.Border)
					}
					dot := agentColorVivid(ag.id)
					if ag.id == "" {
						dot = brandIndigo
					}
					fg := t.Text
					if active {
						fg = ui.Hex("#FFFFFF")
					}
					chip.Children(func() {
						ui.Box(c).Size(7, 7).Radius(4).Background(dot)
						ui.Text(c, label).FontSize(12).Bold().TextColor(fg)
					})
					id := ag.id
					if chip.Clicked() {
						a.convFilter = id
						a.convPage = 0
					}
				}
			})
			if a.convLoading {
				ui.Spinner(c).Label("")
			}
			ui.Textf(c, "%d/%d · %d条", a.convPage+1, pageCount, len(matched)).FontSize(11).TextColor(t.TextMuted)
			prev := ui.Button(c, "").Padding(6, 9).Radius(7).Label("上一页")
			prev.Children(func() { ui.Icon(c, ico.chevronL).FontSize(13) })
			if prev.Clicked() && a.convPage > 0 {
				a.convPage--
			}
			next := ui.Button(c, "").Padding(6, 9).Radius(7).Label("下一页")
			next.Children(func() { ui.Icon(c, ico.chevronR).FontSize(13) })
			if next.Clicked() && a.convPage+1 < pageCount {
				a.convPage++
			}
		})

		if a.convErr != "" {
			ui.Text(c, a.convErr).TextColor(t.Danger).Padding(6, 20)
		}

		// 删除确认横幅（单选 / 批量统一）
		if len(a.pendingDelete) > 0 {
			pending := a.pendingDelete
			label := ""
			if len(pending) == 1 {
				label = fmt.Sprintf("删除对话「%s」？会话文件会移进系统回收站。", trunc(pending[0].Title, 36))
			} else {
				label = fmt.Sprintf("删除选中的 %d 条对话？所有会话文件都会移进系统回收站。", len(pending))
			}
			ui.Row(c).Gap(10).AlignItems(ui.Center).Margin(4, 22, 0, 22).Padding(12, 16).Radius(10).
				Background(t.Surface).Border(1, t.Danger).Children(func() {
				ui.Icon(c, ico.trash).FontSize(16).TextColor(t.Danger)
				ui.Text(c, label).FontSize(13)
				ui.Spacer(c)
				if ui.Button(c, "取消").Padding(7, 14).Clicked() {
					a.pendingDelete = nil
				}
				del := ui.Button(c, "").Padding(7, 14).Radius(8).Gradient(ui.Hex("#EF4444"), ui.Hex("#DC2626"), 135).Label("确认删除")
				del.Children(func() { ui.Text(c, "确认删除").FontSize(12).Bold().TextColor(ui.Hex("#FFFFFF")) })
				if del.Clicked() {
					ok, failed := 0, 0
					for _, s := range pending {
						if err := convDelete(s); err != nil {
							failed++
						} else {
							ok++
						}
					}
					if failed > 0 {
						a.toastMsg(fmt.Sprintf("已删除 %d 条，%d 条失败", ok, failed), true)
					} else {
						a.toastMsg(fmt.Sprintf("已删除 %d 条，会话已移进回收站", ok), false)
					}
					a.clearSelection()
					a.pendingDelete = nil
					a.reloadConversations()
				}
			})
		}

		// 批量操作栏（勾选任意会话后出现）
		selected := a.selectedSessions()
		if len(selected) > 0 {
			ui.Row(c).Gap(10).AlignItems(ui.Center).Margin(4, 22, 0, 22).Padding(10, 16).Radius(10).
				Background(t.Surface).Border(1, brandIndigo).Children(func() {
				ui.Icon(c, ico.check).FontSize(14).TextColor(brandIndigo)
				ui.Textf(c, "已选 %d 条", len(selected)).FontSize(13).Bold().TextColor(brandIndigo)
				ui.Spacer(c)
				if ui.Button(c, "全选本页").Padding(6, 12).Clicked() {
					for _, s := range pageRows {
						if convCanDelete(s) {
							flag := a.selectedFlag(s)
							*flag = true
						}
					}
				}
				if ui.Button(c, "取消选择").Padding(6, 12).Clicked() {
					a.clearSelection()
				}
				del := ui.Button(c, "").Padding(6, 12).Radius(8).Gradient(ui.Hex("#EF4444"), ui.Hex("#DC2626"), 135).Label("批量删除")
				del.Children(func() { ui.Text(c, "批量删除").FontSize(12).Bold().TextColor(ui.Hex("#FFFFFF")) })
				if del.Clicked() {
					a.pendingDelete = selected
				}
			})
		}

		// 会话列表
		ui.List(c, &a.convList, len(pageRows), func(i int) {
			a.sessionRow(c, pageRows[i])
		}).Grow(1).Padding(2, 22, 18, 22).Gap(0).Children(func() {
			if len(pageRows) == 0 {
				msg := "没有匹配的会话"
				if !a.convLoaded {
					msg = "读取中…"
				}
				ui.Text(c, msg).TextColor(t.TextMuted).Margin(ui.Auto)
			}
		})
	})
}

func (a *app) sessionRow(c *ui.Context, s Session) {
	t := c.Theme()
	ico := icons
	color := agentColorVivid(s.Agent)
	title := s.Title
	if strings.TrimSpace(title) == "" {
		title = s.ID
	}
	cwd := s.Cwd
	if cwd == "" {
		cwd = "(无目录)"
	} else {
		cwd = strings.ReplaceAll(cwd, "/", "\\")
	}
	// 表格行：窄 padding，底部细分隔线，无卡片阴影/圆角
	cell := ui.Column(c).Gap(0).Label(s.Title)
	cell.Children(func() {
		ui.Row(c).Gap(14).AlignItems(ui.Center).Padding(8, 10).Children(func() {
			if convCanDelete(s) {
				ui.Checkbox(c, a.selectedFlag(s), "")
			}
			ui.Column(c).Gap(3).Grow(1).Children(func() {
				// 第一行：agent 名字 + 对话名字
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, convAgentName(s.Agent)).FontSize(11).Bold().TextColor(color)
					ui.Text(c, trunc(title, 42)).FontSize(13).Bold()
				})
				// 第二行：目录 · 时间 · 大小
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, trunc(cwd, 52)).FontSize(11).TextColor(t.TextMuted)
					metaDot(c, t)
					ui.Text(c, agoText(s.Modified)).FontSize(11).TextColor(t.TextMuted)
					metaDot(c, t)
					ui.Text(c, humanSize(s.Size)).FontSize(11).TextColor(t.TextMuted)
				})
			})
			open := ui.Button(c, "").Padding(6, 10).Radius(7).Label("复制打开")
			open.Children(func() { ui.Icon(c, ico.external).FontSize(12); ui.Text(c, "复制打开").FontSize(12) })
			if open.Clicked() {
				cmd := convOpenCommand(s)
				if cmd == "" {
					a.toastMsg("无法为这条会话生成打开命令", true)
				} else {
					mygo.Clipboard.WriteText(cmd)
					a.toastMsg("已复制打开命令（含工作目录），粘到终端即可", false)
				}
			}
			if convCanDelete(s) {
				del := ui.Button(c, "").Padding(6, 10).Radius(7).Label("删除")
				del.Children(func() {
					ui.Icon(c, ico.trash).FontSize(12).TextColor(t.Danger)
					ui.Text(c, "删除").FontSize(12).TextColor(t.Danger)
				})
				if del.Clicked() {
					a.pendingDelete = []Session{s}
				}
			}
		})
		ui.Box(c).Fill().Height(1).Background(t.Border)
	})
}

func metaDot(c *ui.Context, t *ui.Theme) {
	ui.Text(c, "·").FontSize(11).TextColor(t.TextMuted)
}

// statCard：概览统计，一行字（图标 + 标签 + 数值）。
func statCard(c *ui.Context, label, value string, icon *ui.SVG, color ui.Color) {
	t := c.Theme()
	card := ui.Row(c).Gap(9).AlignItems(ui.Center).Padding(9, 14).Radius(10).
		Background(t.Surface).Border(1, t.Border).Shadow(0, 2, 8, 0, ui.RGBA(0, 0, 0, 0.1))
	card.Children(func() {
		badge := ui.Box(c).Size(26, 26).Radius(8).Background(color).Center()
		badge.Children(func() { ui.Icon(c, icon).FontSize(14).TextColor(ui.Hex("#FFFFFF")) })
		ui.Text(c, label).FontSize(12).TextColor(t.TextMuted)
		ui.Text(c, value).FontSize(14).Bold()
	})
}

func agentInitial(id string) string {
	switch id {
	case "claude":
		return "C"
	case "codex":
		return "O"
	case "opencode":
		return "op"
	case "dsh":
		return "D"
	case "argent":
		return "A"
	case "argentgo":
		return "Ag"
	case "zcode":
		return "Z"
	case "kimicli", "kimi":
		return "K"
	case "omp":
		return "om"
	default:
		return "P"
	}
}

func icoColorForAgent(id string, fallback ui.Color) ui.Color {
	if id == "" {
		return fallback
	}
	return agentColorVivid(id)
}

func (a *app) filteredSessions() []Session {
	q := strings.ToLower(strings.TrimSpace(a.convQ))
	out := make([]Session, 0, len(a.sessions))
	for _, s := range a.sessions {
		if a.convFilter != "" && s.Agent != a.convFilter {
			continue
		}
		if q != "" {
			hay := strings.ToLower(s.Title + " " + s.Cwd + " " + s.Model + " " + s.ID)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, s)
		if len(out) >= convShowMax {
			break
		}
	}
	return out
}

// ---------- 更新页 ----------

func (a *app) agentsView(c *ui.Context) {
	t := c.Theme()
	installed := make([]AgentStatus, 0, len(a.agents))
	for _, ag := range a.agents {
		if ag.Installed {
			installed = append(installed, ag)
		}
	}

	ui.Column(c).Fill().Children(func() {
		// 上次刷新时间（与第三页一致）
		when := "尚未刷新"
		if a.agentsAt > 0 {
			when = "上次刷新 " + agoText(float64(a.agentsAt/1000))
		}
		if a.agentsLoading {
			when = "刷新中…"
		}
		ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(14, 22, 4, 22).Children(func() {
			ui.Text(c, when).FontSize(11).TextColor(t.TextMuted)
			if a.agentsLoading {
				ui.Spinner(c).Label("")
			}
		})
		if a.agentsErr != "" {
			ui.Text(c, a.agentsErr).TextColor(t.Danger).Padding(6, 22)
		}
		ui.List(c, &a.agList, len(installed), func(i int) {
			a.agentRow(c, installed[i])
		}).Grow(1).Padding(4, 22, 18, 22).Gap(9).Children(func() {
			if len(installed) == 0 && a.agentsLoaded {
				ui.Text(c, "本机没有已安装的 Agent").TextColor(t.TextMuted).Margin(ui.Auto)
			}
		})
	})
}

func (a *app) agentRow(c *ui.Context, ag AgentStatus) {
	t := c.Theme()
	ico := icons
	row := ui.Row(c).Gap(10).AlignItems(ui.Center).Padding(13, 16).Radius(12).Label(ag.Name).
		Background(t.Surface).Border(1, t.Border).
		Shadow(0, 2, 8, 0, ui.RGBA(0, 0, 0, 0.12)).
		InsetShadow(0, 1, 0, 0, ui.RGBA(255, 255, 255, 0.05))
	row.Children(func() {
		// 名字 / 状态 / 版本 / 最新 —— 全部同一行
		ui.Text(c, ag.Name).FontSize(14).Bold()
		if ag.Updatable {
			pill(c, "可更新", ui.Hex("#F59E0B"), ui.Hex("#7C4A03"))
		}
		if ag.Error != "" {
			pill(c, "配置有误", t.Danger, t.Background)
		}
		cur := ag.Version
		if cur == "" {
			cur = "未知"
		}
		ui.Textf(c, "v%s", cur).FontSize(12).TextColor(t.Text).Selectable()
		if ag.Updatable {
			ui.Textf(c, "→ v%s", ag.Latest).FontSize(12).Bold().TextColor(brandIndigo)
		} else if ag.Latest != "" && ag.Version != "" {
			ui.Text(c, "已是最新").FontSize(11).TextColor(t.Success)
		}
		ui.Spacer(c)
		if ag.ID == "dsh" {
			if ag.Updatable {
				ui.Text(c, "请到 app 更新").FontSize(12).TextColor(t.TextMuted)
			}
		} else if ag.Updatable && ag.UpdateCmd != "" {
			btn := ui.Button(c, "").Padding(9, 14).Radius(9).Gradient(brandIndigo, brandViolet, 135).Label("复制命令")
			btn.Children(func() {
				ui.Icon(c, ico.copy).FontSize(13).TextColor(ui.Hex("#FFFFFF"))
				ui.Text(c, "复制命令").FontSize(12).Bold().TextColor(ui.Hex("#FFFFFF"))
			})
			if btn.Clicked() {
				mygo.Clipboard.WriteText(ag.UpdateCmd)
				a.toastMsg("已复制更新命令，粘到终端执行后点刷新", false)
			}
		}
	})
}

// pill：小状态标签。
func pill(c *ui.Context, text string, fg, bg ui.Color) {
	ui.Row(c).Padding(3, 9).Radius(999).Background(bg).Children(func() {
		ui.Text(c, text).FontSize(10).Bold().TextColor(fg)
	})
}

// ---------- 全球热门页 ----------

func (a *app) worldwideView(c *ui.Context) {
	ico := icons
	t := c.Theme()
	// 不用 Scroll：三块榜单平分窗口高度，一屏看全，无需上下滚动。
	ui.Column(c).Fill().Padding(16, 22, 18, 22).Gap(10).Children(func() {
		// 上次刷新时间
		when := "尚未刷新"
		if a.ww.FetchedAt > 0 {
			when = "上次刷新 " + agoText(float64(a.ww.FetchedAt/1000))
		}
		if a.wwLoading {
			when = "刷新中…"
		}
		ui.Row(c).Children(func() {
			ui.Text(c, when).FontSize(11).TextColor(t.TextMuted)
		})

		// 三块并排一行，各占 1/3 宽；不 Grow，卡片贴合内容高度（去掉底部空白）
		ui.Row(c).Gap(12).AlignItems(ui.Start).Children(func() {
			board(c, "OpenRouter 模型", "最近一天 · Top 5", brandIndigo, ico.bolt, a.ww.Models)
			board(c, "opencode 模型", "最近一天 · Top 5", brandIndigo, ico.spark, a.ww.Opencode)
			board(c, "OpenRouter App", "最近一天 · Top 5", brandIndigo, ico.layers, a.ww.Apps)
		})
	})
}

func board(c *ui.Context, title, subtitle string, color ui.Color, icon *ui.SVG, items []RankItem) ui.Element {
	t := c.Theme()
	col := ui.Column(c).Grow(1).Gap(4).Padding(16).Radius(14).
		Background(t.Surface).Border(1, t.Border).
		Shadow(0, 3, 12, 0, ui.RGBA(0, 0, 0, 0.14)).
		InsetShadow(0, 1, 0, 0, ui.RGBA(255, 255, 255, 0.05))
	col.Children(func() {
		// 卡头：标题 + 副标题，一行，无图标
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, title).FontSize(14).Bold()
			ui.Text(c, subtitle).FontSize(11).TextColor(t.TextMuted)
		})
		ui.Box(c).Fill().Height(1).Background(t.Border).Margin(6, 0, 4, 0)
		if len(items) == 0 {
			ui.Text(c, "暂时没有数据").FontSize(12).TextColor(t.TextMuted).Padding(10, 0, 6, 0)
			return
		}
		max := int64(1)
		for _, it := range items {
			if it.Tokens > max {
				max = it.Tokens
			}
		}
		for i, it := range items {
			rankRow(c, i, it, max, color, t)
		}
	})
	return col
}

func rankRow(c *ui.Context, i int, it RankItem, max int64, accent ui.Color, t *ui.Theme) {
	row := ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(7, 0)
	row.Children(func() {
		// 名字放最前
		ui.Column(c).Gap(4).Grow(1).Children(func() {
			ui.Text(c, trunc(it.Name, 24)).FontSize(12).Bold()
			// 相对体量进度条
			barBg := ui.Box(c).Fill().Height(4).Radius(2).Background(t.Border)
			barBg.Children(func() {
				ratio := float64(it.Tokens) / float64(max)
				if ratio < 0.02 {
					ratio = 0.02
				}
				fill := ui.Box(c).Height(4).Radius(2).Background(accent)
				barFill := fill.WidthPercent(float32(ratio) * 100)
				barFill.Children(func() {})
			})
		})
		ui.Text(c, humanTokens(it.Tokens)).FontSize(12).Bold().TextColor(t.Text)
	})
}

// ---------- 工具 ----------

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func convAgentName(id string) string {
	for _, ag := range convAgentLabels {
		if ag.id == id {
			return ag.label
		}
	}
	return id
}

func agentColor(t *ui.Theme, id string) ui.Color {
	switch id {
	case "rpi":
		return brandViolet
	case "claude":
		return t.Warning
	case "codex":
		return t.Success
	case "opencode":
		return t.Accent
	case "dsh":
		return t.Danger
	case "kimi", "kimicli":
		return t.Warning
	default:
		return t.TextMuted
	}
}
