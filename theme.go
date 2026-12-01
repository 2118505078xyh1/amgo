package main

import (
	"github.com/egoist/mygo/ui"
)

// 设计系统：Lucide 图标 + 品牌配色 + 统一的卡片/徽章组件。
// 目标：现代桌面工具的精致感（Linear / Raycast 风格）。

type iconSet struct {
	chat, layers, globe, refresh, search, external, trash, copy,
	chevronL, chevronR, bolt, check, spark, box *ui.SVG
}

var icons = buildIcons()

func buildIcons() iconSet {
	stroked := func(paths string) *ui.SVG {
		return ui.MustParseSVG([]byte(
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">` + paths + `</svg>`))
	}
	var v iconSet
	v.chat = stroked(`<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/>`)
	v.layers = stroked(`<path d="m12 2 9 5-9 5-9-5 9-5z"/><path d="m3 12 9 5 9-5"/><path d="m3 17 9 5 9-5"/>`)
	v.globe = stroked(`<circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3a15 15 0 0 1 0 18M12 3a15 15 0 0 0 0 18"/>`)
	v.refresh = stroked(`<path d="M21 12a9 9 0 1 1-3-6.7L21 8"/><path d="M21 3v5h-5"/>`)
	v.search = stroked(`<circle cx="11" cy="11" r="7"/><path d="m21 21-4-4"/>`)
	v.external = stroked(`<path d="M15 3h6v6M10 14 21 3"/><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>`)
	v.trash = stroked(`<path d="M3 6h18M8 6V4h8v2M19 6l-1 14H6L5 6"/><path d="M10 11v6M14 11v6"/>`)
	v.copy = stroked(`<rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/>`)
	v.chevronL = stroked(`<path d="m15 18-6-6 6-6"/>`)
	v.chevronR = stroked(`<path d="m9 18 6-6-6-6"/>`)
	v.bolt = stroked(`<path d="M13 2 3 14h9l-1 8 10-12h-9l1-8z"/>`)
	v.check = stroked(`<path d="m5 12 5 5 9-10"/>`)
	v.spark = stroked(`<path d="M12 3v4M12 17v4M3 12h4M17 12h4M5.6 5.6l2.8 2.8M15.6 15.6l2.8 2.8M18.4 5.6l-2.8 2.8M8.4 15.6l-2.8 2.8"/>`)
	v.box = stroked(`<path d="m21 8-9-5-9 5 9 5 9-5z"/><path d="M3 8v8l9 5 9-5V8"/><path d="M12 13v8"/>`)
	return v
}

// 品牌色：程序员风冷色调（深蓝 → 青，类 VS Code / GitHub 蓝）。
var (
	brandIndigo = ui.Hex("#2563EB") // 主蓝
	brandViolet = ui.Hex("#0891B2") // 青（渐变的第二色）
	brandPink   = ui.Hex("#0EA5E9") // 亮蓝（渐变末端）
	gold        = ui.Hex("#F5B40A")
	silver      = ui.Hex("#B8C0CC")
	bronze      = ui.Hex("#CD8B5B")
)

// agent 主题色：每个 agent 一个稳定色，用于徽章与图标。
func agentColorVivid(id string) ui.Color {
	switch id {
	case "claude":
		return ui.Hex("#D97757") // Claude 橙
	case "codex":
		return ui.Hex("#10A37F") // OpenAI 绿
	case "opencode":
		return ui.Hex("#0891B2") // 青
	case "dsh":
		return ui.Hex("#3B82F6") // 蓝
	case "argent":
		return ui.Hex("#E11D48") // 玫红（与 opencode 青、pi 靛蓝拉开区分）
	case "argentgo":
		return ui.Hex("#8B5CF6") // 紫（与 Argent 玫红区分）
	case "zcode":
		return ui.Hex("#F59E0B") // 琥珀
	case "kimicli", "kimi":
		return ui.Hex("#EC4899") // 粉
	case "omp", "pi":
		return ui.Hex("#6366F1")
	case "rpi":
		return ui.Hex("#10B981") // 青绿（与 pi 的靛蓝拉开区分）
	default:
		return ui.Hex("#64748B")
	}
}

// rankColor：前三名金银铜。
func rankColor(i int) ui.Color {
	switch i {
	case 0:
		return gold
	case 1:
		return silver
	case 2:
		return bronze
	default:
		return ui.Color{}
	}
}
