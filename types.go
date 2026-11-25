package main

// Session —— 各 agent 会话的统一视图（对应 Rust conversations::Session）。
type Session struct {
	Agent    string // agent id: pi / claude / codex / opencode / dsh / argent / argentgo / zcode / kimicli / omp
	ID       string // agent 自己的会话 ID
	Title    string
	Cwd      string
	Model    string
	Messages int
	Modified float64 // Unix 秒
	Size     int64   // 文件大小（字节）
	Path     string  // 文件绝对路径；opencode 为空
}

// AgentStatus —— 一个 agent 的检测与版本状态（对应 Rust agents::AgentStatus）。
type AgentStatus struct {
	ID        string
	Name      string
	Installed bool   // 配置文件是否存在（即本机已安装）
	Path      string // 配置文件绝对路径
	Model     string // 当前模型
	Effort    string // effort / reasoning 档位
	Version   string // 现版本
	Latest    string // 可更新到的最新版本（拿不到留空）
	Updatable bool
	Error     string
	UpdateCmd string // 点击「复制命令」时复制的完整命令
}

// RankItem —— 排行榜条目。
type RankItem struct {
	Name     string
	Tokens   int64
	Requests int64
}

// WorldwideData —— 「全球热门」三块榜单。
type WorldwideData struct {
	Models    []RankItem
	Opencode  []RankItem
	Apps      []RankItem
	FetchedAt int64 // 抓取时刻 Unix ms（0 表示无数据）
}
