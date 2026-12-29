// Package engine implements the Context Budget Engine.
//
// Design (2026-12-30: fixed input window + tiered floors):
//   - TavernLab manages ONLY the input prompt. There is no reply reserve, no
//     reply floor, and no max_tokens ceiling sent upstream.
//   - MaxInput (16384) is the fixed hard ceiling. Headroom (4096) is the fixed
//     safety margin; the soft trim target is MaxInput - Headroom (12288).
//   - Every trimmable module declares its own Floor: a minimum number of
//     items (turns, slots, hits) or characters (web_search) that stays in the
//     prompt regardless of the soft target. Floors may exceed the soft target
//     and eat into the headroom; the hard ceiling is still MaxInput, and the
//     result flags Overflow only when the emitted prompt exceeds MaxInput.
//   - Levels order eviction (higher Level evicted first):
//     L1 locked      never trimmed
//     L2 distilled   trimmed last
//     L3 rag         trimmed before distilled
//     L4 chat        trimmed before RAG
//     L5/L6 other    trimmed first
//   - Within one level, lower EvictPriority is evicted first, then lower
//     weighted rank. Chat is ranked by age (oldest first), RAG by score.
//
// Thinking/reasoning is output-side telemetry: it is never counted as input
// and never evicts input blocks.
package engine

import (
	"math"
	"sort"
	"strings"

	"github.com/RoyChong5053/TavernLab/internal/sanitize"
)

// Fixed context window: max input and headroom are not user-configurable.
const (
	FixedMaxInput = 16384
	FixedHeadroom = 4096
)

// Level is the eviction tier. Zero value is treated as LevelLocked for
// legacy block data (safest: never silently trimmed).
type Level int

const (
	LevelLocked Level = 1 // L1: never trimmed
	LevelTrim   Level = 2 // L2: distilled memory (evicted last among L2+)
	LevelRAG    Level = 3 // L3: retrieved context
	LevelChat   Level = 4 // L4: chat history
	LevelOther  Level = 5 // L5: web_search and other trimmable modules
)

// Module is a single prompt unit in the IDE. Kind is the compiled-in
// discriminator (see catalog.go); Collection carries the source target for
// rag/distilled kinds. There is no user-facing macro layer: placeholders are
// provided per-module by the compiled catalog.
type Module struct {
	ID      string `json:"id"`
	Title   string `json:"title,omitempty"`
	Kind    string `json:"kind"` // system | time_anchor | character | distilled | rag | web_search | chat | note
	Role    string `json:"role"` // system | user | assistant
	Order   int    `json:"order"`
	Enabled bool   `json:"enabled"`
	Level   Level  `json:"level"`
	// Floor is the minimum number of items kept regardless of budget (list
	// modules: distilled slots, RAG hits; chat turns). 0 = kind default.
	Floor      int    `json:"floor,omitempty"`
	Collection string `json:"collection,omitempty"`
	Template   string `json:"template,omitempty"`
	// EvictPriority orders modules inside the same Level: lower is evicted
	// first. nil = infer from Kind so heterogeneous lists never share one
	// 0..1 scale.
	EvictPriority *int `json:"evict_priority,omitempty"`
	// KeepTurns is how many turns a one-shot web_search result stays in
	// the context, counted from the turn the search ran on. 0 = that turn
	// only. Only meaningful for the web_search kind.
	KeepTurns int `json:"keep_turns,omitempty"`
	// FloorChars is a minimum character floor for single-text trimmable
	// modules (web_search): under pressure the block is truncated to this
	// many characters instead of being dropped outright.
	FloorChars int    `json:"floor_chars,omitempty"`
	Budget     Budget `json:"budget"`
	// Content is resolved text for this turn (after source fetch +
	// template render). Empty means "use Template as-is" or "filled from a
	// list source at assemble time".
	Content string `json:"content,omitempty"`
}

// Budget per module. Max=0 means no cap; Min is retained for data
// compatibility but the engine does not use it.
type Budget struct {
	Max int `json:"max"` // 0 = no cap
	Min int `json:"min,omitempty"`
}

// ContextConfig is the input-side budget. MaxInput/Headroom are fixed by
// DefaultConfig; HistoryMinTurns is the default chat floor (a chat module's
// own Floor overrides it).
type ContextConfig struct {
	MaxInput        int `json:"max_input_tokens"`
	Headroom        int `json:"headroom"`
	HistoryMinTurns int `json:"history_min_turns"`
}

// DefaultConfig: fixed 16k max input, 4k headroom, keep >= 4 turns.
func DefaultConfig() ContextConfig {
	return ContextConfig{MaxInput: FixedMaxInput, Headroom: FixedHeadroom, HistoryMinTurns: 4}
}

// Message is an OpenAI-style chat message. ImageTokens carries the estimated
// cost of the images actually sent on this turn so the budget engine reserves
// room for the multimodal payload it cannot see in Content.
type Message struct {
	Role        string `json:"role"`
	Content     string `json:"content"`
	ImageTokens int    `json:"image_tokens,omitempty"`
}

// Item is one evictable unit inside an L2+ list block (a chat turn, a distilled
// slot, a RAG hit...). EvictRank is a normalised 0..1 score where LOWER is
// evicted first; it is only used for non-chat lists (chat is ranked by age).
type Item struct {
	Role        string  `json:"role,omitempty"`
	Text        string  `json:"text"`
	ImageTokens int     `json:"image_tokens,omitempty"`
	EvictRank   float64 `json:"evict_rank,omitempty"`
}

// ItemList binds evictable items to a block id (chat blocks build their list
// from Input.Turns instead).
type ItemList struct {
	BlockID       string
	Items         []Item
	Floor         int  // min items to keep
	FloorFromHead bool // true: protect the first N items (best-scored first)
	Weight        float64
}

// ModuleUsage is per-module audit info.
type ModuleUsage struct {
	ID          string `json:"id"`
	Role        string `json:"role"`
	Order       int    `json:"order"`
	Level       int    `json:"level"`
	Tokens      int    `json:"tokens"`
	Truncated   bool   `json:"truncated"`
	Evicted     int    `json:"evicted,omitempty"` // number of items dropped from this list module
	DroppedNote string `json:"dropped_note,omitempty"`
}

// AssembleResult is what gets sent to the provider + saved to audit.
type AssembleResult struct {
	Messages   []Message     `json:"messages"`
	Modules    []ModuleUsage `json:"modules"`
	TotalTok   int           `json:"total_tokens"`
	BudgetTok  int           `json:"budget_tokens"` // effective trim target (soft target = max input - headroom)
	Window     int           `json:"window"`        // max_input_tokens (hard ceiling)
	Headroom   int           `json:"headroom,omitempty"`
	Overflow   bool          `json:"overflow"`
	Dropped    []string      `json:"dropped"`
	PromptText string        `json:"prompt_text"`
	// Sanitize is non-nil whenever a Cleaner was supplied to Input (i.e.
	// context_sanitize is enabled). It reports exactly what was stripped so
	// the audit page can show "what the model saw" == "what was cleaned".
	Sanitize *SanitizeReport `json:"sanitize,omitempty"`
}

// SanitizeReport records the per-turn symbol cleaning the Cleaner performed.
// It is only populated when Sanitize is enabled; audit renders it so the
// operator can verify the cleaning is correct (not over- or under-stripping).
type SanitizeReport struct {
	Enabled      bool                 `json:"enabled"`
	TotalDropped int                  `json:"total_dropped"`
	ByCategory   map[string]int       `json:"by_category"`
	PerMessage   []SanitizeReportItem `json:"per_message,omitempty"`
}

// SanitizeReportItem is one before/after sample for a single emitted turn.
// before is the raw text, after is what the model actually received.
type SanitizeReportItem struct {
	ModuleID string `json:"module_id"`
	Role     string `json:"role"`
	Index    int    `json:"index"`
	Before   string `json:"before"`
	After    string `json:"after"`
	Dropped  int    `json:"dropped"`
}

// Input is the full assemble request.
type Input struct {
	Modules []Module
	Cfg     ContextConfig
	Turns   []Message  // structured chat history, oldest first (newest last)
	Lists   []ItemList // extra evictable list sources (RAG hits, distilled slots)
	// Sanitize, when non-nil, strips unwanted symbols (emoji/kaomoji/rare
	// glyphs) from every chat turn and non-chat list item BEFORE it is counted
	// toward the budget and emitted. Cleaning happens here (the single choke
	// point) so token estimates and the emitted payload always match.
	Sanitize *sanitize.Engine
}

// EstimateTokens is a script-aware heuristic: CJK/kana/hangul runs count
// ~1 token per rune, other text ~4 runes per token. Much closer than a flat
// len/4 for Chinese, and calibrated against upstream usage in Audit.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range s {
		if isWide(r) {
			cjk++
		} else {
			other++
		}
	}
	return ScaleTokens(cjk + (other+3)/4)
}

func isWide(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F, // hangul jamo
		r >= 0x2E80 && r <= 0x303F, // CJK radicals .. CJK symbols/punct
		r >= 0x3040 && r <= 0x30FF, // hiragana + katakana
		r >= 0x3130 && r <= 0x318F, // hangul compatibility jamo
		r >= 0x3400 && r <= 0x4DBF, // CJK ext A
		r >= 0x4E00 && r <= 0x9FFF, // CJK unified
		r >= 0xAC00 && r <= 0xD7AF, // hangul syllables
		r >= 0xF900 && r <= 0xFAFF, // CJK compatibility ideographs
		r >= 0xFF00 && r <= 0xFF60: // fullwidth forms
		return true
	}
	return false
}

// msgOverhead approximates the per-message role/format overhead.
const msgOverhead = 4

// l2List is the runtime form of an evictable list (Level >= 2).
type l2List struct {
	id          string
	role        string
	order       int
	level       Level
	isChat      bool
	tmpl        string
	items       []Item
	orig        []string // parallel to items: pre-sanitized text (audit before/after)
	tok         []int
	rank        []float64
	protected   []bool
	keep        []bool
	weight      float64
	priority    int
	moduleFloor int // chat module floor in turns (0 = use cfg.HistoryMinTurns)
	floorChars  int // single-text character floor (web_search)
	sumAll      int
}

// resolvePriority returns the tiebreak inside one Level (lower = evicted
// first): chat(0) -> RAG(1) -> distilled(2).
func resolvePriority(m Module) int {
	if m.EvictPriority != nil {
		return *m.EvictPriority
	}
	switch m.Kind {
	case "chat", "web_search":
		return 0
	case "rag":
		return 1
	case "distilled":
		return 2
	}
	return 1
}

// effectiveLevel treats a zero/negative level as L1 locked (legacy safety).
func effectiveLevel(l Level) Level {
	if l <= 0 {
		return LevelLocked
	}
	return l
}

// Assemble builds the final prompt.
func Assemble(in Input) AssembleResult {
	cfg := in.Cfg
	if cfg.MaxInput <= 0 {
		cfg.MaxInput = FixedMaxInput
	}
	if cfg.Headroom < 0 {
		cfg.Headroom = 0
	}
	if cfg.Headroom >= cfg.MaxInput {
		cfg.Headroom = cfg.MaxInput / 4
	}
	minTurns := cfg.HistoryMinTurns
	if minTurns <= 0 {
		minTurns = 4
	}
	minMsgs := minTurns * 2

	// Input-only budget: the hard ceiling is MaxInput, the working target
	// leaves Headroom free. Floors may use the headroom; nothing edits output.
	hardLimit := cfg.MaxInput
	softTarget := hardLimit - cfg.Headroom
	if softTarget < 1 {
		softTarget = 1
	}

	var dropped []string

	// Sanitize (when set) strips unwanted symbols from every trimmable list
	// item before its tokens are counted and it is emitted.
	cleaner := in.Sanitize
	var cleanStats = sanitize.Stats{ByCategory: map[string]int{}}

	lockedText := map[string]string{}
	lockedTok := map[string]int{}
	l2byID := map[string]*l2List{}
	var l2order []string

	listByID := map[string]ItemList{}
	for _, il := range in.Lists {
		listByID[il.BlockID] = il
	}

	// Enabled modules in prompt order (also the emission order later).
	ordered := make([]Module, 0, len(in.Modules))
	for _, b := range in.Modules {
		if !b.Enabled {
			dropped = append(dropped, b.ID+" (disabled)")
			continue
		}
		ordered = append(ordered, b)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Order < ordered[j].Order })

	// Classify modules into L1 (locked) and trimmable lists (L2+).
	for _, b := range ordered {
		lvl := effectiveLevel(b.Level)
		if b.Kind == "chat" {
			items := make([]Item, len(in.Turns))
			for i, t := range in.Turns {
				items[i] = Item{Role: t.Role, Text: t.Content, ImageTokens: t.ImageTokens}
			}
			l2byID[b.ID] = &l2List{id: b.ID, role: b.Role, order: b.Order, level: lvl, isChat: true, items: items, weight: 1, priority: resolvePriority(b), moduleFloor: b.Floor}
			l2order = append(l2order, b.ID)
			continue
		}
		if il, ok := listByID[b.ID]; ok {
			l := &l2List{id: b.ID, role: b.Role, order: b.Order, level: lvl, tmpl: b.Template, items: il.Items, weight: il.Weight, priority: resolvePriority(b), floorChars: b.FloorChars}
			if l.weight <= 0 {
				l.weight = 1
			}
			n := len(l.items)
			l.protected = make([]bool, n)
			f := il.Floor
			if f > n {
				f = n
			}
			if il.FloorFromHead {
				for i := 0; i < f; i++ {
					l.protected[i] = true
				}
			} else {
				for i := n - f; i < n; i++ {
					if i >= 0 {
						l.protected[i] = true
					}
				}
			}
			l2byID[b.ID] = l
			l2order = append(l2order, b.ID)
			continue
		}
		// Fixed text block.
		text := b.Content
		if text == "" {
			text = b.Template
		}
		if strings.TrimSpace(text) == "" {
			dropped = append(dropped, b.ID+" (empty)")
			continue
		}
		// Unresolved macro with no resolved content means no source filled it
		// (e.g. distilled/rag not wired). Sending the literal "{{...}}" would
		// pollute the prompt, so drop it.
		if b.Content == "" && strings.Contains(text, "{{") {
			dropped = append(dropped, b.ID+" (unresolved)")
			continue
		}
		if m := b.Budget.Max; m > 0 && EstimateTokens(text) > m {
			text = truncateToTokens(text, m, keepHead(b.Kind))
		}
		if lvl == LevelLocked {
			lockedText[b.ID] = text
			lockedTok[b.ID] = EstimateTokens(text)
			continue
		}
		// A fixed trimmable block is a one-item evictable list. FloorChars
		// gives it a guaranteed minimum text size (web_search).
		l := &l2List{
			id: b.ID, role: b.Role, order: b.Order, level: lvl,
			items: []Item{{Text: text}}, weight: 0.5, priority: resolvePriority(b), floorChars: b.FloorChars,
		}
		l2byID[b.ID] = l
		l2order = append(l2order, b.ID)
	}

	// Chat floor: module Floor (turns) overrides cfg.HistoryMinTurns.
	chatMinMsgs := minMsgs
	for _, id := range l2order {
		l := l2byID[id]
		if !l.isChat || l.moduleFloor <= 0 {
			continue
		}
		chatMinMsgs = l.moduleFloor * 2
		break
	}

	// Prepare trimmable lists (tokens + eviction rank + protected floor).
	for _, id := range l2order {
		l := l2byID[id]
		n := len(l.items)
		l.tok = make([]int, n)
		l.rank = make([]float64, n)
		l.keep = make([]bool, n)
		if l.protected == nil {
			l.protected = make([]bool, n)
		}
		for i := range l.items {
			origText := l.items[i].Text
			text := origText
			var cs sanitize.Stats
			if cleaner != nil {
				text, cs = cleaner.Clean(origText)
				cleanStats.TotalDropped += cs.TotalDropped
				for cat, cnt := range cs.ByCategory {
					cleanStats.ByCategory[cat] += cnt
				}
			}
			// Keep the pre-sanitized text for chat turns so the audit can
			// render a before/after sample of what was stripped.
			if cleaner != nil && l.isChat && l.orig == nil {
				l.orig = make([]string, n)
			}
			if cleaner != nil && l.isChat {
				l.orig[i] = origText
			}
			l.items[i].Text = text
			l.tok[i] = EstimateTokens(text) + l.items[i].ImageTokens
			if l.isChat {
				l.tok[i] += msgOverhead
			}
			l.keep[i] = true
			l.sumAll += l.tok[i]
		}
		if l.floorChars > 0 && !l.isChat && n == 1 {
			// A single-text block already at or below its char floor can
			// never be shrunk further, so protect it up front.
			if len([]rune(l.items[0].Text)) <= l.floorChars {
				l.protected[0] = true
			}
		}
		if l.isChat {
			if n > 1 {
				for i := range l.items {
					l.rank[i] = float64(i) / float64(n-1)
				}
			} else if n == 1 {
				l.rank[0] = 1
			}
			f := chatMinMsgs
			if f > n {
				f = n
			}
			for i := n - f; i < n; i++ {
				if i >= 0 {
					l.protected[i] = true
				}
			}
		} else if n > 1 {
			mn, mx := math.Inf(1), math.Inf(-1)
			for i := range l.items {
				r := l.items[i].EvictRank
				if r < mn {
					mn = r
				}
				if r > mx {
					mx = r
				}
			}
			for i := range l.items {
				if mx > mn {
					l.rank[i] = (l.items[i].EvictRank - mn) / (mx - mn)
				} else {
					l.rank[i] = 0
				}
			}
		} else {
			l.rank[0] = 1
		}
	}

	// Totals.
	lockedTotal := 0
	for _, id := range lockedText {
		lockedTotal += lockedTok[id]
	}
	l2Total := 0
	for _, id := range l2order {
		l2Total += l2byID[id].sumAll
	}

	// Trim target is the fixed soft target (MaxInput - Headroom). Floors are
	// never evicted; if floors alone exceed the soft target they stay and use
	// the headroom up to the hard MaxInput ceiling.
	trimTarget := softTarget
	l2Target := trimTarget - lockedTotal
	if l2Target < 0 {
		l2Target = 0
	}
	overflow := lockedTotal > hardLimit
	target := l2Target

	// Evict trimmable items until they fit the target. Eviction order:
	// highest Level first (L5/L6 -> L4 chat -> L3 RAG -> L2 distilled), then
	// lower EvictPriority, then lower weighted rank.
	cur := l2Total
	for cur > target {
		var bi *l2List
		bii := -1
		bestLvl := Level(-1)
		bestP := 0
		bestER := 0.0
		for _, id := range l2order {
			l := l2byID[id]
			for i := range l.items {
				if !l.keep[i] || l.protected[i] {
					continue
				}
				er := l.rank[i] * l.weight
				if bi == nil || l.level > bestLvl ||
					(l.level == bestLvl && (l.priority < bestP ||
						(l.priority == bestP && er < bestER))) {
					bi, bii, bestLvl, bestP, bestER = l, i, l.level, l.priority, er
				}
			}
		}
		if bi == nil {
			break
		}
		// Character floor (web_search): shrink to FloorChars instead of
		// dropping the block, then never select it again.
		if bi.floorChars > 0 && !bi.isChat {
			curText := bi.items[bii].Text
			runes := []rune(curText)
			if len(runes) > bi.floorChars {
				newText := string(runes[:bi.floorChars]) + "…"
				oldTok := bi.tok[bii]
				newTok := EstimateTokens(newText)
				if newTok >= oldTok {
					bi.protected[bii] = true
					continue
				}
				bi.items[bii].Text = newText
				bi.tok[bii] = newTok
				bi.sumAll -= oldTok - newTok
				cur -= oldTok - newTok
			}
			bi.protected[bii] = true
			continue
		}
		bi.keep[bii] = false
		cur -= bi.tok[bii]
	}
	// Re-add pass: greedy eviction is indivisible, so fill leftover room with
	// the most valuable evicted items (lowest Level first = most protected,
	// then higher priority, then higher rank) so budget is not left unused.
	if cur < target {
		for {
			var bi *l2List
			bii := -1
			bestLvl := Level(999)
			bestP := -1
			bestER := -1.0
			for _, id := range l2order {
				l := l2byID[id]
				for i := range l.items {
					if l.keep[i] || l.tok[i] > target-cur {
						continue
					}
					er := l.rank[i] * l.weight
					if bi == nil || l.level < bestLvl ||
						(l.level == bestLvl && (l.priority > bestP ||
							(l.priority == bestP && er > bestER))) {
						bi, bii, bestLvl, bestP, bestER = l, i, l.level, l.priority, er
					}
				}
			}
			if bi == nil {
				break
			}
			bi.keep[bii] = true
			cur += bi.tok[bii]
		}
	}

	// Emit messages in block order.
	var msgs []Message
	var sb strings.Builder
	var usage []ModuleUsage
	total := 0

	var report *SanitizeReport
	if cleaner != nil && cleaner.Enabled() {
		report = &SanitizeReport{
			Enabled:      true,
			TotalDropped: cleanStats.TotalDropped,
			ByCategory:   cleanStats.ByCategory,
		}
	}

	writeHeader := func(id string, order int) {
		sb.WriteString("----- [" + id + " order=" + itoa(order) + "] -----\n")
	}

	for _, b := range ordered {
		id := b.ID
		if l, ok := l2byID[id]; ok {
			if l.isChat {
				kept := 0
				any := false
				for i := range l.items {
					if !l.keep[i] {
						continue
					}
					any = true
					kept += l.tok[i]
					msgs = append(msgs, Message{Role: l.items[i].Role, Content: l.items[i].Text, ImageTokens: l.items[i].ImageTokens})
					sb.WriteString(l.items[i].Role + ": " + l.items[i].Text + "\n")
					if report != nil && l.orig != nil {
						before := l.orig[i]
						after, cs := cleaner.Clean(before)
						if cs.TotalDropped > 0 {
							report.PerMessage = append(report.PerMessage, SanitizeReportItem{
								ModuleID: id,
								Role:     l.items[i].Role,
								Index:    i,
								Before:   before,
								After:    after,
								Dropped:  cs.TotalDropped,
							})
						}
					}
				}
				if any {
					total += kept
					ev := 0
					for i := range l.items {
						if !l.keep[i] {
							ev++
						}
					}
					usage = append(usage, ModuleUsage{ID: id, Role: b.Role, Order: b.Order, Level: int(l.level), Tokens: kept, Truncated: kept < l.sumAll, Evicted: ev})
				}
				continue
			}
			var parts []string
			for i := range l.items {
				if l.keep[i] {
					parts = append(parts, l.items[i].Text)
				}
			}
			if len(parts) > 0 {
				content := renderListContent(l.tmpl, strings.Join(parts, "\n\n"))
				tk := EstimateTokens(content)
				msgs = append(msgs, Message{Role: b.Role, Content: content})
				total += tk
				usage = append(usage, ModuleUsage{ID: id, Role: b.Role, Order: b.Order, Level: int(l.level), Tokens: tk, Truncated: len(parts) < len(l.items), Evicted: len(l.items) - len(parts)})
				writeHeader(id, b.Order)
				sb.WriteString(content + "\n\n")
			} else if l.sumAll > 0 {
				dropped = append(dropped, id+" (evicted)")
			}
			continue
		}
		// Fixed L1 (locked).
		if text, ok := lockedText[id]; ok {
			msgs = append(msgs, Message{Role: b.Role, Content: text})
			total += lockedTok[id]
			usage = append(usage, ModuleUsage{ID: id, Role: b.Role, Order: b.Order, Level: int(LevelLocked), Tokens: lockedTok[id]})
			writeHeader(id, b.Order)
			sb.WriteString(text + "\n\n")
		}
	}

	if total > hardLimit {
		overflow = true
	}

	return AssembleResult{
		Messages:   msgs,
		Modules:    usage,
		TotalTok:   total,
		BudgetTok:  trimTarget,
		Window:     hardLimit,
		Headroom:   cfg.Headroom,
		Overflow:   overflow,
		Dropped:    dropped,
		PromptText: sb.String(),
		Sanitize:   report,
	}
}

// renderListContent substitutes joined items into a list block template.
func renderListContent(tmpl, joined string) string {
	if joined == "" {
		return ""
	}
	if tmpl == "" {
		return joined
	}
	if strings.Contains(tmpl, "{{rag}}") {
		return strings.ReplaceAll(tmpl, "{{rag}}", joined)
	}
	if strings.Contains(tmpl, "{{items}}") {
		return strings.ReplaceAll(tmpl, "{{items}}", joined)
	}
	if strings.Contains(tmpl, "{{") {
		return tmpl + "\n" + joined
	}
	return joined
}

// keepHead reports whether truncation should preserve the beginning
// (RAG hits are best-first; distilled slots keep their head).
func keepHead(kind string) bool {
	switch kind {
	case "rag", "distilled":
		return true
	}
	return false
}

// truncateToTokens keeps at most tok estimated tokens. keepHead=true cuts
// the tail, otherwise cuts the head (keeping the most recent).
func truncateToTokens(s string, tok int, head bool) string {
	if tok <= 0 {
		return ""
	}
	if EstimateTokens(s) <= tok {
		return s
	}
	runes := []rune(s)
	keep := estimateRuneBudget(s, tok)
	if keep >= len(runes) {
		return s
	}
	if head {
		return string(runes[:keep]) + "\n[...truncated...]"
	}
	return "[...truncated...]\n" + string(runes[len(runes)-keep:])
}

// estimateRuneBudget approximates how many runes fit in tok tokens using the
// same script ratio as EstimateTokens.
func estimateRuneBudget(s string, tok int) int {
	total := EstimateTokens(s)
	if total <= 0 {
		return 0
	}
	runes := len([]rune(s))
	budget := runes * tok / total
	if budget < 1 {
		budget = 1
	}
	return budget
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [16]byte
	p := len(b)
	for n > 0 {
		p--
		b[p] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		p--
		b[p] = '-'
	}
	return string(b[p:])
}
