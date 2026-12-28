// Command tavernlab is the TavernLab Go thin core (Plan v2 P0).
//
//   - Serves embedded vanilla-JS frontend (llama.cpp-style UX, rewritten).
//   - Prompt Engine: blocks -> Context Budget Engine -> raw -> one-api.
//   - Audit-first: every generation saved to data/audit/<id>.json.
//   - Portable: all state under data/ (rclone --copy-links friendly).
package main

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	_ "image/gif"  // register decoders for image.DecodeConfig
	_ "image/jpeg" // (media may be png/jpg/gif; header-only, cheap)
	_ "image/png"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // embed IANA zones: user_timezone must resolve even where /usr/share/zoneinfo is absent
	"unicode/utf8"

	"github.com/RoyChong5053/TavernLab/internal/distill"
	"github.com/RoyChong5053/TavernLab/internal/engine"
	"github.com/RoyChong5053/TavernLab/internal/expression"
	"github.com/RoyChong5053/TavernLab/internal/mcp"
	"github.com/RoyChong5053/TavernLab/internal/obs"
	"github.com/RoyChong5053/TavernLab/internal/proxy"
	"github.com/RoyChong5053/TavernLab/internal/reitti"
	"github.com/RoyChong5053/TavernLab/internal/sanitize"
	"github.com/RoyChong5053/TavernLab/internal/settings"
	"github.com/RoyChong5053/TavernLab/internal/store"
	"github.com/RoyChong5053/TavernLab/internal/vectorize"
	"github.com/RoyChong5053/TavernLab/internal/websearch"
)

//go:embed web
var webFS embed.FS

type Config struct {
	Port           int
	DataRoot       string
	Upstream       string // one-api base URL (startup snapshot; live value in runtimeSettings)
	APIKey         string
	DefaultModules []engine.Module
	Ctx            engine.ContextConfig
}

// runtimeSettings is the live config: edited via PUT /api/settings,
// persisted to data/settings.json (0600, git-ignored — holds the API key).
type runtimeSettings struct {
	mu  sync.RWMutex
	cur settings.Settings
}

// ctxFromSettings builds the engine's ContextConfig. Settings are the single
// source of truth for web + app so both clients behave identically.
func ctxFromSettings(s settings.Settings) engine.ContextConfig {
	c := engine.DefaultConfig()
	if s.MaxInputTokens > 0 {
		c.MaxInput = s.MaxInputTokens
	}
	if s.Headroom > 0 {
		c.Headroom = s.Headroom
	}
	if s.HistoryMinTurns > 0 {
		c.HistoryMinTurns = s.HistoryMinTurns
	}
	return c
}

// sanitizeEngine compiles the context sanitizer from settings. It returns nil
// when context_sanitize is unset (the default), so the default path is a strict
// no-op over Assemble. When set, it strips unwanted symbols from every L2 list
// item before those tokens are counted and emitted.
func sanitizeEngine(s settings.Settings) *sanitize.Engine {
	if s.ContextSanitize == nil {
		return nil
	}
	return s.ContextSanitize.Compile()
}

func (r *runtimeSettings) get() settings.Settings {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cur
}

func (r *runtimeSettings) setUpstream(u string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cur.Upstream = u
}

func (r *runtimeSettings) setAPIKey(k string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cur.APIKey = k
}

// update merges a PUT body (empty api_key = keep) and persists.
// admin_user/admin_password_sha256/session_days are server-side only and
// silently ignored here: the WebUI can never set credentials.
func (r *runtimeSettings) update(root string, patch map[string]any) settings.Settings {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(patch, "admin_user")
	delete(patch, "admin_password_sha256")
	delete(patch, "session_days")
	delete(patch, "app_token")
	if v, ok := patch["upstream"].(string); ok && v != "" {
		r.cur.Upstream = v
	}
	if v, ok := patch["api_key"].(string); ok && v != "" {
		r.cur.APIKey = v
	}
	if v, ok := patch["rerank_url"].(string); ok && v != "" {
		r.cur.RerankURL = v
	}
	if v, ok := patch["rag_rerank_enabled"].(bool); ok {
		r.cur.RAGRerankEnabled = v
	}
	if v, ok := patch["rag_rerank_url"]; ok {
		if s, ok := v.(string); ok {
			r.cur.RAGRerankURL = strings.TrimSpace(s)
		}
	}
	if v, ok := patch["rag_rerank_margin"].(float64); ok && v >= 0 {
		r.cur.RAGRerankMargin = v
	}
	if v, ok := patch["rag_query_rewrite_enabled"].(bool); ok {
		r.cur.RAGQueryRewriteEnabled = v
	}
	if v, ok := patch["rag_route_probes"]; ok {
		if raw, err := json.Marshal(v); err == nil {
			var m map[string]string
			if json.Unmarshal(raw, &m) == nil {
				clean := map[string]string{}
				for k, s := range m {
					if k = strings.TrimSpace(k); k != "" {
						clean[k] = strings.TrimSpace(s)
					}
				}
				r.cur.RAGRouteProbes = clean
			}
		}
	}
	if v, ok := patch["mcp_url"].(string); ok && v != "" {
		r.cur.MCPURL = v
	}
	if v, ok := patch["mcp_collection"]; ok {
		if s, ok := v.(string); ok {
			r.cur.MCPCollection = s
		}
	}
	if v, ok := patch["mcp_enabled"].(bool); ok {
		r.cur.MCPEnabled = v
	}
	// mcp_topk / mcp_threshold / mcp_budget_tokens / mcp_per_hit_chars are
	// gone: retrieval is owned by rag-mcp-server and its response is injected
	// as returned. Unknown keys in a patch are ignored.
	if v, ok := patch["mcp_timeout"].(float64); ok && v > 0 {
		r.cur.MCPTimeout = int(v)
	}
	if v, ok := patch["max_input_tokens"].(float64); ok && v > 0 {
		r.cur.MaxInputTokens = int(v)
	}
	if v, ok := patch["context_window"].(float64); ok && v > 0 {
		r.cur.MaxInputTokens = int(v) // legacy alias
	}
	if v, ok := patch["headroom"].(float64); ok && v > 0 {
		r.cur.Headroom = int(v)
	}
	if v, ok := patch["history_min_turns"].(float64); ok && v > 0 {
		r.cur.HistoryMinTurns = int(v)
	}
	if v, ok := patch["current_char"].(string); ok && v != "" {
		r.cur.CurrentChar = v
	}
	if v, ok := patch["user_name"].(string); ok && v != "" {
		r.cur.UserName = v
	}
	if v, ok := patch["ntfy_url"]; ok {
		if s, ok := v.(string); ok {
			r.cur.NtfyURL = s
		}
	}
	if v, ok := patch["ntfy_topic"]; ok {
		if s, ok := v.(string); ok {
			r.cur.NtfyTopic = s
		}
	}
	if v, ok := patch["paikka_url"]; ok {
		if s, ok := v.(string); ok {
			r.cur.PaikkaURL = strings.TrimSpace(s)
		}
	}
	if v, ok := patch["location_stale_min"].(float64); ok && v > 0 {
		r.cur.LocationStaleMin = int(v)
	}
	if v, ok := patch["location_enabled"].(bool); ok {
		r.cur.LocationEnabled = v
	}
	if v, ok := patch["user_timezone"].(string); ok && strings.TrimSpace(v) != "" {
		r.cur.UserTimezone = strings.TrimSpace(v)
	}
	if v, ok := patch["distill_enabled"].(bool); ok {
		r.cur.DistillEnabled = v
	}
	if v, ok := patch["distill_interval"].(float64); ok && v > 0 {
		r.cur.DistillInterval = int(v)
		r.cur.DistillLogInterval = int(v)
	}
	if v, ok := patch["distill_log_interval"].(float64); ok && v > 0 {
		r.cur.DistillLogInterval = int(v)
	}
	if v, ok := patch["distill_state_interval"].(float64); ok && v > 0 {
		r.cur.DistillStateInterval = int(v)
	}
	if v, ok := patch["distill_log_days"].(float64); ok && v > 0 {
		r.cur.DistillLogDays = int(v)
	}
	if v, ok := patch["distill_state_days"].(float64); ok && v > 0 {
		r.cur.DistillStateDays = int(v)
	}
	if v, ok := patch["distill_state_prompt"]; ok {
		if s, ok := v.(string); ok {
			r.cur.DistillStatePrompt = s
		}
	}
	if v, ok := patch["distill_log_prompt"]; ok {
		if s, ok := v.(string); ok {
			r.cur.DistillLogPrompt = s
		}
	}
	if v, ok := patch["distill_max_chars"].(float64); ok && v > 0 {
		r.cur.DistillMaxChars = int(v)
	}
	if v, ok := patch["distill_retain_days"].(float64); ok && v > 0 {
		r.cur.DistillRetainDays = int(v)
	}
	if v, ok := patch["distill_state_max_days"].(float64); ok && v > 0 {
		r.cur.DistillStateMaxDays = int(v)
	}
	if v, ok := patch["distill_max_log_per_day"].(float64); ok && v > 0 {
		r.cur.DistillMaxLogPerDay = int(v)
	}
	if v, ok := patch["distill_max_entry_chars"].(float64); ok && v > 0 {
		r.cur.DistillMaxEntryChars = int(v)
	}
	if v, ok := patch["distill_max_tokens"].(float64); ok && v > 0 {
		r.cur.DistillMaxTokens = int(v)
	}
	if v, ok := patch["distill_model"]; ok {
		if s, ok := v.(string); ok {
			r.cur.DistillModel = s
		}
	}
	if v, ok := patch["chat_model"]; ok {
		if s, ok := v.(string); ok {
			r.cur.ChatModel = strings.TrimSpace(s)
		}
	}
	if v, ok := patch["distill_prompt"]; ok {
		if s, ok := v.(string); ok {
			r.cur.DistillPrompt = s
		}
	}
	if v, ok := patch["distill_recent_logs"]; ok {
		if f, ok := v.(float64); ok && f >= 0 {
			r.cur.DistillRecentLogs = int(f)
		}
	}
	if v, ok := patch["distill_vectorize_enabled"].(bool); ok {
		r.cur.DistillVectorizeEnabled = v
	}
	if v, ok := patch["distill_vectorize_collection"]; ok {
		if s, ok := v.(string); ok {
			r.cur.DistillVectorizeCollection = strings.TrimSpace(s)
		}
	}
	if v, ok := patch["distill_tmp_keep"].(float64); ok && v > 0 {
		r.cur.DistillTmpKeep = int(v)
	}
	// Reitti (movement evidence for distillation). Independent switch: turning
	// this off restores the exact pre-Reitti behaviour and does not touch the
	// GT20 {{location}} feed.
	if v, ok := patch["reitti_enabled"].(bool); ok {
		r.cur.ReittiEnabled = v
	}
	if v, ok := patch["reitti_mcp_url"]; ok {
		if s, ok := v.(string); ok {
			r.cur.ReittiMCPURL = strings.TrimSpace(s)
		}
	}
	if v, ok := patch["reitti_timezone"]; ok {
		if s, ok := v.(string); ok {
			r.cur.ReittiTimezone = strings.TrimSpace(s)
		}
	}
	if v, ok := patch["reitti_window_hours"].(float64); ok && v > 0 {
		r.cur.ReittiWindowHours = int(v)
	}
	if v, ok := patch["reitti_timeout_sec"].(float64); ok && v > 0 {
		r.cur.ReittiTimeoutSec = int(v)
	}
	// context_sanitize: the web page sends {enabled:bool}. Decode it so a simple
	// toggle both enables and disables cleaning. Compile() fills the three
	// default categories when enabled with none listed.
	if v, ok := patch["context_sanitize"]; ok {
		if raw, err := json.Marshal(v); err == nil {
			var cfg sanitize.Config
			if json.Unmarshal(raw, &cfg) == nil {
				r.cur.ContextSanitize = &cfg
			}
		}
	}
	_ = settings.Save(root, r.cur) // best-effort; key stays usable in memory regardless
	return r.cur
}

func main() {
	port := flag.Int("port", 8888, "listen port")
	data := flag.String("data", "data", "data root (rclone this dir)")
	upstream := flag.String("upstream", "", "one-api base URL (overrides settings file)")
	apiKey := flag.String("apikey", "", "one-api key (overrides env ONEAPI_KEY / settings file)")
	adminUser := flag.String("admin-user", "", "login gate username (overrides env TAVERNLAB_ADMIN_USER / settings file; empty = auth disabled)")
	appToken := flag.String("app-token", "", "static Bearer token for the Flutter app (overrides env TAVERNLAB_APP_TOKEN)")
	flag.Parse()

	// Runtime settings: flags > env > data/settings.json > built-in defaults.
	file := settings.Load(*data)
	rt := &runtimeSettings{cur: file}
	if *upstream != "" {
		rt.setUpstream(*upstream)
	}
	if *apiKey != "" {
		rt.setAPIKey(*apiKey)
	} else if k := os.Getenv("ONEAPI_KEY"); k != "" {
		rt.setAPIKey(k)
	}

	// Login gate (server-side only: flags > env > settings file; the WebUI
	// can never set these). Password hash deliberately has no flag (ps-visible).
	auth := NewAuth(*data,
		firstNonEmpty(*adminUser, os.Getenv("TAVERNLAB_ADMIN_USER"), rt.get().AdminUser),
		firstNonEmpty(os.Getenv("TAVERNLAB_ADMIN_SHA256"), rt.get().AdminPasswordSHA256),
		rt.get().SessionDays,
		firstNonEmpty(*appToken, os.Getenv("TAVERNLAB_APP_TOKEN"), rt.get().AppToken),
	)

	cfg := Config{
		Port: *port, DataRoot: *data, Upstream: rt.get().Upstream,
		APIKey:         rt.get().APIKey,
		DefaultModules: engine.DefaultModules(),
		Ctx:            ctxFromSettings(rt.get()),
	}
	st := store.New(cfg.DataRoot)
	st.MigrateLegacyChats()
	client := &http.Client{Timeout: 10 * time.Minute}
	events = newHub()
	gates := newTurnGates()
	loadCalibration(cfg.DataRoot)
	// Startup self-check: warn early if the configured chat model no longer
	// exists upstream (renamed alias), rather than only on the first send.
	go refreshModelCheck(client, rt.get())

	mux := http.NewServeMux()

	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		writeJSON(w, map[string]any{"ok": true, "time": time.Now().Format(time.RFC3339), "upstream": s.Upstream, "key_set": s.APIKey != ""})
	})

	// Login gate bootstrap: /api/me tells the frontend whether auth is on;
	// /api/login issues a Bearer token, /api/logout revokes it.
	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"auth_enabled": auth.Enabled(), "ok": auth.Check(r), "user": auth.User()})
	})
	mux.HandleFunc("/api/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		if !auth.Enabled() {
			writeJSON(w, map[string]any{"ok": true, "auth": "disabled"})
			return
		}
		var in struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Remember bool   `json:"remember"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		if strings.TrimSpace(in.Username) != auth.User() || !auth.VerifyPassword(in.Password) {
			obs.Warn("login failed", map[string]any{"user": in.Username})
			w.WriteHeader(401)
			writeJSON(w, map[string]any{"ok": false, "error": "invalid credentials"})
			return
		}
		ttl := 24 * time.Hour
		if in.Remember {
			ttl = time.Duration(auth.sessionDays) * 24 * time.Hour
		}
		tok, exp := auth.sess.Issue(ttl)
		obs.Info("login ok", map[string]any{"user": auth.User()})
		writeJSON(w, map[string]any{"ok": true, "token": tok, "exp": exp.Format(time.RFC3339)})
	})
	mux.HandleFunc("/api/logout", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		auth.sess.Revoke(TokenFromRequest(r))
		writeJSON(w, map[string]any{"ok": true})
	})

	// Runtime logs (ring buffer) + live SSE stream, backed by internal/obs.
	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			limit := atoiDefault(r.URL.Query().Get("limit"), 200)
			writeJSON(w, map[string]any{"level": string(obs.GetLevel()), "entries": obs.Recent(limit)})
		case "PUT":
			b, _ := io.ReadAll(r.Body)
			var in struct {
				Level string `json:"level"`
			}
			_ = json.Unmarshal(b, &in)
			if in.Level != "" {
				obs.SetLevel(obs.Level(in.Level))
			}
			writeJSON(w, map[string]any{"ok": true, "level": string(obs.GetLevel())})
		default:
			http.Error(w, "method not allowed", 405)
		}
	})
	mux.HandleFunc("/api/logs/stream", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		ch, unsub := obs.Subscribe()
		defer unsub()
		_, _ = io.WriteString(w, ": connected\n\n")
		flusher.Flush()
		ctx := r.Context()
		keep := time.NewTicker(25 * time.Second)
		defer keep.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case e, ok := <-ch:
				if !ok {
					return
				}
				b, _ := json.Marshal(e)
				_, _ = fmt.Fprintf(w, "event: log\ndata: %s\n\n", b)
				flusher.Flush()
			case <-keep.C:
				_, _ = io.WriteString(w, ": ping\n\n")
				flusher.Flush()
			}
		}
	})

	// Runtime settings (data/settings.json, 0600, git-ignored).
	// GET masks the key; PUT merges, empty api_key = keep old.
	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			s := rt.get()
			writeJSON(w, map[string]any{
				"upstream": s.Upstream, "api_key_set": s.APIKey != "",
				"api_key_hint": settings.Mask(s.APIKey), "rerank_url": s.RerankURL,
				"rag_rerank_enabled":        s.RAGRerankEnabled,
				"rag_rerank_url":            s.RAGRerankURL,
				"rag_rerank_url_effective":  ragRerankURL(s),
				"rag_rerank_margin":         effectiveRAGRerankMargin(s),
				"rag_query_rewrite_enabled": s.RAGQueryRewriteEnabled,
				"rag_query_model":           ragQueryModel(s),
				"rag_route_probes":          s.RAGRouteProbes,
				"rag_route_probes_default":  defaultRouteProbes,
				"mcp_url":                   s.MCPURL, "mcp_collection": s.MCPCollection,
				"effective_mcp_collection": firstNonEmpty(recallCSV(cfg.DataRoot, s, s.CurrentChar), "(none)"),
				"collection_source":        profileSource(cfg.DataRoot, s.CurrentChar),
				"mcp_enabled":              s.MCPEnabled, "mcp_timeout": s.MCPTimeout,
				"max_input_tokens": s.MaxInputTokens, "headroom": s.Headroom, "history_min_turns": s.HistoryMinTurns,
				"current_char": s.CurrentChar, "user_name": s.UserName,
				"ntfy_url": s.NtfyURL, "ntfy_topic": s.NtfyTopic,
				"paikka_url": s.PaikkaURL, "location_stale_min": s.LocationStaleMin, "location_enabled": s.LocationEnabled,
				"user_timezone":   s.UserTimezone,
				"distill_enabled": s.DistillEnabled, "distill_interval": s.DistillInterval,
				"distill_log_interval": s.DistillLogInterval, "distill_state_interval": s.DistillStateInterval,
				"distill_log_days": s.DistillLogDays, "distill_state_days": s.DistillStateDays,
				"distill_max_chars": s.DistillMaxChars, "distill_retain_days": s.DistillRetainDays,
				"distill_state_max_days":  s.DistillStateMaxDays,
				"distill_max_log_per_day": s.DistillMaxLogPerDay, "distill_max_entry_chars": s.DistillMaxEntryChars,
				"distill_max_tokens": s.DistillMaxTokens,
				"distill_model":      s.DistillModel,
				"distill_prompt":     s.DistillPrompt, "distill_prompt_default": distill.DefaultPrompt,
				"distill_log_prompt": s.DistillLogPrompt, "distill_state_prompt": s.DistillStatePrompt,
				"distill_log_prompt_default": distill.DefaultLogPrompt, "distill_state_prompt_default": distill.DefaultStatePrompt,
				"distill_recent_logs":          s.DistillRecentLogs,
				"distill_vectorize_enabled":    s.DistillVectorizeEnabled,
				"distill_vectorize_collection": s.DistillVectorizeCollection, "distill_tmp_keep": s.DistillTmpKeep,
				"chat_model": s.ChatModel, "chat_model_default": "auto-chat",
				"reitti_enabled": s.ReittiEnabled, "reitti_mcp_url": s.ReittiMCPURL,
				"reitti_timezone": s.ReittiTimezone, "reitti_window_hours": s.ReittiWindowHours,
				"reitti_timeout_sec": s.ReittiTimeoutSec,
				"sanitize_enabled":   s.ContextSanitize != nil && s.ContextSanitize.Enabled,
				"estimate_scale":     engine.TextScale(),
				"auth_enabled":       auth.Enabled(), "admin_user": auth.User(),
			})
		case "PUT":
			b, _ := io.ReadAll(r.Body)
			var patch map[string]any
			if err := json.Unmarshal(b, &patch); err != nil {
				http.Error(w, "bad settings json", 400)
				return
			}
			s := rt.update(cfg.DataRoot, patch)
			// Only re-probe the upstream model list when something that can
			// change the answer did; the web autosaves other fields often.
			if _, a := patch["chat_model"]; a {
				refreshModelCheck(client, s)
			} else if _, b := patch["upstream"]; b {
				refreshModelCheck(client, s)
			} else if _, c := patch["api_key"]; c {
				refreshModelCheck(client, s)
			}
			writeJSON(w, map[string]any{"ok": true, "upstream": s.Upstream, "api_key_set": s.APIKey != "", "api_key_hint": settings.Mask(s.APIKey)})
		default:
			http.Error(w, "method not allowed", 405)
		}
	})

	// Collection list, proxied from rag-mcp-server (collection_info with an
	// empty id returns every collection as JSON) so the settings UI can offer
	// a picker instead of free-typing a case-sensitive id.
	mux.HandleFunc("/api/mcp/collections", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", 405)
			return
		}
		s := rt.get()
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		text, err := mcp.NewWithTimeout(firstNonEmpty(s.MCPURL, "http://192.168.10.2:8199"), 15*time.Second).
			CallTool(ctx, "collection_info", map[string]any{"collection_id": ""})
		if err != nil {
			http.Error(w, "mcp collections error: "+err.Error(), 502)
			return
		}
		if !json.Valid([]byte(text)) {
			http.Error(w, "mcp collections returned non-json", 502)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(text))
	})

	// Model list, proxied through the backend so the browser never sees the key.
	mux.HandleFunc("/api/models", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		req, err := http.NewRequest("GET", strings.TrimRight(s.Upstream, "/")+"/v1/models", nil)
		if err != nil {
			http.Error(w, "build models request failed", 500)
			return
		}
		if s.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+s.APIKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "upstream unreachable: "+err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		// Never relay an upstream 401 as our own 401 — the frontend would read
		// it as an expired session. Surface upstream failures as 502 instead.
		if resp.StatusCode >= 400 {
			obs.Warn("upstream models error", map[string]any{"status": resp.StatusCode, "body": excerpt(string(b), 200)})
			http.Error(w, "upstream models error: "+excerpt(string(b), 200), 502)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
	})

	// Chat-model health for the WebUI banner: probes /v1/models and reports
	// whether settings.chat_model is actually offered upstream.
	mux.HandleFunc("/api/model-status", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		refreshModelCheck(client, s)
		writeJSON(w, modelCheck.snapshot())
	})

	// Distilled Memory: current fact sheet + run-now trigger.
	mux.HandleFunc("/api/distilled", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		session := store.CleanSession(firstNonEmpty(r.URL.Query().Get("session"), s.CurrentChar, "main"))
		sheet := distill.Load(cfg.DataRoot, session)
		prof := profileFor(cfg.DataRoot, s, session)
		logPrompt := distillPromptLog(prof, s)
		statePrompt := distillPromptState(prof, s)
		logInterval := distillLogInterval(prof)
		stateInterval := distillStateInterval(prof)
		needLogTurns, freshLogTurns := 0, 0
		needStateTurns, freshStateTurns := 0, 0
		if prof.Distill.Enabled {
			if all, err := st.LoadAll(session); err == nil {
				meta := distill.LoadMeta(cfg.DataRoot, session)
				start := meta.LogLastIndex
				if start < 0 || start > len(all) {
					start = 0
				}
				freshLogTurns = countUserTurns(all[start:])
				if freshLogTurns < logInterval {
					needLogTurns = logInterval - freshLogTurns
				}
				start = meta.StateLastIndex
				if start < 0 || start > len(all) {
					start = 0
				}
				freshStateTurns = countUserTurns(all[start:])
				if freshStateTurns < stateInterval {
					needStateTurns = stateInterval - freshStateTurns
				}
			}
		}
		maxTokens := s.DistillMaxTokens
		if maxTokens <= 0 {
			maxTokens = distillMaxTokens
		}
		now := time.Now().In(loadTimeLocation(s.UserTimezone))
		stateDays := s.DistillStateDays
		if stateDays <= 0 {
			stateDays = 7
		}
		logDays := s.DistillLogDays
		if logDays <= 0 {
			logDays = 3
		}
		writeJSON(w, map[string]any{
			"session": session, "sheet": sheet, "sections": distill.Sections(cfg.DataRoot, session),
			"meta":         distill.LoadMeta(cfg.DataRoot, session),
			"state":        distill.StateForContext(cfg.DataRoot, session, stateDays, now),
			"days":         distill.DayCount(sheet),
			"enabled":      prof.Distill.Enabled,
			"interval":     prof.Distill.Interval, // legacy field
			"log_interval": logInterval, "state_interval": stateInterval,
			"log_days": logDays, "state_days": stateDays,
			"max_chars":       s.DistillMaxChars,
			"max_entry_chars": s.DistillMaxEntryChars,
			"max_tokens":      maxTokens,
			"recent_logs":     s.DistillRecentLogs,
			"model":           s.DistillModel,
			"prompt":          logPrompt, "default_prompt": distill.DefaultLogPrompt,
			"log_prompt": logPrompt, "log_prompt_default": distill.DefaultLogPrompt,
			"state_prompt": statePrompt, "state_prompt_default": distill.DefaultStatePrompt,
			"vectorize_enabled": s.DistillVectorizeEnabled,
			// The auto-vectorize target is the character's SINGLE write
			// collection; knowledge/recall collections are never written.
			"vectorize_collection": firstNonEmpty(writeCollection(cfg.DataRoot, s, session), "(none)"),
			"recall_collections":   prof.RAG.Collections,
			"write_collection":     prof.RAG.WriteCollection,
			"profile_source":       profileSource(cfg.DataRoot, session),
			"need_turns":           needLogTurns,
			"fresh_user_turns":     freshLogTurns,
			"need_log_turns":       needLogTurns,
			"fresh_log_turns":      freshLogTurns,
			"need_state_turns":     needStateTurns,
			"fresh_state_turns":    freshStateTurns,
		})
	})
	mux.HandleFunc("/api/distilled/run", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		var in struct {
			Session string `json:"session"`
			Mode    string `json:"mode"` // "" | "all" | "log" | "state"
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		s := rt.get()
		session := store.CleanSession(firstNonEmpty(in.Session, s.CurrentChar, "main"))
		var sheet string
		var err error
		switch strings.ToLower(strings.TrimSpace(in.Mode)) {
		case "log":
			sheet, err = runLogDistill(r.Context(), st, client, cfg.DataRoot, s, session, true)
		case "state":
			sheet, err = runStateDistill(r.Context(), st, client, cfg.DataRoot, s, session, true)
		default:
			sheet, err = runDistill(r.Context(), st, client, cfg.DataRoot, s, session, true)
		}
		if err != nil {
			obs.Warn("distill failed", map[string]any{"session": session, "mode": in.Mode, "error": err.Error()})
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "sheet": sheet})
	})
	mux.HandleFunc("/api/distilled/rebuild", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		var in struct {
			Session string `json:"session"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		s := rt.get()
		session := store.CleanSession(firstNonEmpty(in.Session, s.CurrentChar, "main"))
		all, err := st.LoadAll(session)
		if err != nil {
			http.Error(w, "load chat failed: "+err.Error(), 500)
			return
		}
		var sheets []string
		for _, m := range all {
			if m.Role == "distilled_memory" && strings.TrimSpace(m.Text) != "" {
				sheets = append(sheets, m.Text)
			}
		}
		if len(sheets) == 0 {
			writeJSON(w, map[string]any{"ok": false, "error": "no distilled_memory records to backfill"})
			return
		}
		// Also replay accepted audit deltas: a delta's LOG lines were evicted
		// by the old STATE-starved budget and never made it into the stored
		// snapshots, but data/audit/<id>-distill.json still holds them.
		ids, _ := distill.ListRunAudits(cfg.DataRoot)
		type timedSheet struct {
			time  string
			sheet string
		}
		var timed []timedSheet
		for _, m := range all {
			if m.Role == "distilled_memory" && strings.TrimSpace(m.Text) != "" {
				timed = append(timed, timedSheet{m.Time, m.Text})
			}
		}
		auditCount := 0
		for _, id := range ids {
			a, err := distill.LoadRunAudit(cfg.DataRoot, id)
			if err != nil || a.Outcome != "ok" || strings.TrimSpace(a.Delta) == "" {
				continue
			}
			if a.Session != "" && store.CleanSession(a.Session) != session {
				continue
			}
			timed = append(timed, timedSheet{a.Time, a.Delta})
			auditCount++
		}
		if len(sheets) == 0 && auditCount == 0 {
			writeJSON(w, map[string]any{"ok": false, "error": "no distilled_memory records to backfill"})
			return
		}
		sort.SliceStable(timed, func(i, j int) bool { return timed[i].time < timed[j].time })
		merged := make([]string, 0, len(timed))
		for _, t := range timed {
			merged = append(merged, t.sheet)
		}
		base := filepath.Join(cfg.DataRoot, "characters", store.CleanSession(session))
		if cur := distill.Load(cfg.DataRoot, session); cur != "" {
			_ = os.WriteFile(filepath.Join(base, "distilled.md.bak"), []byte(cur+"\n"), 0o644)
		}
		final, rstats := distill.RetainWithStats(distill.Rebuild(merged), distillRetainOpts(s))
		if err := distill.Save(cfg.DataRoot, session, final); err != nil {
			http.Error(w, "save failed: "+err.Error(), 500)
			return
		}
		obs.Info("distill rebuild", map[string]any{"session": session, "sheets": len(timed), "audits": auditCount, "days": distill.DayCount(final), "chars": len(final), "after": rstats.After, "evicted": rstats.Evicted})
		writeJSON(w, map[string]any{"ok": true, "sheets": len(timed), "audits": auditCount, "days": distill.DayCount(final), "sections": rstats.After, "evicted": rstats.Evicted, "sheet": final})
	})

	// Memory routing probe: POST {"query":"...","session":"..."} -> reranker
	// scores for each of the character's recall collections. Used by the
	// Memory page "Test route" box to tune probe sentences without sending a
	// chat turn. Always runs even if the routing switch is off.
	mux.HandleFunc("/api/memory/route", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var in struct {
			Query   string `json:"query"`
			Session string `json:"session"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		s := rt.get()
		session := store.CleanSession(firstNonEmpty(in.Session, s.CurrentChar, "main"))
		cols := profileFor(cfg.DataRoot, s, session).RAG.Collections
		query := strings.TrimSpace(in.Query)
		rinfo := map[string]any{"enabled": true, "query": query, "input_collections": cols, "used_collections": cols, "reason": "empty_query"}
		if query == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "empty query", "session": session, "collections": cols, "route": rinfo})
			return
		}
		if len(cols) == 0 {
			rinfo["reason"] = "no_collections"
			writeJSON(w, map[string]any{"ok": true, "session": session, "collections": cols, "route": rinfo})
			return
		}
		_, rinfo = routeRecallCollections(r.Context(), s, cols, query)
		writeJSON(w, map[string]any{"ok": true, "session": session, "collections": cols, "route": rinfo})
	})

	// Memory test probe: POST {"query":"..."} -> the raw MCP response, so the
	// Memory page shows exactly the bytes that would reach the prompt.
	mux.HandleFunc("/api/memory/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		var in struct {
			Query   string `json:"query"`
			Session string `json:"session"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		s := rt.get()
		session := store.CleanSession(firstNonEmpty(in.Session, s.CurrentChar, "main"))
		text, err := searchMCP(r.Context(), s, cfg.DataRoot, session, in.Query)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		// hits is a parsed view of the same text that gets injected, for the
		// card UI; text stays available so the page can fall back to the raw
		// payload when the format is not recognised.
		hits := parseMemoryHits(text)
		if hits == nil {
			hits = []memoryHit{}
		}
		writeJSON(w, map[string]any{
			"ok": true, "collection": firstNonEmpty(recallCSV(cfg.DataRoot, s, session), "(none)"),
			"session": session,
			"chars":   utf8.RuneCountInString(text), "text": text, "hits": hits,
		})
	})

	// Modules CRUD (file-backed): data/presets/modules.json. The GET also
	// returns the compiled catalog so the Prompts-IDE UI renders descriptions,
	// placeholders and defaults straight from the binary.
	modulesPath := filepath.Join(cfg.DataRoot, "presets", "modules.json")
	loadModules := func() []engine.Module {
		b, err := os.ReadFile(modulesPath)
		if err != nil {
			return normalizeModules(cfg.DefaultModules)
		}
		var ms []engine.Module
		if err := json.Unmarshal(b, &ms); err != nil {
			return normalizeModules(cfg.DefaultModules)
		}
		return normalizeModules(seedMissingKinds(migrateTimeAnchorTemplates(ms), cfg.DefaultModules))
	}
	mux.HandleFunc("/api/modules", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			writeJSON(w, map[string]any{"catalog": engine.Catalog(), "modules": loadModules()})
		case "PUT":
			b, _ := io.ReadAll(r.Body)
			var in struct {
				Modules []engine.Module `json:"modules"`
			}
			if err := json.Unmarshal(b, &in); err != nil {
				http.Error(w, "bad modules json", 400)
				return
			}
			_ = os.MkdirAll(filepath.Dir(modulesPath), 0o755)
			save, _ := json.MarshalIndent(in.Modules, "", "  ")
			_ = os.WriteFile(modulesPath, save, 0o644)
			writeJSON(w, map[string]any{"ok": true, "n": len(in.Modules)})
		default:
			http.Error(w, "method not allowed", 405)
		}
	})

	// Dry-run assemble: modules -> raw + per-module tokens + dropped. No LLM
	// call. The Audit page calls this to preview exactly what the model gets.
	mux.HandleFunc("/api/assemble", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Modules []engine.Module      `json:"modules"`
			Context engine.ContextConfig `json:"context"`
			Chat    []map[string]string  `json:"chat"`
			Session string               `json:"session"` // when set, full history slides server-side
		}
		b, _ := io.ReadAll(r.Body)
		if len(b) > 0 {
			_ = json.Unmarshal(b, &in)
		}
		modules := in.Modules
		if len(modules) == 0 {
			modules = loadModules()
		}
		ctx := in.Context
		if ctx.MaxInput <= 0 {
			ctx = ctxFromSettings(rt.get())
		}
		session := firstNonEmpty(in.Session, rt.get().CurrentChar, "main")
		turns := engineTurns(in.Chat)
		if in.Session != "" {
			if all, err := st.LoadAll(in.Session); err == nil {
				turns = chatToTurns(cfg.DataRoot, session, all)
			}
		}
		setWebSearchContent(modules, webSearchContent(session, userTurnCount(turns), webSearchKeepTurns(modules)))
		modules = renderModules(cfg.DataRoot, session, rt.get().UserName, modules)
		ragItems, memInfo, memErr := resolveMCP(r.Context(), rt.get(), cfg.DataRoot, session, turns)
		if memErr != nil {
			// Dry-run preview: keep rendering the prompt, but make the memory
			// failure visible in the preview's memory block.
			memInfo["error"] = memErr.Error()
		}
		res := engine.Assemble(engine.Input{Modules: modules, Cfg: ctx, Turns: turns, Lists: listInputs(modules, ragItems, cfg.DataRoot, session), Sanitize: sanitizeEngine(rt.get())})
		out := map[string]any{
			"messages": res.Messages, "modules": res.Modules, "total_tokens": res.TotalTok,
			"budget_tokens": res.BudgetTok, "window": res.Window, "headroom": res.Headroom, "overflow": res.Overflow,
			"dropped": res.Dropped, "prompt_text": res.PromptText,
			"memory": memInfo,
		}
		// Sanitize report is only non-nil when context_sanitize is enabled.
		if res.Sanitize != nil {
			out["sanitize"] = res.Sanitize
		}
		writeJSON(w, out)
	})

	// Chat completions: assemble then forward to one-api, save audit.
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		body, _ := io.ReadAll(r.Body)
		var in struct {
			Model     any                  `json:"model"`
			Messages  []map[string]any     `json:"messages"`
			Stream    bool                 `json:"stream"`
			Session   string               `json:"session"`
			Text      string               `json:"text"`   // new path: single fresh user message
			Images    []string             `json:"images"` // data URLs / raw base64 for the fresh message
			Modules   []engine.Module      `json:"modules"`
			Context   engine.ContextConfig `json:"context"`
			Chat      []map[string]string  `json:"chat"` // legacy: explicit turns (assemble/preview compat)
			MaxTokens int                  `json:"max_tokens"`
			// Regenerate drops the trailing assistant reply server-side and
			// re-runs the last user turn (no new user row is written). The
			// `/regenerate` command in the web UI drives this.
			Regenerate bool `json:"regenerate"`
			// WebSearch is set when the composer held a /web_search command:
			// the mode ("on"/"off") and the query to search, if any.
			WebSearch *webSearchRequest `json:"web_search"`
		}
		_ = json.Unmarshal(body, &in)
		modules := in.Modules
		if len(modules) == 0 {
			modules = loadModules()
		}
		ctx := in.Context
		if ctx.MaxInput <= 0 {
			ctx = ctxFromSettings(s)
		}
		session := store.CleanSession(firstNonEmpty(in.Session, s.CurrentChar, "main"))
		// New path: frontend sends only the fresh message; full context slides
		// server-side out of the (possibly thousands of turns) JSONL so the DOM
		// window size never affects what the model sees.
		turns := engineTurns(in.Chat)
		var upImages []string
		userText := strings.TrimSpace(in.Text)
		persisted := false
		if in.Regenerate {
			// Manual last-resort: drop the trailing assistant reply so it leaves
			// the context, then regenerate from the last user row (its stored
			// media is reloaded; no new user row is appended).
			lastUser, removedRows, hasUser, derr := st.DropTrailingAssistant(session)
			if derr != nil {
				obs.Warn("chat regenerate drop failed", map[string]any{"session": session, "error": derr.Error()})
				http.Error(w, "cannot roll back the previous reply: "+derr.Error(), 500)
				return
			}
			if !hasUser {
				http.Error(w, "no user message to regenerate", 400)
				return
			}
			upImages = loadMediaAsDataURLs(cfg.DataRoot, session, lastUser.Images)
			userText = lastUser.Text
			all, _ := st.LoadAll(session)
			turns = chatToTurns(cfg.DataRoot, session, all)
			persisted = true
			obs.Info("chat regenerate", map[string]any{
				"session": session, "user_id": lastUser.ID, "dropped": len(removedRows),
			})
		} else if userText != "" || len(in.Images) > 0 {
			// New path: the frontend sends only the fresh message. Images may
			// arrive with or without a caption (image-only is allowed).
			// P0: never silently drop images — surface decode failures loudly.
			paths, dataURLs, imgErr := saveImages(cfg.DataRoot, session, in.Images)
			if len(in.Images) > 0 && len(paths) == 0 && len(dataURLs) == 0 {
				obs.Warn("image save failed", map[string]any{"session": session, "error": imgErrString(imgErr)})
				http.Error(w, "image save failed: "+imgErrString(imgErr), 400)
				return
			}
			upImages = dataURLs
			msg, _ := st.AppendChat(session, "user", userText, paths...)
			events.publish(session, msg)
			all, _ := st.LoadAll(session)
			turns = chatToTurns(cfg.DataRoot, session, all)
			persisted = true
		} else if len(in.Messages) > 0 {
			// classic OpenAI path: convert caller messages to turns
			turns = rawToTurns(in.Messages)
		}
		// /web_search: search the web, and/or switch the web collection into
		// this character's recall set. The raw result is injected into the
		// web_search module for as many turns as that module asks for.
		var webInfo map[string]any
		if in.WebSearch != nil {
			cmd := websearch.Command{Mode: in.WebSearch.Mode, Query: in.WebSearch.Query}
			if cmd.Mode == "" {
				cmd.Mode = websearch.ModeOn
			}
			webInfo = handleWebSearchTurn(r.Context(), st, s, cfg.DataRoot, session, cmd, turns)
		}
		setWebSearchContent(modules, webSearchContent(session, userTurnCount(turns), webSearchKeepTurns(modules)))
		modules = renderModules(cfg.DataRoot, session, s.UserName, modules)
		model := in.Model
		if model == nil || model == "" {
			model = defaultChatModel(s)
		}
		setActiveModel(fmt.Sprint(model))
		ragItems, memInfo, memErr := resolveMCP(r.Context(), s, cfg.DataRoot, session, turns)
		if webInfo != nil {
			// Folded into the memory info so the audit shows what the
			// /web_search command did on this turn.
			memInfo["web_search"] = webInfo
		}
		if memErr != nil {
			// No fail-open: do not call the model on a turn whose memory recall
			// failed. Report the real error to the caller instead of silently
			// answering without the character's recalled knowledge.
			obs.Warn("memory recall failed; turn aborted", map[string]any{
				"path": "/v1/chat/completions", "session": session, "error": memErr.Error(),
			})
			writeMemoryError(w, memErr)
			return
		}
		res := engine.Assemble(engine.Input{Modules: modules, Cfg: ctx, Turns: turns, Lists: listInputs(modules, ragItems, cfg.DataRoot, session), Sanitize: sanitizeEngine(s)})

		// Build upstream body from assembled messages (attach fresh images).
		upMsgs := buildUpMessages(res.Messages, upImages)
		// No max_tokens ceiling for chat: let the model stop naturally (the
		// backend's KV window is the only physical limit). TavernLab only
		// manages the input side.
		upBody := streamUpBody(model, upMsgs, in.Stream, 0)
		auditID := time.Now().Format("20060102-150405.000")

		// Legacy path (no Text, no Images): user turn arrived inside in.Chat.
		if !persisted && userText == "" {
			if q := lastUserText(turns); q != "" {
				msg, _ := st.AppendChat(session, "user", q)
				events.publish(session, msg)
			}
		}

		if in.Stream {
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming unsupported", 500)
				return
			}
			status, rebuilt, usage := proxy.Forward(client, s.Upstream, s.APIKey, upBody, true, w, flusher)
			reply := strings.TrimSpace(rebuiltText(rebuilt))
			// No client-side cut retry. A cut is one-api's per-channel problem
			// now, and re-running the same body here relayed a SECOND reply onto
			// the same response — a streaming client then shows one turn answered
			// twice (DeskSpirit, which concatenates the stream, shows the text
			// doubled). The attempt is still audited (with one-api's own cut flag)
			// and logged, so the cut stays visible; `/regenerate` is the manual
			// last resort when a bad reply still gets through.
			rec := toAudit(auditID, model, res, upBody, rebuilt, usage, memInfo)
			if rm := respMap(rebuilt); rm != nil {
				if v, _ := rm["upstream_cut"].(bool); v {
					rec.Cut = true
				}
			}
			_ = st.SaveAudit(rec)
			logTurn("chat.stream", status, model, session, res, reply, memInfo, usagePromptTokens(usage))
			updateCalibration(cfg.DataRoot, fmt.Sprint(model), res.TotalTok, usagePromptTokens(usage))
			if reply != "" {
				msg, _ := st.AppendChat(session, "assistant", reply)
				events.publish(session, msg)
				publishNtfy(s, msg)
			}
			maybeDistill(st, client, cfg.DataRoot, s, session)
			return
		}
		status, respBody, usage := proxy.Forward(client, s.Upstream, s.APIKey, upBody, false, nil, nil)
		// No client-side cut retry (see the stream path above): report the single
		// attempt as it came back, and audit one-api's own cut flag if it is set.
		rec := toAudit(auditID, model, res, upBody, respBody, usage, memInfo)
		if rm := respMap(respBody); rm != nil {
			if v, _ := rm["upstream_cut"].(bool); v {
				rec.Cut = true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(respBody)
		_ = st.SaveAudit(rec)
		reply := strings.TrimSpace(replyText(respBody))
		logTurn("chat", status, model, session, res, reply, memInfo, usagePromptTokens(usage))
		updateCalibration(cfg.DataRoot, fmt.Sprint(model), res.TotalTok, usagePromptTokens(usage))
		if status >= 400 {
			obs.Warn("upstream error", map[string]any{"path": "/v1/chat/completions", "status": status, "body": excerpt(string(respBody), 300)})
		}
		if reply != "" {
			msg, _ := st.AppendChat(session, "assistant", reply)
			events.publish(session, msg)
			publishNtfy(s, msg)
		}
		maybeDistill(st, client, cfg.DataRoot, s, session)
	})

	// Expression classify: reply -> avatar label (rule + local reranker).
	// POST {"text":"...","rerank_url":"http://127.0.0.1:11437"}
	mux.HandleFunc("/api/expression/classify", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Text      string `json:"text"`
			RerankURL string `json:"rerank_url"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		if in.RerankURL == "" {
			in.RerankURL = "http://127.0.0.1:11437"
		}
		writeJSON(w, expression.Classify(client, in.RerankURL, in.Text))
	})

	// User avatar: data/user_avatar.<ext> (mirrors character avatars, but global
	// to the user, not per character). <img> uses ?token= like /chars/.
	// Note the trailing slash: the same handler serves ./raw (file bytes).
	mux.HandleFunc("/api/user/avatar/", func(w http.ResponseWriter, r *http.Request) {
		raw := strings.HasSuffix(r.URL.Path, "/raw")
		switch {
		case r.Method == "GET" && raw:
			name := userAvatarName(cfg.DataRoot)
			if name == "" {
				http.Error(w, "no avatar", 404)
				return
			}
			switch strings.ToLower(filepath.Ext(name)) {
			case ".png":
				w.Header().Set("Content-Type", "image/png")
			case ".jpg", ".jpeg":
				w.Header().Set("Content-Type", "image/jpeg")
			case ".gif":
				w.Header().Set("Content-Type", "image/gif")
			default:
				w.Header().Set("Content-Type", "image/webp")
			}
			http.ServeFile(w, r, filepath.Join(cfg.DataRoot, name))
		case r.Method == "GET":
			if name := userAvatarName(cfg.DataRoot); name != "" {
				writeJSON(w, map[string]any{"ok": true, "avatar_url": "/api/user/avatar/raw"})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "avatar_url": ""})
		case r.Method == "PUT":
			r.Body = http.MaxBytesReader(w, r.Body, 8<<20) // same cap as chat images
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, "need file field (max 8MB)", 400)
				return
			}
			f, h, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "need file field", 400)
				return
			}
			defer f.Close()
			fname := "user_avatar.webp"
			switch n := strings.ToLower(h.Filename); {
			case strings.HasSuffix(n, ".png"):
				fname = "user_avatar.png"
			case strings.HasSuffix(n, ".jpg") || strings.HasSuffix(n, ".jpeg"):
				fname = "user_avatar.jpg"
			case strings.HasSuffix(n, ".gif"):
				fname = "user_avatar.gif"
			}
			dst, err := os.Create(filepath.Join(cfg.DataRoot, fname))
			if err != nil && os.IsNotExist(err) {
				_ = os.MkdirAll(cfg.DataRoot, 0o755)
				dst, err = os.Create(filepath.Join(cfg.DataRoot, fname))
			}
			if err != nil {
				http.Error(w, "save failed", 500)
				return
			}
			defer dst.Close()
			if _, err := io.Copy(dst, f); err != nil {
				http.Error(w, "save failed", 500)
				return
			}
			for _, alt := range []string{"user_avatar.webp", "user_avatar.png", "user_avatar.jpg", "user_avatar.jpeg", "user_avatar.gif"} {
				if alt != fname {
					_ = os.Remove(filepath.Join(cfg.DataRoot, alt))
				}
			}
			obs.Info("user avatar saved", map[string]any{"file": fname})
			writeJSON(w, map[string]any{"ok": true, "avatar_url": "/api/user/avatar/raw"})
		case r.Method == "DELETE":
			for _, alt := range []string{"user_avatar.webp", "user_avatar.png", "user_avatar.jpg", "user_avatar.jpeg", "user_avatar.gif"} {
				_ = os.Remove(filepath.Join(cfg.DataRoot, alt))
			}
			writeJSON(w, map[string]any{"ok": true})
		default:
			http.Error(w, "method not allowed", 405)
		}
	})

	// Characters: list/create/detail/delete + card + avatar.
	// Self-contained layout: data/characters/<name>/{card.json,avatar.*,chat.jsonl,media/,archive/}
	mux.HandleFunc("/api/characters", func(w http.ResponseWriter, r *http.Request) {
		root := filepath.Join(cfg.DataRoot, "characters")
		switch r.Method {
		case "GET":
			// Default: orphan dirs (chat-only leftovers like legacy main/test)
			// are hidden unless ?all=1, so a real delete disappears from the
			// UI while their chat files stay on disk until archived/purged.
			// A card-less dir that still owns an avatar/meta (e.g. Leer乐儿
			// before its first edit) is a real character and stays visible.
			showAll := r.URL.Query().Get("all") == "1"
			es, _ := os.ReadDir(root)
			out := []map[string]any{}
			for _, e := range es {
				if !e.IsDir() {
					continue
				}
				base := filepath.Join(root, e.Name())
				card := loadCharCard(base)
				hasCard := hasCharCard(base)
				if isOrphanDir(base) && !showAll {
					continue
				}
				// Orphan chat still counts for the cleanup affordance.
				chatN := 0
				if b, err := os.Stat(filepath.Join(base, "chat.jsonl")); err == nil && !b.IsDir() {
					chatN = 1
				}
				out = append(out, map[string]any{
					"name":        e.Name(),
					"description": card.Description,
					"created":     card.Created,
					"avatar_url":  charAvatarURL(cfg.DataRoot, e.Name()),
					"avatar_px":   charAvatarPx(base),
					"has_card":    hasCard,
					"has_chat":    chatN == 1,
					"orphan":      isOrphanDir(base),
				})
			}
			writeJSON(w, map[string]any{"characters": out})
		case "POST":
			var in struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			}
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &in); err != nil {
				http.Error(w, "bad json", 400)
				return
			}
			name, ok := store.SafeCharName(in.Name)
			if !ok {
				http.Error(w, "invalid character name", 400)
				return
			}
			base := filepath.Join(root, name)
			// Reclaim: a directory may already exist from an avatar upload,
			// a chat turn, or a legacy migration long before a card was
			// written. Only a present card.json counts as "already exists";
			// otherwise adopt the orphan instead of 409ing the user.
			if hasCharCard(base) {
				http.Error(w, "character already exists", 409)
				return
			}
			if err := os.MkdirAll(base, 0o755); err != nil {
				http.Error(w, "create failed", 500)
				return
			}
			reclaimed := false
			if es, err := os.ReadDir(base); err == nil && len(es) > 0 {
				// Directory had content before the card landed.
				reclaimed = true
			}
			if err := saveCharCard(base, CharCard{Name: name, Description: in.Description, Created: time.Now().Format(time.RFC3339)}); err != nil {
				http.Error(w, "create failed", 500)
				return
			}
			// A brand-new character gets a concrete default profile (empty
			// recall, no write target, auto-distill on). A reclaimed legacy dir
			// keeps migrating from the old global setting on first read.
			if !reclaimed {
				_ = saveCharProfile(base, DefaultProfile())
			}
			writeJSON(w, map[string]any{"ok": true, "name": name, "reclaimed": reclaimed})
		default:
			http.Error(w, "method not allowed", 405)
		}
	})
	mux.HandleFunc("/api/characters/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/characters/")
		parts := strings.SplitN(rest, "/", 2)
		name := parts[0]
		if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
			http.Error(w, "bad name", 400)
			return
		}
		// Canonicalize so the API layer and the chat store (which always
		// goes through CleanSession) never address different directories.
		name = store.CleanSession(name)
		base := filepath.Join(cfg.DataRoot, "characters", name)
		sub := ""
		if len(parts) == 2 {
			sub = parts[1]
		}
		// "cleanup" is a collection-level action, not a character name.
		if name == "cleanup" && sub == "" {
			if r.Method == "GET" {
				es, _ := os.ReadDir(filepath.Join(cfg.DataRoot, "characters"))
				orphans := []map[string]any{}
				for _, e := range es {
					if !e.IsDir() {
						continue
					}
					b := filepath.Join(cfg.DataRoot, "characters", e.Name())
					if !isOrphanDir(b) {
						continue
					}
					chatN := 0
					if st, err := os.Stat(filepath.Join(b, "chat.jsonl")); err == nil && !st.IsDir() {
						chatN = 1
					}
					orphans = append(orphans, map[string]any{"name": e.Name(), "has_chat": chatN == 1})
				}
				writeJSON(w, map[string]any{"orphans": orphans})
				return
			}
			if r.Method == "POST" {
				// Archive orphan dirs under data/_trash/<ts>/ instead of
				// deleting: recoverable via shell/rclone, gone from the UI.
				es, _ := os.ReadDir(filepath.Join(cfg.DataRoot, "characters"))
				moved := []string{}
				trash := filepath.Join(cfg.DataRoot, "_trash", time.Now().Format("20060102-150405"))
				for _, e := range es {
					if !e.IsDir() {
						continue
					}
					b := filepath.Join(cfg.DataRoot, "characters", e.Name())
					if !isOrphanDir(b) {
						continue
					}
					_ = os.MkdirAll(trash, 0o755)
					if err := os.Rename(b, filepath.Join(trash, e.Name())); err == nil {
						moved = append(moved, e.Name())
						obs.Info("character orphan archived", map[string]any{"name": e.Name()})
					}
				}
				writeJSON(w, map[string]any{"ok": true, "archived": moved})
				return
			}
			http.Error(w, "method not allowed", 405)
			return
		}

		switch {
		case sub == "" && r.Method == "GET":
			card := loadCharCard(base)
			meta := loadCharMeta(base)
			prof := profileFor(cfg.DataRoot, rt.get(), name)
			writeJSON(w, map[string]any{
				"name": name, "description": card.Description, "created": card.Created,
				"avatar_url": charAvatarURL(cfg.DataRoot, name), "avatar_px": charAvatarPx(base),
				"expressions":              listExpressions(base),
				"mcp_collection":           meta["mcp_collection"],
				"profile":                  prof,
				"recall_collections":       prof.RAG.Collections,
				"write_collection":         prof.RAG.WriteCollection,
				"profile_source":           profileSource(cfg.DataRoot, name),
				"effective_mcp_collection": recallCSV(cfg.DataRoot, rt.get(), name),
			})
		case sub == "" && r.Method == "DELETE":
			// Default: keep chat data. ?chats=1 explicitly removes chat too.
			purge := r.URL.Query().Get("chats") == "1"
			if purge {
				_ = os.RemoveAll(base)
			} else {
				_ = os.Remove(filepath.Join(base, "card.json"))
				for _, a := range []string{"avatar.webp", "avatar.png", "avatar.jpg", "avatar.jpeg", "avatar.gif"} {
					_ = os.Remove(filepath.Join(base, a))
				}
			}
			// Never leave current_char pointing at a cardless/removed dir:
			// fall back to the first remaining card so the next turn cannot
			// write into a ghost session.
			if rt.get().CurrentChar == name {
				fallback := ""
				if es, _ := os.ReadDir(filepath.Join(cfg.DataRoot, "characters")); es != nil {
					for _, e := range es {
						if !e.IsDir() {
							continue
						}
						if hasCharCard(filepath.Join(cfg.DataRoot, "characters", e.Name())) {
							fallback = e.Name()
							break
						}
					}
				}
				if fallback == "" {
					fallback = "Leer乐儿"
				}
				rt.update(cfg.DataRoot, map[string]any{"current_char": fallback})
			}
			writeJSON(w, map[string]any{"ok": true, "chats_kept": !purge})
		case sub == "card" && r.Method == "PUT":
			var in struct {
				Description string `json:"description"`
			}
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &in); err != nil {
				http.Error(w, "bad json", 400)
				return
			}
			_ = os.MkdirAll(base, 0o755)
			card := loadCharCard(base)
			card.Name = name
			card.Description = in.Description
			if card.Created == "" {
				card.Created = time.Now().Format(time.RFC3339)
			}
			if err := saveCharCard(base, card); err != nil {
				http.Error(w, "save failed", 500)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "card": card})
		case sub == "avatar" && r.Method == "PUT":
			// multipart file=... or raw body; saved as avatar.<ext>.
			_ = os.MkdirAll(base, 0o755)
			var src io.Reader = r.Body
			fname := "avatar.webp"
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
				f, h, err := r.FormFile("file")
				if err != nil {
					http.Error(w, "need file field", 400)
					return
				}
				defer f.Close()
				src = f
				n := strings.ToLower(h.Filename)
				switch {
				case strings.HasSuffix(n, ".png"):
					fname = "avatar.png"
				case strings.HasSuffix(n, ".jpg") || strings.HasSuffix(n, ".jpeg"):
					fname = "avatar.jpg"
				case strings.HasSuffix(n, ".gif"):
					fname = "avatar.gif"
				}
			}
			dst, err := os.Create(filepath.Join(base, fname))
			if err != nil {
				http.Error(w, "save failed", 500)
				return
			}
			defer dst.Close()
			if _, err := io.Copy(dst, src); err != nil {
				http.Error(w, "save failed", 500)
				return
			}
			for _, alt := range []string{"avatar.webp", "avatar.png", "avatar.jpg", "avatar.jpeg", "avatar.gif"} {
				if alt != fname {
					_ = os.Remove(filepath.Join(base, alt))
				}
			}
			writeJSON(w, map[string]any{"ok": true, "avatar_url": "/chars/" + name + "/" + fname})
		case sub == "meta" && r.Method == "PUT":
			b, _ := io.ReadAll(r.Body)
			var meta map[string]any
			if err := json.Unmarshal(b, &meta); err != nil {
				http.Error(w, "bad meta json", 400)
				return
			}
			_ = os.MkdirAll(base, 0o755)
			cur := loadCharMeta(base)
			if v, ok := meta["avatar_px"].(float64); ok && v >= 24 && v <= 480 {
				cur["avatar_px"] = int(v)
			}
			// Per-character RAG binding: empty/missing clears the override so
			// the character follows the global mcp_collection again.
			if v, ok := meta["mcp_collection"]; ok {
				if s, ok := v.(string); ok {
					s = strings.TrimSpace(s)
					if s == "" {
						delete(cur, "mcp_collection")
					} else {
						cur["mcp_collection"] = s
					}
				}
			}
			mb, _ := json.MarshalIndent(cur, "", "  ")
			_ = os.WriteFile(filepath.Join(base, "meta.json"), mb, 0o644)
			writeJSON(w, map[string]any{"ok": true, "meta": cur})
		case sub == "profile" && r.Method == "GET":
			prof := profileFor(cfg.DataRoot, rt.get(), name)
			writeJSON(w, map[string]any{
				"ok": true, "name": name, "profile": prof,
				"recall_collections": prof.RAG.Collections,
				"write_collection":   prof.RAG.WriteCollection,
				"profile_source":     profileSource(cfg.DataRoot, name),
			})
		case sub == "profile" && r.Method == "PUT":
			b, _ := io.ReadAll(r.Body)
			var in struct {
				Collections     *[]string `json:"collections"`     // recall (multi)
				CollectionsCSV  *string   `json:"collections_csv"` // alt: CSV string
				WriteCollection *string   `json:"write_collection"`
				Enabled         *bool     `json:"enabled"`
				Interval        *int      `json:"interval"`
				Prompt          *string   `json:"prompt"`
				LogInterval     *int      `json:"log_interval"`
				StateInterval   *int      `json:"state_interval"`
				LogPrompt       *string   `json:"log_prompt"`
				StatePrompt     *string   `json:"state_prompt"`
			}
			if err := json.Unmarshal(b, &in); err != nil {
				http.Error(w, "bad profile json", 400)
				return
			}
			// Start from the resolved profile so a partial patch keeps current
			// values (and a legacy character becomes concrete on first edit).
			prof := profileFor(cfg.DataRoot, rt.get(), name)
			if in.Collections != nil {
				prof.RAG.Collections = cleanList(*in.Collections)
			}
			if in.CollectionsCSV != nil {
				prof.RAG.Collections = splitCSV(*in.CollectionsCSV)
			}
			if in.WriteCollection != nil {
				prof.RAG.WriteCollection = strings.TrimSpace(*in.WriteCollection)
			}
			if in.Enabled != nil {
				prof.Distill.Enabled = *in.Enabled
			}
			if in.Interval != nil && *in.Interval > 0 {
				prof.Distill.LogInterval = *in.Interval
				prof.Distill.Interval = *in.Interval
			}
			if in.Prompt != nil {
				prof.Distill.LogPrompt = *in.Prompt
				prof.Distill.Prompt = *in.Prompt
			}
			if in.LogInterval != nil && *in.LogInterval > 0 {
				prof.Distill.LogInterval = *in.LogInterval
			}
			if in.StateInterval != nil && *in.StateInterval > 0 {
				prof.Distill.StateInterval = *in.StateInterval
			}
			if in.LogPrompt != nil {
				prof.Distill.LogPrompt = *in.LogPrompt
				prof.Distill.Prompt = *in.LogPrompt
			}
			if in.StatePrompt != nil {
				prof.Distill.StatePrompt = *in.StatePrompt
			}
			if err := saveCharProfile(base, prof); err != nil {
				http.Error(w, "save failed", 500)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "profile": prof, "profile_source": "character"})
		default:
			http.Error(w, "not found", 404)
		}
	})
	// Static avatar/media only: chat.jsonl / card.json / archive stay private.
	mux.HandleFunc("/chars/", func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/chars/")
		if rel == "" || strings.Contains(rel, "..") {
			http.Error(w, "bad path", 400)
			return
		}
		switch strings.ToLower(filepath.Ext(rel)) {
		case ".webp", ".png", ".jpg", ".jpeg", ".gif":
		default:
			http.Error(w, "not found", 404)
			return
		}
		http.ServeFile(w, r, filepath.Join(cfg.DataRoot, "characters", filepath.FromSlash(rel)))
	})

	// Audit list + detail + replay.
	mux.HandleFunc("/api/audit", func(w http.ResponseWriter, r *http.Request) {
		ids, _ := st.ListAudits()
		writeJSON(w, map[string]any{"ids": ids})
	})
	// Compact overview rows for the Audit page's per-turn report table.
	mux.HandleFunc("/api/audit/recent", func(w http.ResponseWriter, r *http.Request) {
		ids, _ := st.ListAudits()
		limit := 12
		if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v <= 50 {
			limit = v
		}
		if len(ids) > limit {
			ids = ids[:limit]
		}
		rows := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			a, err := st.LoadAudit(id)
			if err != nil {
				continue
			}
			rows = append(rows, map[string]any{
				"id": a.ID, "time": a.Time, "model": a.Model, "finish": a.Finish,
				"window": a.Window, "headroom": a.Headroom, "budget_tokens": a.Budget, "total_tokens": a.TotalTok,
				"estimate_tokens": a.Estimate, "actual_tokens": a.Actual,
				"completion_tokens": a.Completion, "reasoning_chars": a.ReasoningChars,
				"reasoning_tokens": a.ReasoningTokens, "reasoning_reported": a.ReasoningReported,
				"max_tokens": a.MaxTokens, "overflow": a.Overflow,
				"dropped": a.Dropped, "memory": a.Memory,
				"modules": len(a.Modules), "cut_detected": a.Cut,
			})
		}
		writeJSON(w, map[string]any{"rows": rows})
	})
	// Distilled-memory audit: what the extractor was asked to do, with what
	// model/budget, and what the last run returned. Answers "what did the
	// system actually capture and send to the API?" without digging through
	// chat.jsonl or the process log.
	mux.HandleFunc("/api/audit/distilled", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		session := store.CleanSession(firstNonEmpty(r.URL.Query().Get("session"), s.CurrentChar, "main"))
		prof := profileFor(cfg.DataRoot, s, session)
		logInterval := distillLogInterval(prof)
		stateInterval := distillStateInterval(prof)
		maxTokens := s.DistillMaxTokens
		if maxTokens <= 0 {
			maxTokens = distillMaxTokens
		}
		meta := distill.LoadMeta(cfg.DataRoot, session)
		// Captured window: everything after the log cursor, bounded exactly
		// like a real run would bound it.
		freshMsgs, freshUsers := 0, 0
		if all, err := st.LoadAll(session); err == nil {
			start := meta.LogLastIndex
			if start < 0 || start > len(all) {
				start = 0
			}
			pending := all[start:]
			if len(pending) > distillInputMaxMsgs {
				pending = pending[len(pending)-distillInputMaxMsgs:]
			}
			freshMsgs = len(pending)
			for _, m := range pending {
				if m.Role == "user" {
					freshUsers++
				}
			}
		}
		logPrompt := distillPromptLog(prof, s)
		statePrompt := distillPromptState(prof, s)
		sheet := distill.Load(cfg.DataRoot, session)
		recent := make([]obs.Entry, 0, 16)
		for _, e := range obs.Recent(400) {
			if strings.HasPrefix(e.Msg, "distill ") {
				recent = append(recent, e)
			}
		}
		if len(recent) > 12 {
			recent = recent[len(recent)-12:]
		}
		ids, _ := distill.ListRunAudits(cfg.DataRoot)
		writeJSON(w, map[string]any{
			"session": session, "enabled": prof.Distill.Enabled,
			"interval":     logInterval, // legacy key
			"log_interval": logInterval, "state_interval": stateInterval,
			"model":      firstNonEmpty(s.DistillModel, defaultChatModel(s)),
			"max_tokens": maxTokens, "max_input_msgs": distillInputMaxMsgs,
			"max_chars": s.DistillMaxChars, "max_entry_chars": s.DistillMaxEntryChars,
			"retain_days": s.DistillRetainDays, "state_max_days": s.DistillStateMaxDays,
			"log_days": s.DistillLogDays, "state_days": s.DistillStateDays,
			"max_log_per_day": s.DistillMaxLogPerDay, "recent_logs": s.DistillRecentLogs,
			"vectorize_enabled":    s.DistillVectorizeEnabled,
			"vectorize_collection": firstNonEmpty(writeCollection(cfg.DataRoot, s, session), "(none)"),
			"prompt":               logPrompt, "default_prompt": distill.DefaultLogPrompt,
			"log_prompt": logPrompt, "log_prompt_default": distill.DefaultLogPrompt,
			"state_prompt": statePrompt, "state_prompt_default": distill.DefaultStatePrompt,
			"prompt_is_default": prof.Distill.LogPrompt == "",
			"meta":              meta,
			"fresh_msgs":        freshMsgs, "fresh_user_turns": freshUsers,
			"days": distill.DayCount(sheet), "sheet_chars": len([]rune(sheet)),
			"recent": recent, "ids": ids,
		})
	})
	mux.HandleFunc("/api/audit/distilled/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", 405)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/audit/distilled/")
		a, err := distill.LoadRunAudit(cfg.DataRoot, id)
		if err != nil {
			http.Error(w, "distill audit not found", 404)
			return
		}
		writeJSON(w, a)
	})
	mux.HandleFunc("/api/audit/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/audit/")
		if strings.HasSuffix(rest, "-distill") {
			http.Error(w, "use /api/audit/distilled/<id>", 400)
			return
		}
		if strings.HasSuffix(rest, "/replay") && r.Method == "POST" {
			id := strings.TrimSuffix(rest, "/replay")
			a, err := st.LoadAudit(id)
			if err != nil {
				http.Error(w, "audit not found", 404)
				return
			}
			// Optional body: {edit_blocks / edit_order} -> re-assemble only (no LLM).
			b, _ := io.ReadAll(r.Body)
			if len(b) == 0 {
				writeJSON(w, map[string]any{"audit": a, "note": "pass {raw_request} edits to re-assemble; replay with model via /v1/chat/completions"})
				return
			}
			var edit struct {
				Raw map[string]any `json:"raw_request"`
			}
			_ = json.Unmarshal(b, &edit)
			writeJSON(w, map[string]any{"audit": a, "edit_received": edit.Raw != nil})
			return
		}
		a, err := st.LoadAudit(rest)
		if err != nil {
			http.Error(w, "audit not found", 404)
			return
		}
		writeJSON(w, a)
	})

	// Chat history: GET /api/history?session=<char>&limit=10&before=0
	// Sliding window over data/characters/<char>/chat.jsonl (newest last).
	// `before` = messages already shown (for "load earlier").
	mux.HandleFunc("/api/history", func(w http.ResponseWriter, r *http.Request) {
		session := store.CleanSession(firstNonEmpty(r.URL.Query().Get("session"), rt.get().CurrentChar))
		// DELETE /api/history?session=<char>&id=<msgId>: remove one bubble
		// persistently (chat.jsonl rewrite, temp+rename). Powers the per-message
		// delete button in the WebUI; local-only bubbles have no id and are
		// removed DOM-side without calling this.
		if r.Method == http.MethodDelete {
			id := strings.TrimSpace(r.URL.Query().Get("id"))
			if id == "" {
				http.Error(w, "missing id", 400)
				return
			}
			ok, err := st.DeleteMessage(session, id)
			if err != nil {
				http.Error(w, "delete failed", 500)
				return
			}
			if !ok {
				http.Error(w, "message not found", 404)
				return
			}
			obs.Info("chat delete", map[string]any{"session": session, "id": id})
			writeJSON(w, map[string]any{"ok": true, "id": id})
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", 405)
			return
		}
		limit := atoiDefault(r.URL.Query().Get("limit"), 10)
		before := atoiDefault(r.URL.Query().Get("before"), 0)
		// Estimated payload size for the client's progress bar (bytes of the
		// whole chat.jsonl). Sent before the body so the app can show a
		// percentage / speed while the history streams in.
		w.Header().Set("X-History-Bytes", strconv.FormatInt(st.ChatSize(session), 10))
		if afterID := strings.TrimSpace(r.URL.Query().Get("after_id")); afterID != "" && before == 0 {
			msgs, total, ok, err := st.TailAfter(session, afterID)
			if err != nil {
				http.Error(w, "history read failed", 500)
				return
			}
			if !ok {
				msgs, total, err = st.Tail(session, limit, 0)
				if err != nil {
					http.Error(w, "history read failed", 500)
					return
				}
				writeJSON(w, map[string]any{"session": session, "total": total, "messages": msgs, "has_more": false, "incremental": false, "fallback": "after_id not found"})
				return
			}
			w.Header().Set("X-History-Total", strconv.Itoa(total))
			writeJSON(w, map[string]any{"session": session, "total": total, "messages": msgs, "has_more": false, "incremental": true})
			return
		}
		msgs, total, err := st.Tail(session, limit, before)
		if err != nil {
			http.Error(w, "history read failed", 500)
			return
		}
		w.Header().Set("X-History-Total", strconv.Itoa(total))
		writeJSON(w, map[string]any{"session": session, "total": total, "messages": msgs, "has_more": total-before-limit > 0})
	})

	// Phone GPS ingest (v0): POST /api/location {lat,lon,acc,provider,tst,batt}.
	// JSON in = JSONL stored under data/locations/ + data/location_latest.json.
	// Paikka reverse runs server-side so /api/logs captures ingest + geocode.
	// GET returns latest + cached geocode (debug).
	mux.HandleFunc("/api/location", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			var in LocationPoint
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &in); err != nil {
				http.Error(w, "bad location json", 400)
				return
			}
			if !validLatLon(in.Lat, in.Lon) {
				http.Error(w, "invalid lat/lon", 400)
				return
			}
			in.Tst = normTst(in.Tst)
			if in.Tst <= 0 {
				in.Tst = time.Now().Unix()
			}
			if in.Provider == "" {
				in.Provider = "unknown"
			}
			in.Received = time.Now().Format(time.RFC3339)
			if err := saveLocationPoint(cfg.DataRoot, in); err != nil {
				obs.Warn("location save failed", map[string]any{"error": err.Error()})
				http.Error(w, "save failed", 500)
				return
			}
			obs.Info("location ingest", map[string]any{
				"lat": in.Lat, "lon": in.Lon, "acc": in.Acc,
				"provider": in.Provider, "tst": in.Tst,
			})
			g := ensureGeocode(cfg.DataRoot, rt.get(), client, in)
			writeJSON(w, map[string]any{"ok": true, "place": g.Place, "hierarchy": g.Hierarchy})
		case "GET":
			p, ok := loadLocationLatest(cfg.DataRoot)
			if !ok {
				writeJSON(w, map[string]any{"ok": false})
				return
			}
			g, _ := loadLocationGeocode(cfg.DataRoot)
			writeJSON(w, map[string]any{"ok": true, "latest": p, "geocode": g, "render": renderLocationText(cfg.DataRoot, rt.get(), client, time.Now())})
		default:
			http.Error(w, "method not allowed", 405)
		}
	})

	// GT20 live points: recent raw reports for the GPS-Logger page.
	mux.HandleFunc("/api/location/points", func(w http.ResponseWriter, r *http.Request) {
		days, _ := strconv.Atoi(r.URL.Query().Get("days"))
		cap, _ := strconv.Atoi(r.URL.Query().Get("cap"))
		if cap <= 0 || cap > 500 {
			cap = 200
		}
		_ = days
		writeJSON(w, map[string]any{"ok": true, "points": loadRecentPoints(cfg.DataRoot, cap)})
	})

	// Stored + live Reitti movement narratives.
	mux.HandleFunc("/api/reitti/movements", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 50
		}
		writeJSON(w, map[string]any{"ok": true, "movements": loadReittiMovements(cfg.DataRoot, limit)})
	})
	mux.HandleFunc("/api/reitti/movement", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		if !s.ReittiEnabled || strings.TrimSpace(s.ReittiMCPURL) == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "reitti disabled"})
			return
		}
		rc := reitti.New(s.ReittiMCPURL, s.ReittiTimezone, time.Duration(s.ReittiTimeoutSec)*time.Second)
		since := r.URL.Query().Get("since")
		hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.ReittiTimeoutSec)*time.Second)
		defer cancel()
		text, err := rc.MovementWindow(ctx, since, hours)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "text": text, "since": since, "hours": hours})
	})

	// Live events: GET /api/events?session=<char> (SSE). Foreground clients
	// subscribe and receive every appended message in real time; the app's
	// sync button remains the fallback when the connection drops.
	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		session := store.CleanSession(firstNonEmpty(r.URL.Query().Get("session"), rt.get().CurrentChar, "main"))
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		_, _ = io.WriteString(w, ": connected\n\n")
		flusher.Flush()

		ch := events.subscribe(session)
		defer events.unsubscribe(session, ch)
		ctx := r.Context()
		keep := time.NewTicker(25 * time.Second)
		defer keep.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-ch:
				b, _ := json.Marshal(m)
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
				flusher.Flush()
			case <-keep.C:
				_, _ = io.WriteString(w, ": ping\n\n")
				flusher.Flush()
			}
		}
	})

	// Unified export (feeds the RAG pipeline directly): GET /api/export?session=<char>&user=RoyChong
	// &archives=1 also prepends every archived floor (full lifetime, for RAG).
	// Same builder as the auto vectorize files: raw timeline + current
	// distilled sheet + latest location, so the insurance file can rebuild the
	// collection if distilled output ever corrupts it.
	mux.HandleFunc("/api/export", func(w http.ResponseWriter, r *http.Request) {
		session := store.CleanSession(firstNonEmpty(r.URL.Query().Get("session"), rt.get().CurrentChar))
		userName := strings.TrimSpace(r.URL.Query().Get("user"))
		if userName == "" {
			userName = firstNonEmpty(rt.get().UserName, "user")
		}
		withArchives := r.URL.Query().Get("archives") == "1"
		var all []store.ChatMessage
		if withArchives {
			names, _ := st.ListArchives(session)
			for i := len(names) - 1; i >= 0; i-- { // oldest floor first
				if msgs, err := st.LoadArchive(session, names[i]); err == nil {
					all = append(all, msgs...)
				}
			}
		}
		cur, err := st.LoadAll(session)
		if err != nil {
			http.Error(w, "export read failed", 500)
			return
		}
		all = append(all, cur...)
		s := rt.get()
		md := vectorize.BuildFull(session, userName, all,
			distill.Load(cfg.DataRoot, session),
			renderLocationText(cfg.DataRoot, s, locationHTTP, time.Now()), withArchives)
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=\""+session+" (timeline).md\"")
		_, _ = w.Write([]byte(md))
	})

	// Archive ("new chat" in ST terms): POST /api/archive {"session":"..."}
	// Seals <char>/chat.jsonl into <char>/archive/<ts>.jsonl and starts fresh.
	mux.HandleFunc("/api/archive", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		var in struct {
			Session string `json:"session"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		name, err := st.Archive(firstNonEmpty(in.Session, rt.get().CurrentChar))
		if err != nil {
			http.Error(w, "archive failed: "+err.Error(), 500)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "archived": name})
	})

	// ---- Ollama shim for the TavernLab Flutter app (single floor) ----
	// The app speaks native Ollama API only: GET /api/tags, POST /api/chat,
	// POST /api/generate. Everything reuses the assemble+forward chain, so
	// Budget/MCP/Audit/JSONL all apply. Session is fixed to the single floor.
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		s := rt.get()
		ids := upstreamModelIDs(client, s.Upstream, s.APIKey)
		models := make([]map[string]any, 0, len(ids))
		now := time.Now().Format(time.RFC3339)
		for _, id := range ids {
			models = append(models, map[string]any{
				"name": id, "model": id, "modified_at": now,
				"size": 0, "digest": "-",
				"details": map[string]any{
					"parent_model": "", "format": "", "family": "tavernlab",
					"families":       []string{"tavernlab"},
					"parameter_size": "", "quantization_level": "",
				},
			})
		}
		if models == nil {
			models = []map[string]any{}
		}
		writeJSON(w, map[string]any{"models": models})
	})

	mux.HandleFunc("/api/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		s := rt.get()
		var in struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
			// Session pins this turn to a character package. The app sends one
			// turn per character queue, so a turn for A keeps generating while
			// the phone is viewing B (previously everything landed on
			// CurrentChar and the two histories cross-contaminated).
			Session string `json:"session"`
			// Regenerate re-runs the last user turn: the trailing assistant reply
			// is dropped server-side first (so the partial leaves the context),
			// then the turn is generated again. This is the manual last-resort
			// fallback when the automatic cut detection still lets a bad reply
			// through. No new user row is written.
			Regenerate bool `json:"regenerate"`
			// ClientMsgID is the phone's idempotency key. The app retries a turn
			// it is not sure landed, so the same id can arrive twice; the store
			// returns the original row instead of writing a second copy.
			ClientMsgID string `json:"client_msg_id"`
			// WebSearch is set when the composer held a /web_search command.
			WebSearch *webSearchRequest `json:"web_search"`
			Messages  []struct {
				Role    string   `json:"role"`
				Content string   `json:"content"`
				Images  []string `json:"images"`
			} `json:"messages"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		model := firstNonEmpty(in.Model, defaultChatModel(s))
		session := store.CleanSession(firstNonEmpty(in.Session, s.CurrentChar, "tavernlab"))
		// Reply-side idempotency: derive a stable id from the phone's turn key so
		// a retried turn that races the original generation persists exactly one
		// assistant row. The second append is a no-op and returns the first row;
		// we reuse its text and skip the duplicate SSE broadcast.
		replyID := assistantReplyID(in.ClientMsgID)
		saveReply := func(text string) string {
			if strings.TrimSpace(text) == "" {
				return text
			}
			msg, created, err := st.AppendChatIDCreated(session, replyID, "assistant", text)
			if err != nil {
				return text
			}
			if created {
				events.publish(session, msg)
			}
			return msg.Text
		}
		// Serialise retries of one turn (see turnGates): a retry that lands while
		// the original generation is still in flight waits here, and the
		// idempotency check below then replays the stored reply instead of
		// starting a second generation that streams a second answer to the phone.
		var gateKey string
		if in.ClientMsgID != "" && !in.Regenerate {
			gateKey = session + "\x00" + in.ClientMsgID
			if !gates.enter(r.Context(), gateKey) {
				return // caller hung up while waiting; nothing to generate
			}
			defer gates.leave(gateKey)
		}
		// The app mirrors the server: only the newest user message matters;
		// full context is slid server-side out of the character's JSONL.
		var upImages []string
		if in.Regenerate {
			// Manual last-resort: drop the trailing assistant reply so it leaves
			// the context, then regenerate from the last user row (its stored
			// media is reloaded; no new user row is appended).
			lastUser, removedRows, hasUser, derr := st.DropTrailingAssistant(session)
			if derr != nil {
				obs.Warn("app regenerate drop failed", map[string]any{"session": session, "error": derr.Error()})
				http.Error(w, "cannot roll back the previous reply: "+derr.Error(), 500)
				return
			}
			if !hasUser {
				http.Error(w, "no user message to regenerate", 400)
				return
			}
			upImages = loadMediaAsDataURLs(cfg.DataRoot, session, lastUser.Images)
			obs.Info("app regenerate", map[string]any{
				"session": session, "user_id": lastUser.ID, "dropped": len(removedRows),
			})
		} else {
			var freshText string
			var freshImages []string
			for i := len(in.Messages) - 1; i >= 0; i-- {
				// A fresh turn may carry text, images, or both (image-only sends
				// are valid: the user may just want the model to look at a picture).
				if in.Messages[i].Role == "user" &&
					(strings.TrimSpace(in.Messages[i].Content) != "" || len(in.Messages[i].Images) > 0) {
					freshText = in.Messages[i].Content
					freshImages = in.Messages[i].Images
					break
				}
			}
			hasFresh := strings.TrimSpace(freshText) != "" || len(freshImages) > 0
			// Idempotent retry: the phone resends a turn it never saw acknowledged.
			// A stored row means the request did land; regenerating here would
			// double-post the reply, so hand the existing one back instead.
			priorRow, priorReply, hasPrior, hasPriorReply :=
				st.FindTurn(session, in.ClientMsgID)
			if hasFresh {
				var savedPaths []string
				if hasPrior {
					upImages = loadMediaAsDataURLs(cfg.DataRoot, session, priorRow.Images)
					obs.Info("app turn retried", map[string]any{
						"session": session, "client_msg_id": in.ClientMsgID,
						"reply_exists": hasPriorReply,
					})
				} else {
					paths, dataURLs, imgErr := saveImages(cfg.DataRoot, session, freshImages)
					savedPaths = paths
					if len(freshImages) > 0 && len(paths) == 0 && len(dataURLs) == 0 {
						obs.Warn("app image save failed", map[string]any{"session": session, "error": imgErrString(imgErr)})
						http.Error(w, "image save failed: "+imgErrString(imgErr), 400)
						return
					}
					upImages = dataURLs
				}
				if !hasPrior {
					// A duplicate row would point at a second copy of the same photo,
					// so only append when the turn is genuinely new. savedPaths must
					// ride on the row or the app shows the image only from its local
					// optimistic bubble and loses it after a restart.
					msg, _ := st.AppendChatID(session, in.ClientMsgID, "user", strings.TrimSpace(freshText), savedPaths...)
					events.publish(session, msg)
				}
			}
			if hasPrior && hasPriorReply {
				writeOllamaReply(w, model, priorReply.Text, priorReply.ID, in.Stream)
				return
			}
		}
		all, _ := st.LoadAll(session)
		turns := chatToTurns(cfg.DataRoot, session, all)
		mods := loadModules()
		var webInfo map[string]any
		if in.WebSearch != nil {
			cmd := websearch.Command{Mode: in.WebSearch.Mode, Query: in.WebSearch.Query}
			if cmd.Mode == "" {
				cmd.Mode = websearch.ModeOn
			}
			webInfo = handleWebSearchTurn(r.Context(), st, s, cfg.DataRoot, session, cmd, turns)
		}
		setWebSearchContent(mods, webSearchContent(session, userTurnCount(turns), webSearchKeepTurns(mods)))
		modules := renderModules(cfg.DataRoot, session, s.UserName, mods)
		setActiveModel(model)
		ragItems, memInfo, memErr := resolveMCP(r.Context(), s, cfg.DataRoot, session, turns)
		if webInfo != nil {
			memInfo["web_search"] = webInfo
		}
		if memErr != nil {
			// No fail-open for the app/Ollama shim either: the turn fails
			// loudly (502 + the real error) so the app's outbox retries it
			// instead of painting a memory-less reply as a normal answer.
			obs.Warn("memory recall failed; turn aborted", map[string]any{
				"path": "/api/chat", "session": session, "error": memErr.Error(),
			})
			writeMemoryError(w, memErr)
			return
		}
		res := engine.Assemble(engine.Input{Modules: modules, Cfg: ctxFromSettings(s), Turns: turns, Lists: listInputs(modules, ragItems, cfg.DataRoot, session), Sanitize: sanitizeEngine(s)})
		upMsgs := buildUpMessages(res.Messages, upImages)
		upBody := streamUpBody(model, upMsgs, in.Stream, 0)
		auditID := time.Now().Format("20060102-150405.000")

		if !in.Stream {
			status, respBody, usage := proxy.Forward(client, s.Upstream, s.APIKey, upBody, false, nil, nil)
			reply := replyText(respBody)
			// No client-side cut retry (see /v1/chat/completions): generate once,
			// report it as it came back, and audit one-api's own cut flag.
			rec := toAudit(auditID, model, res, upBody, respBody, usage, memInfo)
			if rm := respMap(respBody); rm != nil {
				if v, _ := rm["upstream_cut"].(bool); v {
					rec.Cut = true
				}
			}
			_ = st.SaveAudit(rec)
			logTurn("app.request", status, model, session, res, reply, memInfo, usagePromptTokens(usage))
			updateCalibration(cfg.DataRoot, fmt.Sprint(model), res.TotalTok, usagePromptTokens(usage))
			if status >= 400 {
				obs.Warn("upstream error", map[string]any{"path": "/api/chat", "status": status, "body": excerpt(string(respBody), 300)})
			}
			reply = saveReply(reply)
			// The stored reply is all a waiting retry needs: release before the
			// (slow) distillation tail so it can replay instead of waiting on it.
			gates.leave(gateKey)
			maybeDistill(st, client, cfg.DataRoot, s, session)
			doneReason := replyFinish(respBody)
			if status >= 400 {
				doneReason = "error"
			} else if doneReason == "" {
				doneReason = "stop"
			}
			w.WriteHeader(status)
			writeJSON(w, map[string]any{
				"model": model, "created_at": time.Now().Format(time.RFC3339),
				"message":     map[string]any{"role": "assistant", "content": reply},
				"done_reason": doneReason, "done": true,
			})
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", 500)
			return
		}
		status, full, reasoning, usage, finish, cut := forwardOllamaStream(client, s.Upstream, s.APIKey, upBody, model, w, flusher)
		rebuiltBody := map[string]any{
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": full},
				"finish_reason": finish,
			}},
			"stream_rebuilt": true, "via": "ollama-shim",
		}
		if reasoning != "" {
			rebuiltBody["choices"].([]map[string]any)[0]["message"].(map[string]any)["reasoning_content"] = reasoning
		}
		if cut {
			rebuiltBody["upstream_cut"] = true
		}
		if finish == "error" {
			rebuiltBody["incomplete"] = true
		}
		rebuilt, _ := json.Marshal(rebuiltBody)
		// No silent cut retry. forwardOllamaStream has already written the
		// terminal error frame for a cut, so the client treats this attempt as
		// failed and retries on its own (idempotently — see turnGates). Retrying
		// here streamed a SECOND reply onto the same response: the client had
		// already given up on the first attempt, and anything that kept reading
		// saw one turn answered twice. The cut stays visible in the audit.
		rec := toAudit(auditID, model, res, upBody, rebuilt, usage, memInfo)
		if cut {
			rec.Cut = true
		}
		_ = st.SaveAudit(rec)
		logTurn("app.stream", status, model, session, res, strings.TrimSpace(full), memInfo, usagePromptTokens(usage))
		updateCalibration(cfg.DataRoot, fmt.Sprint(model), res.TotalTok, usagePromptTokens(usage))
		full = saveReply(full)
		// Release before the (slow) distillation tail: a waiting retry only
		// needs the stored reply, so it should not queue behind distillation.
		gates.leave(gateKey)
		maybeDistill(st, client, cfg.DataRoot, s, session)
	})

	// POST /api/generate {"model":"...","prompt":"..."} -> {"response":title,"done":true}
	// Powers the app's AI chat titles. Fail-open: stub title from prompt head.
	mux.HandleFunc("/api/generate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		s := rt.get()
		var in struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		model := firstNonEmpty(in.Model, defaultChatModel(s))
		title := stubTitle(in.Prompt)
		upBody, _ := json.Marshal(map[string]any{
			"model": model, "max_tokens": 256,
			"messages": []map[string]any{{"role": "user", "content": in.Prompt}},
		})
		if _, respBody, _ := proxy.Forward(client, s.Upstream, s.APIKey, upBody, false, nil, nil); len(respBody) > 0 {
			if t := strings.TrimSpace(replyText(respBody)); t != "" {
				title = firstLine(t, 60)
			}
		}
		writeJSON(w, map[string]any{
			"model": model, "created_at": time.Now().Format(time.RFC3339),
			"response": title, "done": true,
		})
	})

	// Wallpaper listing: folders under the local wallpaper/ dir, each folder
	// holding image variants (often different resolutions). Local-only, read
	// from disk at runtime (not baked into the binary).
	mux.HandleFunc("/api/wallpapers", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return
		}
		listWallpapers(w, "wallpaper")
	})
	// Serve a wallpaper image from disk: /wallpaper/<folder>/<file>
	mux.HandleFunc("/wallpaper/", func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/wallpaper/")
		if rel == "" || rel == "/" {
			http.Error(w, "missing path", 400)
			return
		}
		clean := filepath.Clean("/" + rel)            // strip any leading /
		full := filepath.Join("wallpaper", clean[1:]) // re-root under wallpaper/
		base := filepath.Clean("wallpaper")
		if !(strings.HasPrefix(full, base+string(filepath.Separator)) || full == base) {
			http.Error(w, "bad path", 400)
			return
		}
		http.ServeFile(w, r, full)
	})

	// Static frontend. no-cache: the embedded assets have zero modtime, so
	// without this a browser may serve a stale app.js after an upgrade.
	sub, _ := fs.Sub(webFS, "web")
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, must-revalidate")
		fileServer.ServeHTTP(w, r)
	}))

	addr := fmt.Sprintf("0.0.0.0:%d", cfg.Port)
	obs.Info("tavernlab listening", map[string]any{"addr": addr, "upstream": cfg.Upstream, "data": cfg.DataRoot, "auth_enabled": auth.Enabled()})
	log.Printf("tavernlab listening on %s (upstream=%s data=%s)", addr, cfg.Upstream, cfg.DataRoot)
	if auth.Enabled() {
		log.Printf("auth gate enabled (user=%s session_days=%d app_token_set=%v)", auth.User(), auth.sessionDays, auth.appToken != "")
	}
	log.Fatal(http.ListenAndServe(addr, obs.Middleware(authGate(auth, mux))))
}

// authGate enforces the optional login gate. The static frontend stays public
// so the login page can load; everything under /api/, /v1/ and /chars/ needs
// a credential except the bootstrap endpoints.
func authGate(a *Auth, next http.Handler) http.Handler {
	open := map[string]bool{
		"/api/health": true, "/api/login": true, "/api/logout": true, "/api/me": true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		gated := strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/chars/")
		if gated && !open[p] && !a.Check(r) {
			w.Header().Set("Content-Type", "application/json")
			// Marks a genuine gate rejection so the frontend can tell it apart
			// from a proxied upstream 401 (e.g. /api/models) and only pop the
			// login overlay for the former.
			w.Header().Set("X-Auth-Required", "1")
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// listWallpapers enumerates folders under dir and returns each folder's image
// files. A missing dir yields an empty list (the settings grid shows "none").
func listWallpapers(w http.ResponseWriter, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		writeJSON(w, map[string]any{"wallpapers": []any{}})
		return
	}
	type wp struct {
		Name  string   `json:"name"`
		Files []string `json:"files"`
	}
	var out []wp
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var imgs []string
		for _, f := range files {
			if !f.IsDir() && isImageFile(f.Name()) {
				imgs = append(imgs, f.Name())
			}
		}
		if len(imgs) == 0 {
			continue
		}
		sort.Strings(imgs)
		out = append(out, wp{Name: e.Name(), Files: imgs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if out == nil {
		out = []wp{}
	}
	writeJSON(w, map[string]any{"wallpapers": out})
}

func isImageFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif":
		return true
	}
	return false
}

// injectChat renders {{chat_history}} into the chat module from simple turns.
// Deprecated: chat history is now passed as structured turns to the engine,
// but kept for the classic /v1 messages path.
func injectChat(modules []engine.Module, chat []map[string]string) []engine.Module {
	if len(chat) == 0 {
		return modules
	}
	var sb strings.Builder
	for _, m := range chat {
		sb.WriteString(m["role"] + ": " + m["content"] + "\n")
	}
	out := make([]engine.Module, len(modules))
	copy(out, modules)
	for i := range out {
		if out[i].Kind == engine.KindChat {
			out[i].Content = strings.ReplaceAll(out[i].Template, "{{chat_history}}", sb.String())
			if out[i].Content == out[i].Template {
				out[i].Content = sb.String()
			}
		}
	}
	return out
}

func toAudit(id string, model any, res engine.AssembleResult, upBody, respBody []byte, usage map[string]any, mem map[string]any) store.Audit {
	var raw map[string]any
	_ = json.Unmarshal(upBody, &raw)
	var resp map[string]any
	_ = json.Unmarshal(respBody, &resp)
	reply := ""
	finish := ""
	streamErr := ""
	if resp != nil {
		if ch, ok := resp["choices"].([]any); ok && len(ch) > 0 {
			if m, ok := ch[0].(map[string]any); ok {
				if msg, ok := m["message"].(map[string]any); ok {
					reply, _ = msg["content"].(string)
				}
				finish, _ = m["finish_reason"].(string)
			}
		}
		streamErr, _ = resp["stream_error"].(string)
	}
	reasoning := replyReasoning(respBody)
	cut := false
	if resp != nil {
		if v, ok := resp["upstream_cut"].(bool); ok && v {
			cut = true
		}
	}
	var transport map[string]any
	if resp != nil {
		if tm, ok := resp["transport"].(map[string]any); ok {
			transport = tm
		}
	} // A cut stream must never be recorded as a clean stop.
	if streamErr != "" || resp["incomplete"] == true {
		finish = "error"
	}
	mName := "default"
	if s, ok := model.(string); ok && s != "" {
		mName = s
	}
	rows := make([]store.ModuleRow, 0, len(res.Modules))
	for _, b := range res.Modules {
		rows = append(rows, store.ModuleRow{ID: b.ID, Role: b.Role, Order: b.Order, Level: b.Level, Tokens: b.Tokens, Cut: b.Truncated, Evicted: b.Evicted, Note: b.DroppedNote})
	}
	actual := 0
	completion := 0
	if usage != nil {
		if v, ok := usage["prompt_tokens"].(float64); ok {
			actual = int(v)
		}
		if v, ok := usage["completion_tokens"].(float64); ok {
			completion = int(v)
		}
	}
	maxTok := 0
	if raw != nil {
		if v, ok := raw["max_tokens"].(float64); ok {
			maxTok = int(v)
		}
	}
	imgCount := 0
	if raw != nil {
		if msgs, ok := raw["messages"].([]any); ok {
			for _, mm := range msgs {
				if mp, ok := mm.(map[string]any); ok {
					if parts, ok := mp["content"].([]any); ok {
						for _, p := range parts {
							if pm, ok := p.(map[string]any); ok && pm["type"] == "image_url" {
								imgCount++
							}
						}
					}
				}
			}
		}
	}
	// Round-trip the sanitize report through JSON so we never import engine
	// into store (which would risk an import cycle). Nil unless enabled.
	var san map[string]any
	if res.Sanitize != nil {
		if b, err := json.Marshal(res.Sanitize); err == nil {
			_ = json.Unmarshal(b, &san)
		}
	}
	reasoningTokens, reasoningReported := usageReasoningTokens(usage)
	return store.Audit{
		ID: id, Time: time.Now().Format(time.RFC3339), Model: mName,
		Window: res.Window, Headroom: res.Headroom, Overflow: res.Overflow,
		Budget: res.BudgetTok, TotalTok: res.TotalTok, Estimate: res.TotalTok, Actual: actual,
		Completion: completion, Finish: finish, StreamError: streamErr, Cut: cut, Transport: transport,
		MaxTokens: maxTok, ImageCount: imgCount,
		Modules: rows,
		Dropped: res.Dropped, Raw: raw, ReplyText: reply, Upstream: usage,
		ReasoningText: capRunes(reasoning, 30000), ReasoningChars: len([]rune(reasoning)),
		ReasoningTokens: reasoningTokens, ReasoningReported: reasoningReported,
		Memory:     mem,
		PromptText: res.PromptText, Sanitize: san,
	}
}

// usageReasoningTokens reads the provider-reported thinking-token count when
// present (OpenAI-style completion_tokens_details.reasoning_tokens, or a flat
// reasoning_tokens field). reported=false means the channel did not expose it;
// it does NOT mean zero.
func usageReasoningTokens(usage map[string]any) (int, bool) {
	if usage == nil {
		return 0, false
	}
	if d, ok := usage["completion_tokens_details"].(map[string]any); ok {
		if v, ok := d["reasoning_tokens"].(float64); ok {
			return int(v), true
		}
	}
	if v, ok := usage["reasoning_tokens"].(float64); ok {
		return int(v), true
	}
	return 0, false
}

// firstNonEmpty picks the first non-blank string (for UI fallbacks).
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// defaultChatModel is the model alias used when a client omits one. one-api is
// the source of truth for aliases and they do get renamed, so this must never
// be a hardcoded literal in a handler: everything reads settings.chat_model
// (default "auto-chat") instead.
func defaultChatModel(s settings.Settings) string {
	return firstNonEmpty(s.ChatModel, "auto-chat")
}

// loadCharMeta reads data/characters/<name>/meta.json ({} when absent).
func loadCharMeta(base string) map[string]any {
	meta := map[string]any{}
	b, err := os.ReadFile(filepath.Join(base, "meta.json"))
	if err != nil {
		return meta
	}
	_ = json.Unmarshal(b, &meta)
	if meta == nil {
		meta = map[string]any{}
	}
	return meta
}

// chatToTurns maps stored rows to engine turns. Assistant content is passed
// through verbatim (no name prefix) — prefixing used to teach the model to
// emit "角色名: " in its own replies; attribution for export comes from
// timelineMD instead, which reads the JSONL directly.
//
// Only the newest user turn's images are actually attached upstream (see
// buildUpMessages), so only that turn carries ImageTokens. Counting older
// images used to inflate the estimate and shrink the sliding window for a
// payload that was never sent.
func chatToTurns(root, session string, msgs []store.ChatMessage) []engine.Message {
	turns := make([]engine.Message, 0, len(msgs))
	lastUser := -1
	var lastImgs []string
	for _, m := range msgs {
		role := m.Role
		if role != "user" && role != "assistant" && role != "system" {
			continue // e.g. distilled_memory: recorded in JSONL, injected as a block
		}
		turns = append(turns, engine.Message{Role: role, Content: m.Text})
		if role == "user" {
			lastUser = len(turns) - 1
			lastImgs = m.Images
		}
	}
	if lastUser >= 0 && len(lastImgs) > 0 {
		turns[lastUser].ImageTokens = imageTokensForMedia(root, session, lastImgs)
	}
	return turns
}

// defaultImageTokens is the conservative per-image fallback when a stored file
// is missing or its dimensions cannot be decoded.
const defaultImageTokens = 1024

// geminiImageTokens approximates Gemini's image tokenisation: <=384px costs a
// flat 258; larger images are cropped into 768x768 tiles, 258 tokens each.
func geminiImageTokens(w, h int) int {
	if w <= 0 || h <= 0 {
		return defaultImageTokens
	}
	if w <= 384 && h <= 384 {
		return 258
	}
	tiles := ((w + 767) / 768) * ((h + 767) / 768)
	if tiles < 1 {
		tiles = 1
	}
	return 258 * tiles
}

// imageTokensForMedia sums the estimated token cost of a message's stored
// images. Only the image header is read (image.DecodeConfig), so this stays
// cheap even when called for every historical turn on each request.
func imageTokensForMedia(root, session string, rel []string) int {
	if len(rel) == 0 {
		return 0
	}
	base := filepath.Join(root, "characters", store.CleanSession(session))
	total := 0
	for _, r := range rel {
		cfg, err := decodeImageConfig(filepath.Join(base, r))
		if err != nil {
			total += defaultImageTokens
			continue
		}
		total += geminiImageTokens(cfg.Width, cfg.Height)
	}
	return total
}

func decodeImageConfig(path string) (image.Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return image.Config{}, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	return cfg, err
}

// engineTurns converts legacy {"role","content"} maps to engine turns.
func engineTurns(chat []map[string]string) []engine.Message {
	turns := make([]engine.Message, 0, len(chat))
	for _, m := range chat {
		role := m["role"]
		if role != "user" && role != "assistant" && role != "system" {
			role = "user"
		}
		turns = append(turns, engine.Message{Role: role, Content: m["content"]})
	}
	return turns
}

// rawToTurns converts classic OpenAI messages to engine turns.
func rawToTurns(msgs []map[string]any) []engine.Message {
	turns := make([]engine.Message, 0, len(msgs))
	for _, m := range msgs {
		role, _ := m["role"].(string)
		if role != "user" && role != "assistant" && role != "system" {
			role = "user"
		}
		content, _ := m["content"].(string)
		turns = append(turns, engine.Message{Role: role, Content: content})
	}
	return turns
}

// buildUpMessages converts assembled messages to OpenAI maps and attaches
// image data URLs to the final user message (multimodal content parts).
func buildUpMessages(msgs []engine.Message, imageDataURLs []string) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, map[string]any{"role": m.Role, "content": m.Content})
	}
	if len(imageDataURLs) == 0 {
		return out
	}
	for i := len(out) - 1; i >= 0; i-- {
		if out[i]["role"] != "user" {
			continue
		}
		parts := []map[string]any{{"type": "text", "text": out[i]["content"]}}
		for _, u := range imageDataURLs {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
		}
		out[i]["content"] = parts
		break
	}
	return out
}

// loadMediaAsDataURLs re-reads already-stored media and rebuilds the data URLs
// the upstream wants. Used when a retried turn must be regenerated: the photos
// are on disk from the first attempt, so there is no need to accept them again.
func loadMediaAsDataURLs(root, session string, rel []string) []string {
	if len(rel) == 0 {
		return nil
	}
	base := filepath.Join(root, "characters", store.CleanSession(session))
	out := make([]string, 0, len(rel))
	for _, r := range rel {
		if r == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(r)))
		if err != nil || len(b) == 0 {
			continue
		}
		mime := sniffImageMime(b)
		out = append(out, "data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(b))
	}
	return out
}

// writeOllamaReply answers a retried turn from stored truth. It emits the same
// NDJSON shape as a real streaming reply (one content chunk plus the done
// marker) so the client renders it through exactly one code path.
func writeOllamaReply(w http.ResponseWriter, model, text, id string, stream bool) {
	created := time.Now().Format(time.RFC3339)
	if !stream {
		writeJSON(w, map[string]any{
			"model": model, "created_at": created, "message": map[string]any{
				"role": "assistant", "content": text,
			}, "done_reason": "stop", "done": true, "deduped": true,
		})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	_ = enc.Encode(map[string]any{
		"model": model, "created_at": created, "message": map[string]any{
			"role": "assistant", "content": text,
		}, "done": false,
	})
	_ = enc.Encode(map[string]any{
		"model": model, "created_at": created, "message": map[string]any{
			"role": "assistant", "content": "",
		}, "done_reason": "stop", "done": true, "deduped": true,
	})
	flusher.Flush()
}

// saveImages persists base64/data-URL images under the character package and
// returns package-relative paths plus normalised data URLs for the upstream.
func saveImages(root, session string, imgs []string) (paths, dataURLs []string, err error) {
	if len(imgs) == 0 {
		return nil, nil, nil
	}
	st := store.New(root)
	for _, raw := range imgs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		mime := ""
		b64 := raw
		if strings.HasPrefix(raw, "data:") {
			if i := strings.Index(raw, ";base64,"); i >= 0 {
				mime = raw[5:i]
				b64 = raw[i+8:]
			} else if i := strings.Index(raw, ","); i >= 0 {
				mime = raw[5:i]
				b64 = raw[i+1:]
			}
		}
		data, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if decErr != nil {
			continue
		}
		// No declared mime (raw base64): sniff magic bytes so JPEG/WebP/GIF
		// aren't silently mislabeled as PNG.
		if mime == "" {
			mime = sniffImageMime(data)
		}
		ext := "png"
		if j := strings.Index(mime, "/"); j >= 0 {
			ext = mime[j+1:]
		}
		if ext == "jpeg" {
			ext = "jpg"
		}
		p, werr := st.SaveMedia(session, ext, data)
		if werr != nil {
			continue
		}
		paths = append(paths, p)
		dataURLs = append(dataURLs, "data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(data))
	}
	return paths, dataURLs, nil
}

// sniffImageMime returns an image mime from magic bytes, defaulting to PNG.
func sniffImageMime(data []byte) string {
	if ct := http.DetectContentType(data); strings.HasPrefix(ct, "image/") {
		return ct
	}
	return "image/png"
}

func imgErrString(err error) string {
	if err == nil {
		return "empty image or decode failure (too large / not an image / corrupt base64)"
	}
	return err.Error()
}

// timelineMD renders stored rows in raw_chat_timeline_process.py timeline
// shape: "# A & B Chat: YYYY-MM-DD ~ YYYY-MM-DD" + "**Name** [ts]: text".
func timelineMD(session, userName string, msgs []store.ChatMessage) string {
	speakers := map[string]bool{}
	label := func(role string) string {
		if role == "assistant" {
			return session
		}
		return userName
	}
	for _, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			continue // distilled_memory rows are memory, not dialogue
		}
		speakers[label(m.Role)] = true
	}
	names := make([]string, 0, len(speakers))
	for n := range speakers {
		names = append(names, n)
	}
	sort.Strings(names)
	span := func(t string) string {
		if ts, err := time.Parse(time.RFC3339, t); err == nil {
			return ts.Format("2006-01-02 15:04")
		}
		return t
	}
	var sb strings.Builder
	if len(msgs) > 0 {
		start := span(msgs[0].Time)[:10]
		end := span(msgs[len(msgs)-1].Time)[:10]
		sb.WriteString("# " + strings.Join(names, " & ") + " Chat: " + start + " ~ " + end + "\n")
	} else {
		sb.WriteString("# " + session + " Chat: (empty)\n")
	}
	for _, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		sb.WriteString("\n**" + label(m.Role) + "** [" + span(m.Time) + "]: " + m.Text + "\n")
	}
	return sb.String()
}

func atoiDefault(s string, d int) int {
	if s == "" {
		return d
	}
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return d
	}
	return n
}

// upstreamModelIDs lists upstream /v1/models ids ("" upstream -> empty).
func upstreamModelIDs(client *http.Client, upstream, apiKey string) []string {
	if strings.TrimSpace(upstream) == "" {
		return nil
	}
	req, err := http.NewRequest("GET", strings.TrimRight(upstream, "/")+"/v1/models", nil)
	if err != nil {
		return nil
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	var ids []string
	for _, d := range m.Data {
		if d.ID != "" {
			ids = append(ids, d.ID)
		}
	}
	return ids
}

// modelCheckState caches the last validation of settings.chat_model against
// upstream /v1/models. The WebUI/app read this to warn *before* a send, instead
// of discovering a renamed alias only after one-api answers 403.
type modelCheckState struct {
	mu        sync.RWMutex
	model     string
	ok        bool
	available []string
	err       string
	checkedAt time.Time
}

var modelCheck modelCheckState

func (m *modelCheckState) set(model string, ids []string, errMsg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.model = model
	m.available = ids
	m.err = errMsg
	m.ok = errMsg == "" && strings.TrimSpace(model) != ""
	m.checkedAt = time.Now()
}

func (m *modelCheckState) snapshot() map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return map[string]any{
		"model": m.model, "ok": m.ok, "available": m.available,
		"error": m.err, "checked_at": m.checkedAt.Format(time.RFC3339),
	}
}

// refreshModelCheck probes upstream /v1/models and records whether the
// configured chat model is actually offered. Any failure is advisory (it never
// blocks sending); it only powers the warning banner.
func refreshModelCheck(client *http.Client, s settings.Settings) {
	m := defaultChatModel(s)
	if strings.TrimSpace(s.Upstream) == "" {
		modelCheck.set(m, nil, "")
		return
	}
	ids := upstreamModelIDs(client, s.Upstream, s.APIKey)
	if len(ids) == 0 {
		modelCheck.set(m, nil, "could not fetch the model list from upstream")
		obs.Warn("model check: upstream model list unavailable", map[string]any{"model": m, "upstream": s.Upstream})
		return
	}
	for _, id := range ids {
		if id == m {
			modelCheck.set(m, ids, "")
			obs.Info("model check ok", map[string]any{"model": m})
			return
		}
	}
	modelCheck.set(m, ids, "main model "+m+" is not in the upstream model list")
	obs.Warn("model check failed: chat model not offered by upstream", map[string]any{"model": m, "available": ids})
}

// streamUpBody builds the upstream body, adding stream_options.include_usage
// for streams so OpenAI-compatible providers return token usage in the final
// chunk (needed for estimate self-calibration and overflow detection).
// maxTokens<=0 omits max_tokens (upstream default); otherwise sent as the
// generation cap, independent of response_reserve (which only reserves input budget).
func streamUpBody(model any, msgs []map[string]any, stream bool, maxTokens int) []byte {
	body := map[string]any{"model": model, "messages": msgs, "stream": stream}
	if maxTokens > 0 {
		body["max_tokens"] = maxTokens
	}
	if stream {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	b, _ := json.Marshal(body)
	return b
}

// forwardOllamaStream POSTs an SSE chat body upstream and relays it as Ollama
// NDJSON chunks ({"message":{"content":...},"done":false} … {"done":true}).
// Returns upstream status, full assistant text (for audit/JSONL), the
// accumulated thinking payload (audit-only, never emitted to the client), usage,
// finish reason, and whether the provider cut the stream (explicit
// upstream_cut error event seen). A cut is never reported as a clean stop.
// NOTE: like proxy.Forward this relays attempt bytes live; callers that retry
// on cut accept a cosmetic partial+full duplication in the live view while
// the persisted message stays correct.
func forwardOllamaStream(client *http.Client, upstream, apiKey string, upBody []byte, model string, w http.ResponseWriter, flusher http.Flusher) (int, string, string, map[string]any, string, bool) {
	req, err := http.NewRequest("POST", strings.TrimRight(upstream, "/")+"/v1/chat/completions", bytes.NewReader(upBody))
	if err != nil {
		return 500, "", "", nil, "error", false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 502, "", "", nil, "error", false
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(resp.StatusCode)

	writeTerm := func(doneReason, errMsg string) {
		term := map[string]any{
			"model": model, "created_at": time.Now().Format(time.RFC3339),
			"message":     map[string]any{"role": "assistant", "content": ""},
			"done_reason": doneReason, "done": true,
		}
		if errMsg != "" {
			term["error"] = errMsg
		}
		line, _ := json.Marshal(term)
		_, _ = w.Write(append(line, '\n'))
		flusher.Flush()
	}

	// Upstream rejected the request (auth/quota/bad model): report a terminal
	// error instead of fabricating a successful empty completion.
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		obs.Warn("app upstream stream error", map[string]any{"status": resp.StatusCode, "body": excerpt(string(b), 300)})
		writeTerm("error", excerpt(string(b), 500))
		return resp.StatusCode, "", "", nil, "error", false
	}

	emit := func(content string) {
		line, _ := json.Marshal(map[string]any{
			"model": model, "created_at": time.Now().Format(time.RFC3339),
			"message": map[string]any{"role": "assistant", "content": content},
			"done":    false,
		})
		_, _ = w.Write(append(line, '\n'))
		flusher.Flush()
	}
	var full strings.Builder
	var reasoningFull strings.Builder
	var usage map[string]any
	finishReason := ""
	upstreamCut := false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
			Err   *struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			continue
		}
		if chunk.Err != nil && chunk.Err.Type == "upstream_cut" {
			upstreamCut = true
			finishReason = "error"
		}
		for _, c := range chunk.Choices {
			if c.Delta.Content != "" {
				full.WriteString(c.Delta.Content)
				emit(c.Delta.Content)
			}
			// Audit-only: accumulate thinking separately, never emit it.
			if c.Delta.ReasoningContent != "" {
				reasoningFull.WriteString(c.Delta.ReasoningContent)
			} else if c.Delta.Reasoning != "" {
				reasoningFull.WriteString(c.Delta.Reasoning)
			}
			if c.FinishReason != "" {
				finishReason = c.FinishReason
			}
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
	}
	if err := sc.Err(); err != nil {
		obs.Warn("app upstream stream interrupted", map[string]any{
			"finish_reason": finishReason, "reply_len": full.Len(), "error": err.Error(),
		})
		writeTerm("error", "upstream stream interrupted: "+err.Error())
		return resp.StatusCode, full.String(), reasoningFull.String(), usage, "error", upstreamCut
	}
	if upstreamCut {
		// Explicit provider-cut signal: never a clean stop. The terminal
		// error lets the caller decide on a silent retry.
		writeTerm("error", "upstream cut (provider stopped without a finish_reason)")
		return resp.StatusCode, full.String(), reasoningFull.String(), usage, "error", true
	}
	if finishReason == "" {
		// The stream reached EOF without a terminal finish_reason. one-api emits
		// one for every clean stop, so its absence means the provider cut the
		// turn. Defaulting to "stop" here is exactly how a 4-character partial
		// was persisted as a complete reply — surface it as a cut so the caller's
		// one silent retry fires and the reply is marked incomplete.
		writeTerm("error", "upstream stream ended without finish_reason")
		return resp.StatusCode, full.String(), reasoningFull.String(), usage, "error", true
	}
	writeTerm(finishReason, "")
	return resp.StatusCode, full.String(), reasoningFull.String(), usage, finishReason, false
}

// stubTitle falls back to the prompt head when the title LLM call fails.
func stubTitle(prompt string) string { return firstLine(prompt, 40) }

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "\n"); i >= 0 {
		s = s[:i]
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	if s == "" {
		return "New chat"
	}
	return s
}

// lastUserText returns the latest user utterance from chat turns.
func lastUserText(chat []engine.Message) string {
	for i := len(chat) - 1; i >= 0; i-- {
		if chat[i].Role == "user" && strings.TrimSpace(chat[i].Content) != "" {
			return chat[i].Content
		}
	}
	return ""
}

func mcpTimeout(s settings.Settings) time.Duration {
	seconds := s.MCPTimeout
	if seconds <= 0 {
		seconds = 180
	}
	return time.Duration(seconds) * time.Second
}

func searchMCP(ctx context.Context, s settings.Settings, root, session, query string) (string, error) {
	return searchMCPCollections(ctx, s, query, recallCSV(root, s, session))
}

// searchMCPCollections is searchMCP with an explicit collection CSV override
// (used by the reranker collection router, and by the Memory page probe).
func searchMCPCollections(ctx context.Context, s settings.Settings, query, collections string) (string, error) {
	timeout := mcpTimeout(s)
	// Detach from the request context: a mid-search client disconnect (or any
	// parent cancel) used to abort search_memory and leave the turn with no
	// memory while it still completed. Bound only by mcp_timeout so slow
	// vectra loads can finish; if the caller is already gone the write path
	// fails later.
	searchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	text, err := mcp.NewWithTimeout(firstNonEmpty(s.MCPURL, "http://192.168.10.2:8199"), timeout).
		Search(searchCtx, query, collections)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		return "", fmt.Errorf("mcp search timeout (%s): %w", timeout, err)
	}
	return text, err
}

// recallCSV returns the character's recall collections as a CSV string (the
// shape mcp.Client.Search expects: one id, "a,b", or "" for no recall).
func recallCSV(root string, s settings.Settings, session string) string {
	return strings.Join(profileFor(root, s, session).RAG.Collections, ",")
}

// writeCollection returns the single collection auto-vectorize writes into
// ("" = do not write). Knowledge collections are recall-only by design, so the
// diary only ever flows into the character's own chat-memory collection.
func writeCollection(root string, s settings.Settings, session string) string {
	return strings.TrimSpace(profileFor(root, s, session).RAG.WriteCollection)
}

// profileSource reports whether the character has its own saved profile or is
// still on the one-time migrated defaults (for the Memory UI badge).
func profileSource(root, session string) string {
	if _, ok := loadCharProfile(charBase(root, session)); ok {
		return "character"
	}
	return "migrated"
}

// resolveMCP searches rag-mcp-server with the latest user utterance and returns
// the response as one engine item, byte for byte. Retrieval knobs (top-k,
// threshold, chunk size) belong to the server; TavernLab only owns how long it
// waits. A configured recall that fails returns an error and the caller aborts
// the turn (no silent fail-open). A character with no recall collections gets
// NO memory — the empty set means "recall nothing", not "use the server
// default".
func resolveMCP(ctx context.Context, s settings.Settings, root, session string, chat []engine.Message) ([]engine.Item, map[string]any, error) {
	info := map[string]any{"enabled": false}
	if !s.MCPEnabled {
		return nil, info, nil
	}
	info["enabled"] = true
	col := recallCSV(root, s, session)
	info["collection"] = firstNonEmpty(col, "(none)")
	info["session"] = store.CleanSession(session)
	info["recall"] = col != ""
	if col == "" {
		info["chars"] = 0
		return nil, info, nil
	}
	rawQuery := lastUserText(chat)
	info["raw_query"] = rawQuery
	query := rawQuery
	// Optional LLM query rewrite: turn an elliptical follow-up into a
	// standalone retrieval query. Fail-open: on error/timeout keep rawQuery.
	if s.RAGQueryRewriteEnabled && rawQuery != "" {
		rewritten, rinfo := rewriteRecallQuery(ctx, s, chat)
		info["query_rewrite"] = rinfo
		if rewritten != "" {
			query = rewritten
		}
	}
	info["query"] = query
	if query == "" {
		info["chars"] = 0
		return nil, info, nil
	}
	// Optional reranker collection routing. It compares the CURRENT USER
	// MESSAGE (not the rewritten query — tested: rewrites can confuse the
	// reranker) against each recall collection's probe sentence.
	usedCols := col
	if s.RAGRerankEnabled {
		cols := profileFor(root, s, session).RAG.Collections
		picked, rinfo := routeRecallCollections(ctx, s, cols, rawQuery)
		info["route"] = rinfo
		info["selected_collection"] = firstNonEmpty(strings.Join(picked, ","), "(none)")
		usedCols = strings.Join(picked, ",")
	}
	if usedCols == "" {
		usedCols = col
	}
	if _, ok := info["selected_collection"]; !ok {
		info["selected_collection"] = firstNonEmpty(usedCols, "(none)")
	}
	text, err := searchMCPCollections(ctx, s, query, usedCols)
	if err != nil {
		info["error"] = err.Error()
		info["chars"] = 0
		// No fail-open: a recall that was supposed to run and failed aborts the
		// turn. Answering without memory would look like a normal reply while
		// silently dropping the character's recalled knowledge.
		return nil, info, fmt.Errorf("memory recall failed: %w", err)
	}
	info["chars"] = utf8.RuneCountInString(text)
	info["excerpt"] = excerpt(text, 160)
	items := parseRAGItems(text)
	info["hits"] = len(items)
	// Per-hit detail for the Audit page's memory card: rerank score + a
	// truncated preview of each recalled chunk. Audit-only telemetry — the
	// full text still reaches the model via the rag module. Capped per hit so
	// the audit JSON stays small even at high top-k.
	detail := make([]map[string]any, 0, len(items))
	for _, it := range items {
		body := it.Text
		if nl := strings.IndexByte(body, '\n'); nl > 0 {
			body = body[nl+1:] // drop the "--- Result N (score: x) ---" header line
		}
		detail = append(detail, map[string]any{
			"score": it.EvictRank,
			"text":  excerpt(strings.TrimSpace(body), 400),
		})
	}
	info["items"] = detail
	return items, info, nil
}

var ragScoreRe = regexp.MustCompile(`score:\s*([0-9]*\.?[0-9]+)`)

// parseRAGItems splits mneme's human-readable search_memory output
// ("Found N results:\n\n--- Result 1 (score: 0.66) ---\n...") into one
// evictable engine.Item per hit. Each item's EvictRank is its rerank score so
// the engine can drop the weakest hits first while a floor keeps the best ones
// always online. An unexpected format falls back to the old single item.
func parseRAGItems(text string) []engine.Item {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	locs := regexp.MustCompile(`(?m)^--- Result \d+ `).FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return []engine.Item{{Text: text}}
	}
	items := make([]engine.Item, 0, len(locs))
	for i, loc := range locs {
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		chunk := strings.TrimSpace(text[loc[0]:end])
		if chunk == "" {
			continue
		}
		score := 0.0
		header := chunk
		if nl := strings.IndexByte(chunk, '\n'); nl > 0 {
			header = chunk[:nl]
		}
		if m := ragScoreRe.FindStringSubmatch(header); len(m) == 2 {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				score = v
			}
		}
		items = append(items, engine.Item{Text: chunk, EvictRank: score})
	}
	if len(items) == 0 {
		return []engine.Item{{Text: text}}
	}
	// Best-scored first, so the protected floor (FloorFromHead) always keeps
	// the strongest hits even if a server returns them in another order.
	sort.SliceStable(items, func(i, j int) bool { return items[i].EvictRank > items[j].EvictRank })
	return items
}

// writeMemoryError answers a chat turn that was aborted because the memory
// recall failed. The status is 502 (upstream/memory unavailable) and the body
// carries the real error so the WebUI/app shows why instead of a silent reply.
func writeMemoryError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	writeJSON(w, map[string]any{"error": map[string]any{
		"message": err.Error(),
		"type":    "memory_recall_failed",
	}})
}

// listInputs binds the RAG hits to every enabled rag module and the diary to
// every enabled distilled_log module, so the engine treats them as L2
// evictable lists. Both work even when the other source is empty.
const ragFloorHits = 3

func listInputs(modules []engine.Module, rag []engine.Item, root, session string) []engine.ItemList {
	var out []engine.ItemList
	for _, b := range modules {
		if !b.Enabled {
			continue
		}
		switch b.Kind {
		case engine.KindRAG:
			if len(rag) > 0 {
				// Keep the best hits always online (memory is core, not
				// optional): only hits beyond the floor may be evicted.
				out = append(out, engine.ItemList{BlockID: b.ID, Items: rag, Floor: ragFloorHits, FloorFromHead: true, Weight: 1})
			}
		case engine.KindDistilledLog:
			items := distillItems(root, session)
			if len(items) > 0 {
				// Retain already enforces the character budget; the engine may
				// evict further under context pressure, oldest first, keeping
				// the newest entry.
				out = append(out, engine.ItemList{BlockID: b.ID, Items: items, Floor: 1, FloorFromHead: false, Weight: 1})
			}
		}
	}
	return out
}

// distillItems turns the diary's non-STATE entries into one evictable item per
// entry, oldest first, with EvictRank rising with recency, so the engine drops
// the oldest entries first.
func distillItems(root, session string) []engine.Item {
	s := settings.Load(root)
	days := s.DistillLogDays
	if days <= 0 {
		days = 3
	}
	now := time.Now().In(loadTimeLocation(s.UserTimezone))
	entries := distill.EntriesInWindow(root, session, days, now)
	entries = distill.ShapeLogs(entries, s.DistillMaxEntryChars, s.DistillMaxLogPerDay)
	if len(entries) == 0 {
		return nil
	}
	items := make([]engine.Item, 0, len(entries))
	for i, e := range entries {
		items = append(items, engine.Item{Text: e.Line(), EvictRank: float64(i)})
	}
	return items
}

// logTurn emits one structured line per generation so the Logs page shows
// exactly what happened even when the client gets nothing.
func logTurn(kind string, status int, model any, session string, res engine.AssembleResult, reply string, mem map[string]any, actual int) {
	fields := map[string]any{
		"kind": kind, "status": status, "model": fmt.Sprint(model), "session": session,
		"window": res.Window, "budget": res.BudgetTok, "tokens": res.TotalTok, "overflow": res.Overflow,
		"reply_len": len(reply),
	}
	if actual > 0 {
		fields["actual"] = actual
	}
	if mem != nil {
		fields["mcp_chars"] = mem["chars"]
		if e, ok := mem["error"]; ok {
			fields["mcp_error"] = e
		}
	}
	lvl := obs.LevelInfo
	if status >= 400 || reply == "" {
		lvl = obs.LevelWarn
	}
	// Real prompt exceeded the reserved input budget (now that images are
	// counted and the estimate self-calibrates, this is a genuine overflow).
	if res.Overflow || (actual > 0 && actual > res.BudgetTok) {
		lvl = obs.LevelWarn
		fields["over_budget"] = true
	}
	obs.Log(lvl, "turn", fields)
}

// distillInputMaxMsgs bounds how many messages one extraction sees, so a
// cursor reset can never send the whole history to the model in one shot.
const distillInputMaxMsgs = 400

// distillMaxTokens is the output budget for one extraction. The extractor is a
// thinking Gemini model: completion_tokens includes reasoning, so the channel
// default (one-api DEFAULT_MAX_TOKEN=2048) can be fully consumed by thoughts,
// yielding finish_reason=length and a tiny/empty body that IsValid rejects
// ("蒸馏输出无法解析"). Send an explicit budget instead.
const distillMaxTokens = 8192

var (
	distillMu   sync.Mutex
	distillBusy = map[string]bool{}
	events      = newHub()
)

// fetchReittiMovement returns the [Recent Movement] narrative for the window
// since the last distillation, or "" on any failure. It never returns an error:
// movement evidence is a bonus, and a dead reitti-mcp must degrade to "no
// geography" rather than fail a distillation (losing a whole 8-turn batch of
// extracted facts because an optional side-channel blinked would be a bad
// trade).
//
// The window is anchored to meta.LastRun rather than a fixed "last 3h" so
// consecutive extractions tile without a gap: 8 user turns can easily span more
// than 3 hours, and a fixed window would silently drop the earlier movement.
func fetchReittiMovement(ctx context.Context, s settings.Settings, root, session string, meta distill.Meta) string {
	if !s.ReittiEnabled {
		return ""
	}
	if strings.TrimSpace(s.ReittiMCPURL) == "" {
		obs.Warn("reitti enabled but no url", nil)
		return ""
	}
	rc := reitti.New(s.ReittiMCPURL, s.ReittiTimezone,
		time.Duration(s.ReittiTimeoutSec)*time.Second)
	// First run has no anchor; fall back to the configured fallback window.
	since := ""
	if meta.LastRun != "" {
		if t, err := time.Parse(time.RFC3339, meta.LastRun); err == nil {
			since = t.Format(time.RFC3339)
		}
	}
	text, err := rc.MovementWindow(ctx, since, s.ReittiWindowHours)
	if err != nil {
		obs.Warn("reitti movement unavailable", map[string]any{"error": err.Error()})
		return ""
	}
	if !reitti.HasMovement(text) {
		obs.Info("reitti movement empty", map[string]any{"since": since})
		return ""
	}
	obs.Info("reitti movement ok", map[string]any{"since": since, "bytes": len(text)})
	saveReittiMovement(root, session, since, text)
	return text
}

// saveReittiMovement appends one narrative to data/reitti/movement.jsonl so
// the GPS-Logger page (and future RAG export) can read history without
// re-calling the MCP server.
func saveReittiMovement(root, session, since, text string) {
	dir := filepath.Join(root, "reitti")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	row := map[string]any{"ts": time.Now().Format(time.RFC3339), "session": session, "since": since, "text": text}
	b, _ := json.Marshal(row)
	f, err := os.OpenFile(filepath.Join(dir, "movement.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	fmt.Fprintln(f, string(b))
	f.Close()
}

// loadReittiMovements returns up to limit newest rows, oldest-first.
func loadReittiMovements(root string, limit int) []map[string]any {
	b, err := os.ReadFile(filepath.Join(root, "reitti", "movement.jsonl"))
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(ln), &m) == nil {
			out = append(out, m)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// distillLogInterval / distillStateInterval resolve the effective schedule.
func distillLogInterval(prof CharProfile) int {
	if prof.Distill.LogInterval > 0 {
		return prof.Distill.LogInterval
	}
	if prof.Distill.Interval > 0 {
		return prof.Distill.Interval
	}
	return 4
}

func distillStateInterval(prof CharProfile) int {
	if prof.Distill.StateInterval > 0 {
		return prof.Distill.StateInterval
	}
	return 10
}

func distillPromptLog(prof CharProfile, s settings.Settings) string {
	return firstNonEmpty(prof.Distill.LogPrompt, distill.DefaultLogPrompt)
}

func distillPromptState(prof CharProfile, s settings.Settings) string {
	return firstNonEmpty(prof.Distill.StatePrompt, distill.DefaultStatePrompt)
}

func countUserTurns(msgs []store.ChatMessage) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

func entriesText(es []distill.Entry) string {
	lines := make([]string, 0, len(es))
	for _, e := range es {
		lines = append(lines, e.Line())
	}
	return strings.Join(lines, "\n")
}

// maybeDistill fires background distillation when either the L2 log schedule
// or the L1 state schedule is due. Never blocks the chat path.
func maybeDistill(st *store.Store, client *http.Client, root string, s settings.Settings, session string) {
	prof := profileFor(root, s, session)
	if !prof.Distill.Enabled {
		return
	}
	logInterval := distillLogInterval(prof)
	stateInterval := distillStateInterval(prof)
	all, err := st.LoadAll(session)
	if err != nil {
		return
	}
	meta := distill.LoadMeta(root, session)
	logStart := meta.LogLastIndex
	if logStart < 0 || logStart > len(all) {
		logStart = 0
	}
	stateStart := meta.StateLastIndex
	if stateStart < 0 || stateStart > len(all) {
		stateStart = 0
	}
	logDue := countUserTurns(all[logStart:]) >= logInterval
	stateDue := countUserTurns(all[stateStart:]) >= stateInterval
	if !logDue && !stateDue {
		return
	}
	distillMu.Lock()
	busy := distillBusy[session]
	if !busy {
		distillBusy[session] = true
	}
	distillMu.Unlock()
	if busy {
		return
	}
	go func() {
		defer func() {
			distillMu.Lock()
			delete(distillBusy, session)
			distillMu.Unlock()
		}()
		if logDue {
			if _, err := runLogDistill(context.Background(), st, client, root, s, session, false); err != nil {
				obs.Warn("distill log failed", map[string]any{"session": session, "error": err.Error()})
			}
		}
		if stateDue {
			if _, err := runStateDistill(context.Background(), st, client, root, s, session, false); err != nil {
				obs.Warn("distill state failed", map[string]any{"session": session, "error": err.Error()})
			}
		}
	}()
}

// runDistill is the compatibility/manual entry point: it runs the L2 log
// extractor first, then the L1 state summariser on the refreshed log.
func runDistill(ctx context.Context, st *store.Store, client *http.Client, root string, s settings.Settings, session string, force bool) (string, error) {
	if _, logErr := runLogDistill(ctx, st, client, root, s, session, force); logErr != nil {
		return "", logErr
	}
	sheet, stateErr := runStateDistill(ctx, st, client, root, s, session, force)
	if stateErr != nil {
		// The log is already persisted; surface the state error only when
		// there is no usable sheet to return.
		if sheet != "" {
			obs.Warn("distill state failed after log", map[string]any{"session": session, "error": stateErr.Error()})
			return sheet, nil
		}
		return "", stateErr
	}
	return sheet, nil
}

// forwardDistill performs the single upstream call loop shared by log and
// state distillation. It retries ONLY when the response was empty or truncated
// (finish_reason=length); a non-empty response that fails strict parsing is a
// model/format failure, and retrying the identical request just doubles the
// upstream API requests and cost.
func forwardDistill(client *http.Client, s settings.Settings, model string, maxTokens int, prompt, userContent string, rec *distill.RunAudit, saveAudit func(), parse func(string) ([]distill.Entry, error)) (entries []distill.Entry, raw, outcome, errMsg string) {
	upBody, _ := json.Marshal(map[string]any{
		"model":      model,
		"stream":     false,
		"max_tokens": maxTokens,
		"messages": []map[string]any{
			{"role": "system", "content": prompt},
			{"role": "user", "content": userContent},
		},
	})
	rec.Request = upBody
	saveAudit()
	for attempt := 1; attempt <= 2; attempt++ {
		status, respBody, usage := proxy.Forward(client, s.Upstream, s.APIKey, upBody, false, nil, nil)
		if status >= 400 {
			rec.Outcome = "http-error"
			rec.Error = fmt.Sprintf("HTTP %d: %s", status, excerpt(string(respBody), 200))
			saveAudit()
			return nil, "", rec.Outcome, fmt.Sprintf("上游 HTTP %d: %s", status, excerpt(string(respBody), 200))
		}
		finish := replyFinish(respBody)
		raw = strings.TrimSpace(replyText(respBody))
		parsed, perr := parse(raw)
		rec.Attempts = append(rec.Attempts, distill.Attempt{
			N: attempt, Finish: finish, Completion: usageCompletionTokens(usage),
			ReasoningChars: replyReasoningLen(respBody),
			Reasoning:      capRunes(replyReasoning(respBody), 30000),
			DeltaChars:     len([]rune(raw)),
		})
		truncated := finish == "length"
		if perr == nil && !truncated {
			rec.Outcome = "ok"
			saveAudit()
			return parsed, raw, "", ""
		}
		if perr == nil && truncated {
			perr = fmt.Errorf("truncated by max_tokens (finish_reason=length)")
		}
		obs.Warn("distill attempt rejected", map[string]any{
			"session": rec.Session, "kind": rec.Kind, "model": model, "attempt": attempt,
			"finish_reason": finish, "completion": usageCompletionTokens(usage),
			"delta_len": len(raw), "reasoning_len": replyReasoningLen(respBody),
			"error": perr.Error(), "excerpt": excerpt(raw, 200),
		})
		retryable := strings.TrimSpace(raw) == "" || truncated
		if !retryable || attempt == 2 {
			rec.Delta = raw
			if strings.TrimSpace(raw) == "" {
				rec.Outcome = "empty-delta"
				rec.Error = "upstream returned an empty delta"
			} else {
				rec.Outcome = "parse-failed"
				rec.Error = "distill output could not be parsed (keeping old records): " + perr.Error()
			}
			saveAudit()
			return nil, raw, rec.Outcome, rec.Error
		}
		saveAudit()
	}
	return nil, raw, "parse-failed", "distill output could not be parsed (keeping old records)"
}

// runLogDistill performs one L2 user-log extraction pass and appends the new
// entries to user_logs.jsonl.
func runLogDistill(ctx context.Context, st *store.Store, client *http.Client, root string, s settings.Settings, session string, force bool) (string, error) {
	prof := profileFor(root, s, session)
	interval := distillLogInterval(prof)
	maxTokens := s.DistillMaxTokens
	if maxTokens <= 0 {
		maxTokens = distillMaxTokens
	}
	all, err := st.LoadAll(session)
	if err != nil {
		return "", err
	}
	meta := distill.LoadMeta(root, session)
	if meta.LogLastIndex < 0 || meta.LogLastIndex > len(all) {
		meta.LogLastIndex = 0
	}
	fresh := all[meta.LogLastIndex:]
	if len(fresh) > distillInputMaxMsgs {
		fresh = fresh[len(fresh)-distillInputMaxMsgs:]
	}
	timeline := distill.FormatTimeline(session, s.UserName, fresh)
	if timeline == "" && force && len(all) > 0 {
		start := len(all) - interval*2
		if start < 0 {
			start = 0
		}
		fresh = all[start:]
		if len(fresh) > distillInputMaxMsgs {
			fresh = fresh[len(fresh)-distillInputMaxMsgs:]
		}
		timeline = distill.FormatTimeline(session, s.UserName, fresh)
	}
	if timeline == "" {
		return "", fmt.Errorf("no new messages to distill")
	}
	recentLogs := distill.RecentLogEntries(root, session, s.DistillRecentLogs)
	movement := fetchReittiMovement(ctx, s, root, session, meta)
	prompt := applyMacros(distillPromptLog(prof, s), time.Now().In(loadTimeLocation(s.UserTimezone)), firstNonEmpty(s.UserName, "user"))
	model := firstNonEmpty(s.DistillModel, defaultChatModel(s))
	userContent := distill.BuildLogUser(recentLogs, movement, timeline)
	runID := time.Now().Format("20060102-150405.000")
	started := time.Now()
	rec := distill.RunAudit{
		ID: runID, Time: started.Format(time.RFC3339), Session: session, Kind: "log", Force: force,
		Model: model, MaxTokens: maxTokens,
		FreshFrom: len(all) - len(fresh), FreshTo: len(all), FreshMsgs: len(fresh),
		RecentLogChars: len([]rune(recentLogs)),
		MovementChars:  len([]rune(movement)), TimelineChars: len([]rune(timeline)),
	}
	saveAudit := func() {
		rec.ElapsedMS = time.Since(started).Milliseconds()
		if err := distill.SaveRunAudit(root, rec); err != nil {
			obs.Warn("distill audit write failed", map[string]any{"session": session, "error": err.Error()})
		}
	}
	obs.Info("distill log start", map[string]any{
		"session": session, "model": model, "max_tokens": maxTokens,
		"fresh_msgs": len(fresh), "prompt_chars": len(prompt), "input_chars": len(userContent),
		"recent_logs": len(recentLogs), "movement": movement != "", "force": force,
	})
	entries, raw, outcome, errMsg := forwardDistill(client, s, model, maxTokens, prompt, userContent, &rec, saveAudit, distill.ParseLogDelta)
	if outcome != "" {
		p := writeDistillTmp(root, s, session, fresh, len(all)-len(fresh), len(all), raw, outcome, movement, time.Now())
		autoVectorize(root, s, session, p)
		return "", fmt.Errorf("%s", errMsg)
	}
	if len(entries) > 0 {
		if err := distill.AppendLogs(root, session, distill.LogRecord{
			Slot: started.Format(time.RFC3339), From: len(all) - len(fresh), To: len(all), Entries: entries,
		}); err != nil {
			return "", err
		}
	}
	rec.Delta = raw
	saveAudit()
	meta.LastRun = time.Now().Format(time.RFC3339)
	meta.LastIndex = len(all)
	meta.LogLastIndex = len(all)
	meta.LogTurns = 0
	meta.Runs++
	meta.LogRuns++
	meta.LastLogRun = meta.LastRun
	meta.LastLogStatus = "ok"
	meta.LastStatus = "ok"
	_ = distill.SaveMeta(root, session, meta)
	final := distill.Load(root, session)
	if msg, err := st.AppendChat(session, "distilled_memory", final); err == nil {
		events.publish(session, msg)
	}
	p := writeDistillTmp(root, s, session, fresh, len(all)-len(fresh), len(all), raw, "ok", movement, time.Now())
	autoVectorize(root, s, session, p)
	obs.Info("distill log ok", map[string]any{
		"session": session, "added": len(entries), "runs": meta.LogRuns, "model": model,
		"max_tokens": maxTokens, "fresh_msgs": len(fresh),
	})
	return final, nil
}

// runStateDistill performs one L1 state-summary pass over the clean user logs
// and appends the updated per-day summary to user_state.jsonl.
func runStateDistill(ctx context.Context, st *store.Store, client *http.Client, root string, s settings.Settings, session string, force bool) (string, error) {
	prof := profileFor(root, s, session)
	maxTokens := s.DistillMaxTokens
	if maxTokens <= 0 {
		maxTokens = distillMaxTokens
	}
	all, err := st.LoadAll(session)
	if err != nil {
		return "", err
	}
	meta := distill.LoadMeta(root, session)
	if meta.StateLastIndex < 0 || meta.StateLastIndex > len(all) {
		meta.StateLastIndex = 0
	}
	now := time.Now().In(loadTimeLocation(s.UserTimezone))
	stateDays := s.DistillStateDays
	if stateDays <= 0 {
		stateDays = 7
	}
	recent := distill.EntriesInWindow(root, session, stateDays, now)
	recent = distill.ShapeLogs(recent, s.DistillMaxEntryChars, s.DistillMaxLogPerDay)
	if len(recent) > 300 {
		recent = recent[len(recent)-300:]
	}
	if len(recent) == 0 {
		return "", fmt.Errorf("no user logs to summarise yet")
	}
	recentLogs := entriesText(recent)
	state := distill.StateForContext(root, session, stateDays, now)
	prompt := applyMacros(distillPromptState(prof, s), now, firstNonEmpty(s.UserName, "user"))
	model := firstNonEmpty(s.DistillModel, defaultChatModel(s))
	userContent := distill.BuildStateUser(state, recentLogs)
	runID := time.Now().Format("20060102-150405.000")
	started := time.Now()
	rec := distill.RunAudit{
		ID: runID, Time: started.Format(time.RFC3339), Session: session, Kind: "state", Force: force,
		Model: model, MaxTokens: maxTokens,
		FreshFrom: meta.StateLastIndex, FreshTo: len(all),
		StateChars: len([]rune(state)), RecentLogChars: len([]rune(recentLogs)),
	}
	saveAudit := func() {
		rec.ElapsedMS = time.Since(started).Milliseconds()
		if err := distill.SaveRunAudit(root, rec); err != nil {
			obs.Warn("distill audit write failed", map[string]any{"session": session, "error": err.Error()})
		}
	}
	obs.Info("distill state start", map[string]any{
		"session": session, "model": model, "max_tokens": maxTokens,
		"input_chars": len(userContent), "recent_logs": len(recent), "force": force,
	})
	entries, _, outcome, errMsg := forwardDistill(client, s, model, maxTokens, prompt, userContent, &rec, saveAudit, distill.ParseStateDelta)
	if outcome != "" {
		return "", fmt.Errorf("%s", errMsg)
	}
	if len(entries) > 0 {
		if err := distill.AppendStates(root, session, distill.StateRecord{
			Slot: started.Format(time.RFC3339), From: meta.StateLastIndex, To: len(all), Entries: entries,
		}); err != nil {
			return "", err
		}
	}
	meta.LastRun = time.Now().Format(time.RFC3339)
	meta.StateLastIndex = len(all)
	meta.StateTurns = 0
	meta.Runs++
	meta.StateRuns++
	meta.LastStateRun = meta.LastRun
	meta.LastStateStatus = "ok"
	meta.LastStatus = "ok"
	_ = distill.SaveMeta(root, session, meta)
	final := distill.Load(root, session)
	if msg, err := st.AppendChat(session, "distilled_memory", final); err == nil {
		events.publish(session, msg)
	}
	obs.Info("distill state ok", map[string]any{
		"session": session, "updated_days": len(entries), "runs": meta.StateRuns, "model": model,
	})
	_ = ctx
	return final, nil
}

// distillRetainOpts builds the retention policy from settings, applying the
// same defaults the UI documents when a field is missing/zero.
func distillRetainOpts(s settings.Settings) distill.RetainOptions {
	o := distill.RetainOptions{
		MaxChars:      s.DistillMaxChars,
		MaxEntryChars: s.DistillMaxEntryChars,
		StateMaxDays:  s.DistillStateMaxDays,
		KeepDays:      s.DistillRetainDays,
		MaxPerDay:     s.DistillMaxLogPerDay,
	}
	if o.MaxChars <= 0 {
		o.MaxChars = 4000
	}
	if o.MaxEntryChars <= 0 {
		o.MaxEntryChars = 300
	}
	if o.StateMaxDays <= 0 {
		o.StateMaxDays = 30
	}
	if o.KeepDays <= 0 {
		o.KeepDays = 3
	}
	if o.MaxPerDay <= 0 {
		o.MaxPerDay = 40
	}
	return o
}

// writeDistillTmp renders one auto vectorize file (raw window + delta +
// movement/location) into distilled-tmp and prunes old files. It never
// returns an error: failures only warn and the distillation itself is
// unaffected. Returns the file path ("" when the write failed).
func writeDistillTmp(root string, s settings.Settings, session string, msgs []store.ChatMessage, start, end int, delta, status, movement string, now time.Time) string {
	loc := renderLocationText(root, s, locationHTTP, now)
	content := vectorize.BuildIncremental(session, firstNonEmpty(s.UserName, "user"), msgs, start, end, delta, status, movement, loc, now)
	keep := s.DistillTmpKeep
	if keep <= 0 {
		keep = 1000
	}
	p, err := vectorize.WriteTmp(root, session, vectorize.IncrementalName(now, start, end), content)
	if err != nil {
		obs.Warn("distill tmp write failed", map[string]any{"session": session, "error": err.Error()})
		return ""
	}
	if err := vectorize.PruneTmp(root, session, keep); err != nil {
		obs.Warn("distill tmp prune failed", map[string]any{"session": session, "error": err.Error()})
	}
	return p
}

// autoVectorize reads back the audit file (what you see is what gets indexed)
// and appends it to the recall collection via store_memory. Empty path or
// disabled switch skips silently; any failure only warns and is recorded in
// the distill meta. Same-collection append-only: never reindex a mixed
// collection, a rebuild would wipe distilled lines.
func autoVectorize(root string, s settings.Settings, session, path string) {
	if !s.DistillVectorizeEnabled || strings.TrimSpace(path) == "" {
		return
	}
	stamp := func(ok bool, errMsg string) {
		meta := distill.LoadMeta(root, session)
		meta.LastVectorize = time.Now().Format(time.RFC3339)
		if !ok {
			meta.LastVectorizeErr = errMsg
		} else {
			meta.LastVectorizeErr = ""
		}
		_ = distill.SaveMeta(root, session, meta)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		obs.Warn("vectorize read failed", map[string]any{"session": session, "error": err.Error()})
		stamp(false, err.Error())
		return
	}
	timeout := mcpTimeout(s)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), timeout)
	defer cancel()
	// The auto-vectorize target is the character's SINGLE write collection
	// (knowledge/recall collections are read-only). No target = no write.
	col := writeCollection(root, s, session)
	if col == "" {
		obs.Info("vectorize skipped", map[string]any{"session": session, "reason": "no write collection"})
		return
	}
	_, err = mcp.NewWithTimeout(firstNonEmpty(s.MCPURL, "http://192.168.10.2:8199"), timeout).
		Store(ctx, string(b), col, map[string]string{"type": "distill-auto", "session": session})
	if err != nil {
		obs.Warn("vectorize store failed", map[string]any{"session": session, "error": err.Error()})
		stamp(false, err.Error())
		return
	}
	stamp(true, "")
	obs.Info("vectorize ok", map[string]any{"session": session, "collection": col, "file": filepath.Base(path)})
}

func excerpt(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// replyText extracts the assistant text from a non-stream upstream body.
func replyText(respBody []byte) string {
	var resp map[string]any
	_ = json.Unmarshal(respBody, &resp)
	if resp == nil {
		return ""
	}
	if ch, ok := resp["choices"].([]any); ok && len(ch) > 0 {
		if m, ok := ch[0].(map[string]any); ok {
			if msg, ok := m["message"].(map[string]any); ok {
				s, _ := msg["content"].(string)
				return s
			}
		}
	}
	return ""
}

// assistantReplyID derives the reply-side idempotency key for a phone turn.
// It is distinct from the user row's id so FindTurn (which matches the user id
// and returns the following assistant row) keeps working, while a racing retry
// appends under the same key and is deduplicated. Empty when the caller supplies
// no usable key, which preserves the original random-id behaviour.
func assistantReplyID(clientMsgID string) string {
	id := strings.TrimSpace(clientMsgID)
	// sanitizeMessageID caps ids at 64 chars; keep room for the "-r" suffix.
	if id == "" || len(id) > 60 {
		return ""
	}
	return id + "-r"
}

// rebuiltText extracts assistant text from the stream-rebuilt audit body.
func rebuiltText(rebuilt []byte) string {
	return replyText(rebuilt)
}

// replyFinish extracts choices[0].finish_reason from an upstream body.
func replyFinish(respBody []byte) string {
	var resp map[string]any
	_ = json.Unmarshal(respBody, &resp)
	if resp == nil {
		return ""
	}
	if ch, ok := resp["choices"].([]any); ok && len(ch) > 0 {
		if m, ok := ch[0].(map[string]any); ok {
			f, _ := m["finish_reason"].(string)
			return f
		}
	}
	return ""
}

// replyReasoningLen returns the length of a reasoning/thinking payload, which
// OpenAI-compatible reasoning models put in message.reasoning_content (or
// message.reasoning). It exists so a "finish=length, content empty" distill
// failure can be told apart from "the model actually returned nothing".
func replyReasoningLen(respBody []byte) int {
	return len([]rune(replyReasoning(respBody)))
}

// replyReasoning returns the raw thinking text, so the distill audit can show
// why a reasoning model produced an empty content field.
func replyReasoning(respBody []byte) string {
	var resp map[string]any
	_ = json.Unmarshal(respBody, &resp)
	if resp == nil {
		return ""
	}
	ch, _ := resp["choices"].([]any)
	if len(ch) == 0 {
		return ""
	}
	m, _ := ch[0].(map[string]any)
	msg, _ := m["message"].(map[string]any)
	if msg == nil {
		return ""
	}
	for _, k := range []string{"reasoning_content", "reasoning"} {
		if s, ok := msg[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// capRunes bounds a debug field (thinking can be 25k+ runes) without cutting a
// multi-byte character in half.
func capRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "\n… [truncated]"
}

// respMap unmarshals an upstream/rebuilt body for flag inspection. Nil when
// the body is not a JSON object (judgement callers treat nil as "no signal").
func respMap(b []byte) map[string]any {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil
	}
	return m
}

// usageCompletionTokens pulls usage.completion_tokens out of an upstream usage map.
func usageCompletionTokens(usage map[string]any) int {
	if usage == nil {
		return 0
	}
	if v, ok := usage["completion_tokens"].(float64); ok {
		return int(v)
	}
	return 0
}
