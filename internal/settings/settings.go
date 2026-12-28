// Package settings persists runtime config under data/settings.json.
//
// The file lives in data/ (rclone-friendly, git-ignored) so API keys never
// touch the repo. Precedence: start flags > env (ONEAPI_KEY) > settings file.
package settings

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/RoyChong5053/TavernLab/internal/sanitize"
)

// Settings is the runtime-tunable config. Empty APIKey on PUT means "keep".
type Settings struct {
	Upstream  string `json:"upstream,omitempty"`
	APIKey    string `json:"api_key,omitempty"`
	RerankURL string `json:"rerank_url,omitempty"`
	// Recall enhancement modules (opt-in; both default off):
	//   RAGRerankEnabled: rerank the current user message against per-collection
	//     probe sentences and recall only the winning collection (fallback: all).
	//   RAGQueryRewriteEnabled: ask the distillation/auto-agent model to rewrite
	//     the latest user message into a standalone retrieval query.
	RAGRerankEnabled       bool              `json:"rag_rerank_enabled"`
	RAGRerankURL           string            `json:"rag_rerank_url,omitempty"` // empty = use RerankURL
	RAGRerankMargin        float64           `json:"rag_rerank_margin,omitempty"`
	RAGQueryRewriteEnabled bool              `json:"rag_query_rewrite_enabled"`
	RAGRouteProbes         map[string]string `json:"rag_route_probes,omitempty"`
	MCPURL                 string            `json:"mcp_url,omitempty"`
	MCPCollection          string            `json:"mcp_collection,omitempty"`
	MCPEnabled             bool              `json:"mcp_enabled"`
	MCPTimeout             int               `json:"mcp_timeout,omitempty"` // wait budget for search/store; 0 = no wait
	// Retrieval knobs (top-k, threshold, chunk size, budget) live on
	// rag-mcp-server. TavernLab is a thin client: it injects whatever the
	// server returns, verbatim, and only owns how long to wait for it.
	// Input-only context management. TavernLab no longer sends a reply
	// reserve/floor or max_tokens ceiling for chat: the model stops naturally
	// (or when the backend's physical KV window is full).
	//   MaxInputTokens = hard ceiling on the assembled input prompt.
	//   Headroom       = safety margin below MaxInputTokens; the soft trim
	//                    target is MaxInputTokens - Headroom. Larger headroom
	//                    trims earlier, smaller trims later.
	// Thinking tokens are output-side telemetry only, never input budget.
	MaxInputTokens   int    `json:"max_input_tokens,omitempty"`  // default 16384
	Headroom         int    `json:"headroom,omitempty"`          // default 4096
	HistoryMinTurns  int    `json:"history_min_turns,omitempty"` // chat rounds kept above the floor (default 4)
	CurrentChar      string `json:"current_char,omitempty"`      // source of truth for web + app
	UserName         string `json:"user_name,omitempty"`         // export attribution / {{user}}
	NtfyURL          string `json:"ntfy_url,omitempty"`          // self-hosted ntfy base, empty = disabled
	NtfyTopic        string `json:"ntfy_topic,omitempty"`
	PaikkaURL        string `json:"paikka_url,omitempty"`         // self-hosted paikka base, empty = disabled
	LocationStaleMin int    `json:"location_stale_min,omitempty"` // minutes before location counts as stale (default 30)
	LocationEnabled  bool   `json:"location_enabled"`             // inject {{location}} into time_anchor (default true)
	// UserTimezone is the IANA zone the time_anchor (and distillation
	// timestamp) renders in, so the anchor is correct even when the server
	// runs in another zone. Default Asia/Kuala_Lumpur.
	UserTimezone         string `json:"user_timezone,omitempty"`
	DistillEnabled       bool   `json:"distill_enabled"`                  // auto-distill every N user turns
	DistillInterval      int    `json:"distill_interval,omitempty"`       // legacy alias for DistillLogInterval
	DistillLogInterval   int    `json:"distill_log_interval,omitempty"`   // user turns between L2 log runs (default 4)
	DistillStateInterval int    `json:"distill_state_interval,omitempty"` // user turns between L1 state runs (default 10)
	DistillLogDays       int    `json:"distill_log_days,omitempty"`       // days of L2 logs injected into context (default 3)
	DistillStateDays     int    `json:"distill_state_days,omitempty"`     // days of L1 state injected into context (default 7)
	DistillStatePrompt   string `json:"distill_state_prompt,omitempty"`   // empty = built-in DefaultStatePrompt
	DistillMaxChars      int    `json:"distill_max_chars,omitempty"`      // fact-sheet character budget (default 4000)
	DistillRetainDays    int    `json:"distill_retain_days,omitempty"`    // always keep at least N days (default 3)
	// Code-side retention guards (the LLM never deletes; these enforce size).
	DistillStateMaxDays  int    `json:"distill_state_max_days,omitempty"`  // max [USER STATE] days (default 30)
	DistillMaxLogPerDay  int    `json:"distill_max_log_per_day,omitempty"` // max [LOG] entries per day (default 40)
	DistillMaxEntryChars int    `json:"distill_max_entry_chars,omitempty"` // max chars per log entry (default 300)
	DistillMaxTokens     int    `json:"distill_max_tokens,omitempty"`      // reply tokens per extraction (default 8192; thinking models spend it on reasoning)
	DistillModel         string `json:"distill_model,omitempty"`           // empty = main model
	DistillPrompt        string `json:"distill_prompt,omitempty"`          // legacy/global L2 log prompt; empty = built-in default
	DistillLogPrompt     string `json:"distill_log_prompt,omitempty"`      // global L2 log prompt (empty = built-in)
	// ChatModel is the single source of truth for the main chat model used by
	// the WebUI, the Flutter app and (via fallback) titles/distillation. It is
	// the one model alias TavernLab sends when the client omits one. Empty =
	// Defaults().ChatModel. Never hardcode an alias elsewhere: one-api is the
	// source of truth and aliases get renamed.
	ChatModel string `json:"chat_model,omitempty"`
	// DistillRecentLogs is how many of the most recent [LOG] entries are shown
	// back to the extractor so it can write continuous, non-duplicative
	// entries. Bounded on purpose: the extractor must never see the whole diary,
	// or its output could grow with history. 0 = default (30).
	DistillRecentLogs int `json:"distill_recent_logs,omitempty"`
	// DistillVectorize appends each distillation's audit file
	// (raw window + delta + movement, see internal/vectorize) to the recall
	// collection via store_memory. Same-collection append-only: a rebuild
	// would wipe distilled lines, so mixed collections must never reindex.
	DistillVectorizeEnabled    bool   `json:"distill_vectorize_enabled"`
	DistillVectorizeCollection string `json:"distill_vectorize_collection,omitempty"` // empty = follow MCPCollection
	DistillTmpKeep             int    `json:"distill_tmp_keep,omitempty"`             // audit files kept per char (default 1000)
	// Reitti is the OPTIONAL movement-evidence source for distillation
	// (reitti-mcp on m64). Entirely independent of the GT20 gps-logger feed
	// that backs {{location}}: when disabled or unreachable, distillation runs
	// exactly as before. ReittiWindowHours is only a fallback for the very first
	// run; normally the window is [last distillation, now].
	ReittiEnabled     bool   `json:"reitti_enabled"`                // master switch (default false)
	ReittiMCPURL      string `json:"reitti_mcp_url,omitempty"`      // e.g. http://192.168.100.78:8200/mcp base
	ReittiTimezone    string `json:"reitti_timezone,omitempty"`     // IANA, e.g. Asia/Kuala_Lumpur; empty = server default
	ReittiWindowHours int    `json:"reitti_window_hours,omitempty"` // fallback window when there is no previous run (default 3)
	ReittiTimeoutSec  int    `json:"reitti_timeout_sec,omitempty"`  // per-call timeout (default 15)
	// Login gate (server-side only: flags/env or direct file edit + restart;
	// the WebUI can never change these). Empty AdminUser = auth disabled.
	AdminUser           string `json:"admin_user,omitempty"`
	AdminPasswordSHA256 string `json:"admin_password_sha256,omitempty"` // hex(sha256(password))
	SessionDays         int    `json:"session_days,omitempty"`          // login token TTL, default 30
	AppToken            string `json:"app_token,omitempty"`             // static Bearer for the Flutter app
	// ContextSanitize strips emoji/kaomoji/rare glyphs from the context that
	// gets packaged for the API. chat.jsonl and the web UI keep the raw text
	// verbatim. Global switch, OFF by default: it targets the "pattern
	// reinforcement loop" (overfitting) on small local models. See
	// internal/sanitize for the category ranges.
	ContextSanitize *sanitize.Config `json:"context_sanitize,omitempty"`
}

// Defaults for a fresh checkout talking to the home LAN.
func Defaults() Settings {
	return Settings{
		Upstream:             "http://192.168.10.2:3000",
		RerankURL:            "http://127.0.0.1:11437",
		RAGRerankMargin:      0.15,
		MCPURL:               "http://192.168.10.2:8199",
		MCPCollection:        "",
		MCPEnabled:           false,
		MCPTimeout:           180,
		MaxInputTokens:       16384,
		Headroom:             4096,
		HistoryMinTurns:      4,
		CurrentChar:          "Leer乐儿",
		UserName:             "RoyChong",
		PaikkaURL:            "http://192.168.100.38:8081",
		LocationStaleMin:     30,
		LocationEnabled:      true,
		UserTimezone:         "Asia/Kuala_Lumpur",
		DistillInterval:      4,
		DistillLogInterval:   4,
		DistillStateInterval: 10,
		DistillLogDays:       3,
		DistillStateDays:     7,
		DistillMaxChars:      4000,
		DistillRetainDays:    3,
		DistillStateMaxDays:  7,
		DistillMaxLogPerDay:  40,
		DistillMaxEntryChars: 300,
		DistillMaxTokens:     8192,
		DistillRecentLogs:    30,
		DistillTmpKeep:       1000,
		ChatModel:            "auto-chat",
		ReittiEnabled:        false,
		ReittiMCPURL:         "http://192.168.100.78:8200",
		ReittiTimezone:       "Asia/Kuala_Lumpur",
		ReittiWindowHours:    3,
		ReittiTimeoutSec:     15,
	}
}

// Load reads data/settings.json; missing file yields Defaults().
func Load(root string) Settings {
	s := Defaults()
	b, err := os.ReadFile(filepath.Join(root, "settings.json"))
	if err != nil {
		return s
	}
	var f Settings
	if json.Unmarshal(b, &f) != nil {
		return s
	}
	if f.Upstream != "" {
		s.Upstream = f.Upstream
	}
	if f.APIKey != "" {
		s.APIKey = f.APIKey
	}
	if f.RerankURL != "" {
		s.RerankURL = f.RerankURL
	}
	s.RAGRerankEnabled = f.RAGRerankEnabled
	if f.RAGRerankURL != "" {
		s.RAGRerankURL = f.RAGRerankURL
	}
	if f.RAGRerankMargin > 0 {
		s.RAGRerankMargin = f.RAGRerankMargin
	}
	s.RAGQueryRewriteEnabled = f.RAGQueryRewriteEnabled
	if len(f.RAGRouteProbes) > 0 {
		s.RAGRouteProbes = f.RAGRouteProbes
	}
	if f.MCPURL != "" {
		s.MCPURL = f.MCPURL
	}
	if f.MCPCollection != "" || explicitEmpty(b, "mcp_collection") {
		s.MCPCollection = f.MCPCollection
	}
	s.MCPEnabled = f.MCPEnabled
	if f.MCPTimeout > 0 {
		s.MCPTimeout = f.MCPTimeout
	}
	if f.MaxInputTokens > 0 {
		s.MaxInputTokens = f.MaxInputTokens
	} else {
		// Migration from the previous context_window name.
		var legacy struct {
			ContextWindow int `json:"context_window"`
		}
		_ = json.Unmarshal(b, &legacy)
		if legacy.ContextWindow > 0 {
			s.MaxInputTokens = legacy.ContextWindow
		}
	}
	if f.Headroom > 0 {
		s.Headroom = f.Headroom
	}
	if f.HistoryMinTurns > 0 {
		s.HistoryMinTurns = f.HistoryMinTurns
	}
	if f.CurrentChar != "" {
		s.CurrentChar = f.CurrentChar
	}
	if f.UserName != "" {
		s.UserName = f.UserName
	}
	if f.NtfyURL != "" {
		s.NtfyURL = f.NtfyURL
	}
	if f.NtfyTopic != "" {
		s.NtfyTopic = f.NtfyTopic
	}
	if f.PaikkaURL != "" || explicitEmpty(b, "paikka_url") {
		s.PaikkaURL = f.PaikkaURL
	}
	if f.LocationStaleMin > 0 {
		s.LocationStaleMin = f.LocationStaleMin
	}
	// LocationEnabled defaults true: only an explicit false disables it.
	// Load starts from Defaults (true), so honour explicit false here and
	// treat absent key as true for old settings files.
	if explicitEmpty(b, "location_enabled") {
		s.LocationEnabled = f.LocationEnabled
	} else {
		s.LocationEnabled = true
	}
	if s.LocationStaleMin <= 0 {
		s.LocationStaleMin = 30
	}
	if f.UserTimezone != "" {
		s.UserTimezone = f.UserTimezone
	}
	s.DistillEnabled = f.DistillEnabled
	if f.DistillInterval > 0 {
		s.DistillInterval = f.DistillInterval
		s.DistillLogInterval = f.DistillInterval
	}
	if f.DistillLogInterval > 0 {
		s.DistillLogInterval = f.DistillLogInterval
	}
	if f.DistillStateInterval > 0 {
		s.DistillStateInterval = f.DistillStateInterval
	}
	if f.DistillLogDays > 0 {
		s.DistillLogDays = f.DistillLogDays
	}
	if f.DistillStateDays > 0 {
		s.DistillStateDays = f.DistillStateDays
	}
	if f.DistillStatePrompt != "" {
		s.DistillStatePrompt = f.DistillStatePrompt
	}
	if f.DistillMaxChars > 0 {
		s.DistillMaxChars = f.DistillMaxChars
	}
	if f.DistillRetainDays > 0 {
		s.DistillRetainDays = f.DistillRetainDays
	}
	if f.DistillStateMaxDays > 0 {
		s.DistillStateMaxDays = f.DistillStateMaxDays
	}
	if f.DistillMaxLogPerDay > 0 {
		s.DistillMaxLogPerDay = f.DistillMaxLogPerDay
	}
	if f.DistillMaxEntryChars > 0 {
		s.DistillMaxEntryChars = f.DistillMaxEntryChars
	}
	if f.DistillMaxTokens > 0 {
		s.DistillMaxTokens = f.DistillMaxTokens
	}
	if f.DistillModel != "" {
		s.DistillModel = f.DistillModel
	}
	if f.DistillPrompt != "" {
		s.DistillPrompt = f.DistillPrompt
	}
	if f.DistillLogPrompt != "" {
		s.DistillLogPrompt = f.DistillLogPrompt
	} else if f.DistillPrompt != "" {
		s.DistillLogPrompt = f.DistillPrompt
	}
	if f.DistillRecentLogs > 0 {
		s.DistillRecentLogs = f.DistillRecentLogs
	}
	s.DistillVectorizeEnabled = f.DistillVectorizeEnabled
	if f.DistillVectorizeCollection != "" || explicitEmpty(b, "distill_vectorize_collection") {
		s.DistillVectorizeCollection = f.DistillVectorizeCollection
	}
	if f.DistillTmpKeep > 0 {
		s.DistillTmpKeep = f.DistillTmpKeep
	}
	if f.ChatModel != "" {
		s.ChatModel = f.ChatModel
	}
	// ReittiEnabled defaults false (opt-in experiment): Load starts from
	// Defaults(false), and only an explicit true turns it on.
	s.ReittiEnabled = f.ReittiEnabled
	if f.ReittiMCPURL != "" {
		s.ReittiMCPURL = f.ReittiMCPURL
	}
	if f.ReittiTimezone != "" {
		s.ReittiTimezone = f.ReittiTimezone
	}
	if f.ReittiWindowHours > 0 {
		s.ReittiWindowHours = f.ReittiWindowHours
	}
	if f.ReittiTimeoutSec > 0 {
		s.ReittiTimeoutSec = f.ReittiTimeoutSec
	}
	if f.AdminUser != "" {
		s.AdminUser = f.AdminUser
	}
	if f.AdminPasswordSHA256 != "" {
		s.AdminPasswordSHA256 = f.AdminPasswordSHA256
	}
	if f.SessionDays > 0 {
		s.SessionDays = f.SessionDays
	}
	if f.AppToken != "" {
		s.AppToken = f.AppToken
	}
	// ContextSanitize defaults to nil (off). Only an explicit object enables it;
	// absent key leaves Defaults() (disabled) untouched.
	if f.ContextSanitize != nil {
		s.ContextSanitize = f.ContextSanitize
	}
	return s
}

// explicitEmpty reports whether a JSON key was present (even as "").
func explicitEmpty(raw []byte, key string) bool {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

// Save writes data/settings.json (0600: it may hold an API key).
func Save(root string, s Settings) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	return os.WriteFile(filepath.Join(root, "settings.json"), b, 0o600)
}

// Mask returns a safe hint like "••••f83A" for UI display.
func Mask(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return "••••"
	}
	return "••••" + key[len(key)-4:]
}
