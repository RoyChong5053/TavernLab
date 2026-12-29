package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/RoyChong5053/TavernLab/internal/engine"
	"github.com/RoyChong5053/TavernLab/internal/obs"
	"github.com/RoyChong5053/TavernLab/internal/settings"
	"github.com/RoyChong5053/TavernLab/internal/store"
)

// CharCard is the character description ("角色卡"). No SillyTavern macro
// layer: this is a plain description written straight into the character
// block at assemble time.
type CharCard struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Created     string `json:"created,omitempty"`
}

func charBase(root, name string) string {
	// All character paths go through CleanSession so the API layer and the
	// chat store never disagree on names with spaces/separators.
	return filepath.Join(root, "characters", store.CleanSession(name))
}

// CharProfile is a character's self-contained memory / context-engineering
// profile. It lives in characters/<name>/profile.json so it travels with the
// character's data package (rclone-friendly) and switching characters switches
// the whole memory setup. There is no global memory default layer: a fresh
// character starts from DefaultProfile().
type CharProfile struct {
	RAG     RAGProfile     `json:"rag"`
	Distill DistillProfile `json:"distill"`
}

// RAGProfile separates what a character READS from what it WRITES. Recall is a
// multi-select set (empty = recall nothing, e.g. a brand-new character kept
// clean until its card is proven); auto-vectorize is a SINGLE explicit target
// — knowledge collections are recall-only so the diary only ever flows into the
// character's own chat-memory collection.
type RAGProfile struct {
	Collections     []string `json:"collections,omitempty"`      // recall (multi); empty = no recall
	WriteCollection string   `json:"write_collection,omitempty"` // auto-vectorize target (single); empty = no write
}

// DistillProfile is how this character distills its chat into memory slots:
// one run every Interval user turns produces one timestamped slot; the newest
// ContextSlots slots are the injection pool; Prompt empty = built-in default.
type DistillProfile struct {
	Enabled      bool   `json:"enabled"`
	Interval     int    `json:"interval,omitempty"`
	ContextSlots int    `json:"context_slots,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
}

// normalizeDistillProfile fills defaults.
func normalizeDistillProfile(d *DistillProfile) {
	if d.Interval <= 0 {
		d.Interval = 4
	}
	if d.ContextSlots <= 0 {
		d.ContextSlots = 12
	}
}

// DefaultProfile is what a new character starts with: no recall (clean slate),
// no auto-vectorize target, auto-distill on with the built-in slot memory.
func DefaultProfile() CharProfile {
	return CharProfile{
		RAG:     RAGProfile{Collections: []string{}},
		Distill: DistillProfile{Enabled: true, Interval: 4, ContextSlots: 12},
	}
}

func profilePath(base string) string { return filepath.Join(base, "profile.json") }

// loadCharProfile reads profile.json. Reports whether the file existed (false
// means "never configured", which triggers a one-time migration).
func loadCharProfile(base string) (CharProfile, bool) {
	b, err := os.ReadFile(profilePath(base))
	if err != nil {
		return CharProfile{}, false
	}
	var p CharProfile
	if json.Unmarshal(b, &p) != nil {
		return CharProfile{}, false
	}
	// Migrate the old split STATE/LOG profile fields (log_interval / log_prompt)
	// into the single slot model.
	if p.Distill.Interval <= 0 || p.Distill.Prompt == "" {
		var legacy struct {
			Distill struct {
				Interval    int    `json:"interval"`
				LogInterval int    `json:"log_interval"`
				Prompt      string `json:"prompt"`
				LogPrompt   string `json:"log_prompt"`
			} `json:"distill"`
		}
		if json.Unmarshal(b, &legacy) == nil {
			if p.Distill.Interval <= 0 {
				if legacy.Distill.LogInterval > 0 {
					p.Distill.Interval = legacy.Distill.LogInterval
				} else if legacy.Distill.Interval > 0 {
					p.Distill.Interval = legacy.Distill.Interval
				}
			}
			if p.Distill.Prompt == "" {
				p.Distill.Prompt = firstNonEmpty(legacy.Distill.LogPrompt, legacy.Distill.Prompt)
			}
		}
	}
	normalizeDistillProfile(&p.Distill)
	return p, true
}

func saveCharProfile(base string, p CharProfile) error {
	if err := os.MkdirAll(base, 0o755); err != nil {
		return err
	}
	normalizeDistillProfile(&p.Distill)
	b, _ := json.MarshalIndent(p, "", "  ")
	return os.WriteFile(profilePath(base), b, 0o644)
}

// profileFor resolves the effective profile for a session. A character with no
// profile.json yet is migrated once from the legacy global mcp_collection (and
// any old per-character meta.json override, which wins), so nothing silently
// stops recalling/writing after the upgrade.
func profileFor(root string, s settings.Settings, session string) CharProfile {
	base := charBase(root, session)
	if p, ok := loadCharProfile(base); ok {
		return p
	}
	p := DefaultProfile()
	p.Distill.Enabled = s.DistillEnabled
	if s.DistillInterval > 0 {
		p.Distill.Interval = s.DistillInterval
	}
	if s.DistillContextSlots > 0 {
		p.Distill.ContextSlots = s.DistillContextSlots
	}
	p.Distill.Prompt = s.DistillPrompt
	normalizeDistillProfile(&p.Distill)
	seed := s.MCPCollection
	if m := loadCharMeta(base); m != nil {
		if v, ok := m["mcp_collection"].(string); ok && strings.TrimSpace(v) != "" {
			seed = v
		}
	}
	if cols := splitCSV(seed); len(cols) > 0 {
		p.RAG.Collections = cols
		p.RAG.WriteCollection = cols[0]
	}
	return p
}

// splitCSV trims and de-duplicates a comma-separated collection list.
func splitCSV(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" || seen[part] {
			continue
		}
		seen[part] = true
		out = append(out, part)
	}
	return out
}

// cleanList trims and de-duplicates a recall collection list from JSON.
func cleanList(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// hasCharCard reports whether a character directory holds a real card.
func hasCharCard(base string) bool {
	if _, err := os.Stat(filepath.Join(base, "card.json")); err != nil {
		return false
	}
	return true
}

// isOrphanDir reports a directory that is only a leftover chat session (the
// legacy main/test cases): no card, no avatar, no meta, no distilled record,
// no archive/media/expressions. A real character may legitimately lack
// card.json (e.g. Leer乐儿 before its first edit) but still owns an avatar or
// meta, so "no card" alone must not mark it an orphan.
func isOrphanDir(base string) bool {
	if hasCharCard(base) {
		return false
	}
	for _, f := range []string{"meta.json", "distilled.md", "distilled.meta.json", "distill_slots.jsonl", "distill_meta.json"} {
		if _, err := os.Stat(filepath.Join(base, f)); err == nil {
			return false
		}
	}
	for _, d := range []string{"archive", "media", "expressions"} {
		if st, err := os.Stat(filepath.Join(base, d)); err == nil && st.IsDir() {
			return false
		}
	}
	for _, a := range []string{"avatar.webp", "avatar.png", "avatar.jpg", "avatar.jpeg", "avatar.gif"} {
		if _, err := os.Stat(filepath.Join(base, a)); err == nil {
			return false
		}
	}
	return true
}

// loadCharCard reads card.json (empty card when absent).
func loadCharCard(base string) CharCard {
	var c CharCard
	b, err := os.ReadFile(filepath.Join(base, "card.json"))
	if err != nil {
		return c
	}
	_ = json.Unmarshal(b, &c)
	return c
}

func saveCharCard(base string, c CharCard) error {
	if err := os.MkdirAll(base, 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(filepath.Join(base, "card.json"), b, 0o644)
}

// charAvatarURL finds the character's avatar file, if any.
func charAvatarURL(root, name string) string {
	base := charBase(root, name)
	for _, cand := range []string{"avatar.webp", "avatar.png", "avatar.jpg", "avatar.jpeg", "avatar.gif"} {
		if _, err := os.Stat(filepath.Join(base, cand)); err == nil {
			return "/chars/" + name + "/" + cand
		}
	}
	return ""
}

// userAvatarName finds the user's own avatar file under data root, if any.
func userAvatarName(root string) string {
	for _, cand := range []string{"user_avatar.webp", "user_avatar.png", "user_avatar.jpg", "user_avatar.jpeg", "user_avatar.gif"} {
		if _, err := os.Stat(filepath.Join(root, cand)); err == nil {
			return cand
		}
	}
	return ""
}

// charAvatarPx reads meta.json avatar_px (default 88).
func charAvatarPx(base string) int {
	meta := loadCharMeta(base)
	if v, ok := meta["avatar_px"].(float64); ok && v >= 24 {
		return int(v)
	}
	if v, ok := meta["avatar_px"].(int); ok && v >= 24 {
		return v
	}
	return 88
}

func listExpressions(base string) []string {
	var out []string
	if es, err := os.ReadDir(filepath.Join(base, "expressions")); err == nil {
		for _, e := range es {
			if !e.IsDir() {
				out = append(out, "expressions/"+e.Name())
			}
		}
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// renderModules fills code-level placeholders before assembly:
//   - time placeholders ({{isodate}} {{date}} {{time}} {{weekday}} …) once
//     per request, rendered in the user's timezone (settings.user_timezone);
//   - {{location}} from the phone GPS feed (renderLocationText);
//   - {{character_card}} from the session's card.json for Kind character.
//
// Returns a copy so the caller's editor state is untouched.
func renderModules(root, session, userName string, modules []engine.Module) []engine.Module {
	s := settings.Load(root)
	now := time.Now().In(loadTimeLocation(s.UserTimezone))
	out := make([]engine.Module, len(modules))
	copy(out, modules)
	desc := ""
	if session != "" {
		desc = loadCharCard(charBase(root, session)).Description
	}
	locText := renderLocationText(root, s, locationHTTP, now)
	for i := range out {
		rendered := applyMacros(out[i].Template, now, userName)
		rendered = strings.ReplaceAll(rendered, "{{location}}", locText)
		// A time_anchor template saved without {{location}} still gets the
		// live location appended, so the anchor never silently loses it.
		if out[i].Kind == engine.KindTimeAnchor && locText != "" && !strings.Contains(rendered, locText) {
			rendered += " " + locText
		}
		switch out[i].Kind {
		case engine.KindCharacter:
			if strings.Contains(rendered, "{{character_card}}") {
				out[i].Content = strings.ReplaceAll(rendered, "{{character_card}}", desc)
			} else {
				out[i].Content = desc
			}
		case engine.KindSystem, engine.KindTimeAnchor, engine.KindNote:
			if out[i].Kind == engine.KindTimeAnchor {
				rendered = pruneAnchorLines(rendered)
			}
			out[i].Content = rendered
		case engine.KindWebSearch:
			// The content is set by the caller before this call: it is the
			// raw result of the search that ran on this turn. Empty means
			// no search ran, and the module is left unresolved so the
			// engine drops it instead of sending a literal placeholder.
			if out[i].Content == "" {
				continue
			}
			if strings.Contains(rendered, "{{web_search}}") {
				out[i].Content = strings.ReplaceAll(rendered, "{{web_search}}", out[i].Content)
			}
		default:
			// rag/chat/distilled are resolved elsewhere (list inputs); keep any
			// resolved Content the caller already set (e.g. preview overrides).
		}
	}
	return out
}

// normalizeModules repairs and migrates a loaded preset:
//   - missing Kind is inferred from the module id;
//   - legacy split memory modules are migrated: distilled_state is dropped,
//     distilled_log becomes the single distilled (L2) module;
//   - list-backed kinds get their canonical Level tier and default Floor
//     (distilled L2/6 slots, rag L3/3 hits, chat L4, web_search L5/500 chars);
//   - the obsolete per-module numeric Budget cap is cleared.
func normalizeModules(modules []engine.Module) []engine.Module {
	out := make([]engine.Module, 0, len(modules))
	seen := map[string]bool{}
	for _, m := range modules {
		if m.Kind == "" {
			m.Kind = inferKind(m.ID)
		}
		switch m.Kind {
		case "distilled_state":
			continue // split STATE/LOG memory replaced by single slot module
		case "distilled_log":
			m.Kind = engine.KindDistilled
			if m.ID == "distilled_log" || m.ID == "distilled_state" {
				m.ID = "distilled"
			}
			if m.Template == "" || !strings.Contains(m.Template, "{{items}}") {
				m.Template = "<Memory>\n{{items}}\n</Memory>"
			}
		}
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if m.Level < engine.LevelLocked || m.Level > 6 {
			m.Level = defaultLevel(m)
		}
		switch m.Kind {
		case engine.KindDistilled:
			m.Level = engine.LevelTrim
			if m.Floor <= 0 {
				m.Floor = 6
			}
		case engine.KindRAG:
			m.Level = engine.LevelRAG
			if m.Floor <= 0 {
				m.Floor = 3
			}
		case engine.KindChat:
			m.Level = engine.LevelChat
		case engine.KindWebSearch:
			m.Level = engine.LevelOther
			if m.FloorChars <= 0 {
				m.FloorChars = 500
			}
		}
		m.Budget = engine.Budget{}
		out = append(out, m)
	}
	return out
}

// legacyTimeAnchorTemplates are superseded default time_anchor templates.
// Stored presets still carrying any of them are upgraded in memory on every
// load (see loadModules); custom templates are never touched.
var legacyTimeAnchorTemplates = []string{
	// pre-2026-12-21: block-level [LIVE] claim contradicting the location's
	// own "已过期" freshness inside the same line.
	"[LIVE] {{isodate}} {{weekday_zh}} {{time}} {{daypart}} · {{location}}",
	// 2026-12-21 v2: first self-describing format, 24h clock.
	"<Current_Context>\nTime: {{isodate}} {{weekday}} {{time}} ({{timezone}})\nLocation: {{location}}\n</Current_Context>",
}

func migrateTimeAnchorTemplates(modules []engine.Module) []engine.Module {
	for i := range modules {
		if modules[i].ID != "time_anchor" {
			continue
		}
		for _, legacy := range legacyTimeAnchorTemplates {
			if modules[i].Template == legacy {
				modules[i].Template = engine.DefaultTimeAnchorTemplate
				break
			}
		}
	}
	return modules
}

// inferKind maps a known module id to its kind (for presets written before
// Kind existed).
func inferKind(id string) string {
	switch id {
	case "system", "time_anchor", "character", "distilled", "rag", "chat", "web_search":
		return id
	case "distilled_state", "distilled_log":
		return engine.KindDistilled
	case "rag_mcp", "rag_vectra":
		return engine.KindRAG
	}
	return engine.KindNote
}

// defaultLevel infers the eviction level from a module's kind.
func defaultLevel(m engine.Module) engine.Level {
	switch m.Kind {
	case engine.KindDistilled:
		return engine.LevelTrim
	case engine.KindRAG:
		return engine.LevelRAG
	case engine.KindChat:
		return engine.LevelChat
	case engine.KindWebSearch:
		return engine.LevelOther
	case engine.KindSystem, engine.KindTimeAnchor, engine.KindCharacter, engine.KindNote:
		return engine.LevelLocked
	}
	return engine.LevelOther
}
func applyMacros(s string, now time.Time, userName string) string {
	if s == "" {
		return s
	}
	repl := map[string]string{
		"{{isodate}}":    now.Format("2006-01-02"),
		"{{date}}":       now.Format("2006-01-02"),
		"{{time}}":       now.Format("15:04"),
		"{{time12}}":     now.Format("3:04 PM"),
		"{{weekday}}":    now.Weekday().String(),
		"{{weekday_zh}}": weekdayZh(now.Weekday()),
		"{{daypart}}":    daypart(now.Hour()),
		"{{datetime}}":   now.Format("2006-01-02 15:04:05"),
		"{{timestamp}}":  strconv.FormatInt(now.Unix(), 10),
		"{{timezone}}":   utcOffsetLabel(now),
		"{{user}}":       userName,
	}
	for k, v := range repl {
		s = strings.ReplaceAll(s, k, v)
	}
	return s
}

func weekdayZh(w time.Weekday) string {
	return []string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}[w]
}

// utcOffsetLabel renders a short UTC offset like "UTC+8" / "UTC-3:30".
// The old {{timezone}} (now.Format("MST")) printed whatever abbreviation the
// server zone happened to have — unreliable and often meaningless to the
// model.
func utcOffsetLabel(t time.Time) string {
	_, off := t.Zone()
	if off == 0 {
		return "UTC"
	}
	sign := "+"
	if off < 0 {
		sign = "-"
		off = -off
	}
	h, m := off/3600, (off%3600)/60
	if m == 0 {
		return fmt.Sprintf("UTC%s%d", sign, h)
	}
	return fmt.Sprintf("UTC%s%d:%02d", sign, h, m)
}

// loadTimeLocation resolves the user's IANA timezone for anchor rendering.
// Empty or invalid values fall back to the server's local zone (warned once
// per call; settings.Load already guarantees a sane default).
func loadTimeLocation(tz string) *time.Location {
	if tz == "" {
		return time.Local
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		obs.Warn("invalid user_timezone, falling back to server local", map[string]any{"timezone": tz, "error": err.Error()})
		return time.Local
	}
	return loc
}

// pruneAnchorLines drops blank and label-only lines from a rendered
// time_anchor, e.g. the "Location:" line left dangling when location
// injection is disabled or no GPS fix exists yet.
func pruneAnchorLines(s string) string {
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" || t == "Location:" {
			continue
		}
		kept = append(kept, ln)
	}
	return strings.Join(kept, "\n")
}

// daypart buckets the hour for Chinese day-part words.
func daypart(h int) string {
	switch {
	case h < 5:
		return "凌晨"
	case h < 8:
		return "清晨"
	case h < 12:
		return "上午"
	case h < 14:
		return "中午"
	case h < 18:
		return "下午"
	case h < 23:
		return "晚上"
	default:
		return "夜里"
	}
}
