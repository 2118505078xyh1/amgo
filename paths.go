package main

import (
	"os"
	"path/filepath"
	"strings"
)

// 全项目唯一的路径定义，每次现算（环境变量可覆盖）。对齐 Rust paths.rs。

func homeDir() string {
	if v := strings.TrimSpace(os.Getenv("USERPROFILE")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("HOME")); v != "" {
		return v
	}
	h, _ := os.UserHomeDir()
	return h
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func piHome() string   { return envOr("PI_HOME", filepath.Join(homeDir(), ".pi")) }
func agentDir() string { return envOr("PI_AGENT_DIR", filepath.Join(piHome(), "agent")) }
func stateDir() string { return envOr("PI_STATE_DIR", filepath.Join(agentDir(), "state")) }
func sessionsRoot() string {
	return envOr("PI_CODING_AGENT_SESSION_DIR", filepath.Join(agentDir(), "sessions"))
}
func kimiHome() string     { return envOr("KIMI_HOME", filepath.Join(homeDir(), ".kimi-code")) }
func argentHome() string   { return envOr("ARGENT_HOME", filepath.Join(homeDir(), ".argent")) }
func argentgoHome() string { return envOr("ARGENTGO_HOME", filepath.Join(homeDir(), ".argentgo")) }
func ompHome() string      { return envOr("OMP_HOME", filepath.Join(homeDir(), ".omp")) }
func dshHome() string      { return envOr("DSH_HOME", filepath.Join(homeDir(), ".dsh")) }
func rpiHome() string      { return envOr("RPI_HOME", filepath.Join(homeDir(), ".rpi")) }

// rpiAgentDir —— rpi 上游用 RPI_CODING_AGENT_DIR 覆盖 agent 目录（默认 ~/.rpi/agent）；
// RPI_AGENT_DIR 为旧写法兼容。
func rpiAgentDir() string {
	return envOr("RPI_CODING_AGENT_DIR", envOr("RPI_AGENT_DIR", filepath.Join(rpiHome(), "agent")))
}

// rpiSessionsRoot —— rpi 上游用 RPI_CODING_AGENT_SESSION_DIR 指定会话目录
// （RPI_SESSION_DIR 为旧写法兼容）。注意：rpi CLI 默认把会话写在「当前项目」的
// <.cwd>/.rpi/sessions 下，而不是全局目录 —— 要在本面板里汇总显示，需把该环境变量
// 指向一个统一的目录，或用 --session-dir 启动 rpi。
func rpiSessionsRoot() string {
	return envOr("RPI_CODING_AGENT_SESSION_DIR", envOr("RPI_SESSION_DIR", filepath.Join(rpiHome(), "sessions")))
}
func opencodeHome() string { return envOr("OPENCODE_HOME", homeDir()) }

func claudeProjectsDir() string { return filepath.Join(homeDir(), ".claude", "projects") }
func codexSessionsDir() string  { return filepath.Join(homeDir(), ".codex", "sessions") }
func dshSessionCacheDir() string {
	return filepath.Join(dshHome(), "storages", "session_projcache", "sessions")
}
func minzcodeSessionsDir() string { return filepath.Join(homeDir(), ".minzcode", "sessions") }
func opencodeDBPath() string {
	return filepath.Join(opencodeHome(), ".local", "share", "opencode", "opencode.db")
}

func appDataDir() string { return envOr("APPDATA", filepath.Join(homeDir(), "AppData", "Roaming")) }
func localAppDataDir() string {
	return envOr("LOCALAPPDATA", filepath.Join(homeDir(), "AppData", "Local"))
}

func kimiDesktopSessionIndex() string {
	return filepath.Join(appDataDir(), "kimi-desktop", "daimon-share", "daimon", "runtime", "kimi-code", "home", "session_index.jsonl")
}

// normPath：Windows 大小写不敏感 + 两种分隔符统一，用于路径比较。
func normPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	return strings.ToLower(strings.ReplaceAll(abs, "/", "\\"))
}

// slugFor：cwd → Pi 的 --xxx-- 目录名。
func slugFor(cwd string) string {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		abs = cwd
	}
	text := strings.TrimLeft(strings.ReplaceAll(strings.ReplaceAll(abs, "/", "\\"), ":", "-"), "\\")
	text = strings.ReplaceAll(text, "\\", "-")
	return "--" + text + "--"
}
