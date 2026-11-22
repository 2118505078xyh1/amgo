package main

import (
	"fmt"
	"strings"
	"time"
)

func nowMS() int64 { return time.Now().UnixMilli() }

// humanTokens：按 K/M/B/T 格式化 token 数。
func humanTokens(n int64) string {
	f := float64(n)
	switch {
	case f >= 1e12:
		return fmt.Sprintf("%.1fT", f/1e12)
	case f >= 1e9:
		return fmt.Sprintf("%.1fB", f/1e9)
	case f >= 1e6:
		return fmt.Sprintf("%.1fM", f/1e6)
	case f >= 1e3:
		return fmt.Sprintf("%.1fK", f/1e3)
	default:
		return fmt.Sprint(n)
	}
}

// humanSize：字节 → 可读大小。
func humanSize(n int64) string {
	f := float64(n)
	switch {
	case f >= 1<<30:
		return fmt.Sprintf("%.1f GB", f/(1<<30))
	case f >= 1<<20:
		return fmt.Sprintf("%.1f MB", f/(1<<20))
	case f >= 1<<10:
		return fmt.Sprintf("%.1f KB", f/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// agoText：Unix 秒 → "刚刚 / 3 分钟前 / 昨天 / 11-14"。
func agoText(unixSec float64) string {
	if unixSec <= 0 {
		return "未知"
	}
	d := time.Since(time.Unix(int64(unixSec), 0))
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	case d < 48*time.Hour:
		return "昨天"
	default:
		return time.Unix(int64(unixSec), 0).Format("01-02")
	}
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

var _ = strings.TrimSpace
