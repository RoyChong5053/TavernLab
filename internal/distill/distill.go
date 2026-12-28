// Package distill implements the Distilled Memory feature (ported from the
// SillyTavern "Distilled-Memory" extension): recent chat is periodically
// distilled by the LLM into a compact, dated personal record that is injected
// into the prompt as two blocks: `distilled_state` (L1, always present) and
// `distilled_log` (L2, oldest whole days evicted by the engine under budget).
//
// Design (2026-10-13 v3 — generic sections): the record is a set of named
// sections, each holding dated lines. `[STATE]` is the only L1 (constant)
// section; every other section is dated, append-only and evicted oldest-first.
// Section names are free-form ([LOG], [INSIGHT], [MONEY], [ITEM], ...): the
// per-character prompt tells the model which to emit, and the WebUI renders one
// box per section. The LLM stays a pure *extractor* of deltas; the application
// owns the database (append + deterministic retention), so it can neither
// delete history nor grow without bound.
//
// Storage is per-character and file-based so data/ stays rclone-friendly:
//
//	characters/<name>/distilled.md        [USER STATE] + named sections
//	characters/<name>/distilled.meta.json last-run bookkeeping
package distill

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RoyChong5053/TavernLab/internal/store"
)

// DefaultLogPrompt is the L2 user-log extractor (run every few user turns).
// {{user}} / {{isodate}} / {{weekday}} / {{time}} / {{timezone}} are filled at
// run time in the user's timezone. The prompt deliberately forbids chat-style
// replies: the free auto-agent models occasionally slip into roleplay when fed
// a long roleplay conversation, and strict code-side validation rejects any
// non-entry output.
const DefaultLogPrompt = `You are {{user}}'s activity-log extractor. You are NOT a chat partner: never reply to, continue, or roleplay the conversation. You do not manage, prune, or rewrite old records. You only write new timestamped activity log lines.

## Input
- [Recent Logs]: the tail of the user log already written. Read it for CONTINUITY, not to repeat.
- [Movement]: {{user}}'s staypoints from GPS, already humanised. EVIDENCE ONLY — never a fact source on its own.
- [New Messages]: the conversation since your last log extraction.
- LIVE TIMESTAMP: {{isodate}} ({{weekday}}) {{time}} ({{timezone}}).

## What to record
- Facts {{user}} explicitly states or does. Ignore the assistant's words, roleplay, hypotheticals, plans, and weak confirmations.
- [Movement] may CORROBORATE and ENRICH those facts: a place can disambiguate what was said ("grabbed food" while a 25-min stay is logged at a restaurant), a duration can make it concrete ("worked overtime" during a 6-hour stay), a departure can date an event.
- When movement and words agree, write the richer single line: name the place and the duration inside the event.
- When they conflict, {{user}}'s own words WIN. Never let GPS overwrite what was actually said.
- A staypoint is a place {{user}} was, never a place they intend to go, want to go, or are thinking about. Plans live only in what {{user}} says.

## What NOT to record
- NEVER write a movement trace as its own line. No "[14:47] moving", no "[14:50-15:20] stayed at X", no place list, no coordinates. Movement belongs INSIDE an event that the messages already justify.
- Do not create an event from movement alone. If the messages say nothing and movement shows nothing notable, emit no entries.
- Output ONLY new information. Do NOT repeat anything in [Recent Logs].
- Never mention [Movement] itself: no "according to GPS", no "the staypoint data". Write as plain fact.
- NEVER delete, trim, summarise away, or add commentary. The application handles size and retention.

## Format
- Dates are ALWAYS DD-MM-YYYY. The message timestamps you see are ISO (YYYY-MM-DD) — convert them.
- One event per line, in {{user}}'s own voice. No bullets, no sub-lines, no Markdown, no bold, no headings other than the required [LOG] header. Prefer a concrete noun over an abstraction: "grabbed dinner at Petronas, 30 minutes" over "ate".

## Output (exact format, nothing else)
[LOG]
[DD-MM-YYYY HH:MM] <event>

If there is no new event, output exactly:
[LOG]`

// DefaultPrompt is kept as the legacy name used by older settings files.
const DefaultPrompt = DefaultLogPrompt

// DefaultStatePrompt is the L1 user-state summariser. It runs less often and
// reads the already-clean user log, producing one concise per-day summary that
// is updated in place when new log lines arrive for that day.
const DefaultStatePrompt = `You are {{user}}'s daily-summary writer. You are NOT a chat partner: never reply to, continue, or roleplay the conversation. You read the user's clean activity log and write a concise diary-style summary per day.

## Input
- [Current State]: the existing one-line-per-day summaries (L1).
- [Recent Logs]: the clean user activity log entries to summarise (L2).
- LIVE TIMESTAMP: {{isodate}} ({{weekday}}) {{time}} ({{timezone}}).

## Rules
- Summarise ONLY what the user did, felt, or experienced, based on [Recent Logs]. Never invent facts.
- One line per day, short and concise (prefer 30–120 Chinese characters). Capture the main activities/events/mood of that day, not every minor detail.
- If [Current State] already has a summary for a day and new logs add to it, rewrite that day's line as an updated summary that includes both the old summary and the new activity. Do not duplicate the day.
- Output only days that are new or changed. Keep all other days unchanged.
- Dates are ALWAYS DD-MM-YYYY. One line per day, no bullets, no sub-lines, no Markdown.

## Output (exact format, nothing else)
[STATE]
[DD-MM-YYYY] <updated concise summary of that day>

If nothing changed, output exactly:
[STATE]`

// Meta is distillation bookkeeping for one character. Logs and state now run
// on independent schedules with separate cursors: the log distiller consumes
// chat messages, the state summariser consumes the clean log and only needs a
// chat cursor to count user turns since its own last run.
type Meta struct {
	// Legacy fields kept for compatibility with old meta files / UI.
	LastRun          string `json:"last_run,omitempty"`
	LastIndex        int    `json:"last_index"` // legacy combined cursor
	UserTurns        int    `json:"user_turns"` // legacy
	Runs             int    `json:"runs"`
	LastStatus       string `json:"last_status,omitempty"`
	LastVectorize    string `json:"last_vectorize,omitempty"`
	LastVectorizeErr string `json:"last_vectorize_error,omitempty"`

	LogLastIndex    int    `json:"log_last_index,omitempty"`
	LogTurns        int    `json:"log_turns,omitempty"`
	LogRuns         int    `json:"log_runs,omitempty"`
	LastLogRun      string `json:"last_log_run,omitempty"`
	LastLogStatus   string `json:"last_log_status,omitempty"`
	StateLastIndex  int    `json:"state_last_index,omitempty"`
	StateTurns      int    `json:"state_turns,omitempty"`
	StateRuns       int    `json:"state_runs,omitempty"`
	LastStateRun    string `json:"last_state_run,omitempty"`
	LastStateStatus string `json:"last_state_status,omitempty"`
}

func dir(root, char string) string {
	return filepath.Join(root, "characters", store.CleanSession(char))
}
func sheetPath(root, char string) string { return filepath.Join(dir(root, char), "distilled.md") }
func metaPath(root, char string) string  { return filepath.Join(dir(root, char), "distilled.meta.json") }

// Load returns the current record ("" when none yet).
func Load(root, char string) string {
	b, err := os.ReadFile(sheetPath(root, char))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Save writes the record.
func Save(root, char, sheet string) error {
	if err := os.MkdirAll(dir(root, char), 0o755); err != nil {
		return err
	}
	return os.WriteFile(sheetPath(root, char), []byte(strings.TrimSpace(sheet)+"\n"), 0o644)
}

// LoadMeta reads bookkeeping (zero value when absent).
func LoadMeta(root, char string) Meta {
	var m Meta
	b, err := os.ReadFile(metaPath(root, char))
	if err != nil {
		return m
	}
	_ = json.Unmarshal(b, &m)
	// Migrate the old single cursor into both independent cursors on first
	// load, so an upgrade does not replay the whole chat into the log distiller.
	if m.LogLastIndex == 0 && m.LastIndex > 0 {
		m.LogLastIndex = m.LastIndex
	}
	if m.StateLastIndex == 0 && m.LastIndex > 0 {
		m.StateLastIndex = m.LastIndex
	}
	return m
}

// SaveMeta writes bookkeeping.
func SaveMeta(root, char string, m Meta) error {
	if err := os.MkdirAll(dir(root, char), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return os.WriteFile(metaPath(root, char), b, 0o644)
}

// FormatTimeline renders messages in the extractor's input shape:
// `**Speaker** [DD-MM-YYYY HH:MM]: text`. DD-MM-YYYY matches the output format
// so models do not have to translate (they were silently emitting ISO dates,
// which the old parser then dropped).
func FormatTimeline(char, userName string, msgs []store.ChatMessage) string {
	if userName == "" {
		userName = "user"
	}
	var sb strings.Builder
	for _, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		speaker := userName
		if m.Role == "assistant" {
			speaker = char
		}
		ts := m.Time
		if t, err := time.Parse(time.RFC3339, m.Time); err == nil {
			ts = t.Format("02-01-2006 15:04")
		}
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		// The distiller only records facts the user states; long assistant
		// roleplay replies are capped hard so they neither bloat the input nor
		// tempt a small free model into continuing the roleplay.
		if m.Role == "assistant" && utf8.RuneCountInString(text) > 400 {
			text = string([]rune(text)[:400]) + " …"
		}
		sb.WriteString("**" + speaker + "** [" + ts + "]: " + text + "\n")
	}
	return strings.TrimSpace(sb.String())
}

// ---- generic sections ------------------------------------------------------
//
// The record is a set of named sections, each holding dated lines. A line
// `[DD-MM-YYYY] text` is a per-day "state" line (within its section a newer
// line for the same day replaces the older one); a line
// `[DD-MM-YYYY HH:MM] text` is a timestamped log line (deduped by date+time).
// Section names are free-form ([STATE], [LOG], [INSIGHT], [MONEY], ...); the
// prompt decides which the model emits and the app parses them generically.
// Dates are accepted as DD-MM-YYYY (canonical) or ISO YYYY-MM-DD and normalised
// to DD-MM-YYYY on parse, so a model's format slip cannot silently drop entries.

// Entry is one parsed, dated line.
type Entry struct {
	Tag  string `json:"tag"`
	Date string `json:"date"`           // canonical DD-MM-YYYY
	Time string `json:"time,omitempty"` // HH:MM, empty for per-day state lines
	Text string `json:"text"`
}

func (e Entry) key() string {
	if e.Time == "" {
		return e.Date
	}
	return e.Date + " " + e.Time
}

// Line renders the canonical "[date (time)] text" line.
func (e Entry) Line() string {
	if e.Time != "" {
		return "[" + e.Date + " " + e.Time + "] " + e.Text
	}
	return "[" + e.Date + "] " + e.Text
}

var (
	entryRe   = regexp.MustCompile(`^\[(\d{2}-\d{2}-\d{4}|\d{4}-\d{2}-\d{2})(?: (\d{2}:\d{2}))?\]\s*(.*)$`)
	headerRe  = regexp.MustCompile(`^\[([A-Z][A-Z0-9_ ]*)\]\s*$`)
	dateishRe = regexp.MustCompile(`^\[\d{2,4}[-/]\d{1,2}[-/]\d{2,4}`)
)

// normalizeDate converts a DD-MM-YYYY or YYYY-MM-DD date to canonical
// DD-MM-YYYY, reporting whether it was a valid date.
func normalizeDate(d string) (string, bool) {
	if len(d) != 10 {
		return "", false
	}
	if d[2] == '-' && d[5] == '-' {
		if _, err := time.Parse("02-01-2006", d); err == nil {
			return d, true
		}
	}
	if d[4] == '-' && d[7] == '-' {
		if t, err := time.Parse("2006-01-02", d); err == nil {
			return t.Format("02-01-2006"), true
		}
	}
	return "", false
}

func dateOrder(d string) string {
	if t, err := time.Parse("02-01-2006", d); err == nil {
		return t.Format("2006-01-02")
	}
	return d
}

// normalizeTag canonicalises a section header ("USER STATE" -> "STATE").
func normalizeTag(t string) string {
	t = strings.ToUpper(strings.TrimSpace(t))
	t = strings.Join(strings.Fields(t), " ")
	if t == "USER STATE" {
		return "STATE"
	}
	return t
}

// sectionHeader renders a section's canonical header line (STATE keeps the
// legacy "[USER STATE]" spelling).
func sectionHeader(tag string) string {
	if tag == "STATE" {
		return "[USER STATE]"
	}
	return "[" + tag + "]"
}

// ParseStrictDelta parses a model response as an exact, line-oriented delta.
// It is deliberately much stricter than parseSheet: any prose/Markdown/roleplay
// line makes the whole response invalid. This is the guard that stops a free
// model from roleplaying the conversation (previously any output with one
// timestamped line was accepted as a valid memory, or retried twice when it was
// not).
//
// For a log delta every entry must carry a timestamp and live under [LOG].
// For a state delta every entry must be a per-day line (no timestamp) under
// [STATE]/[USER STATE]. A response containing only the required header is a
// valid "no change" delta.
func ParseStrictDelta(str string, wantTag string) ([]Entry, error) {
	wantTag = normalizeTag(wantTag)
	str = strings.TrimSpace(str)
	if str == "" {
		return nil, fmt.Errorf("empty response")
	}
	if strings.HasPrefix(str, "```") || strings.Contains(str, "**") {
		return nil, fmt.Errorf("response looks like prose/markdown, not memory lines")
	}
	var out []Entry
	tag := ""
	sawHeader := false
	for _, raw := range strings.Split(str, "\n") {
		t := strings.TrimSpace(raw)
		if t == "" || strings.HasPrefix(t, "[End of") {
			continue
		}
		if h := headerRe.FindStringSubmatch(t); h != nil {
			tag = normalizeTag(h[1])
			if tag != wantTag {
				return nil, fmt.Errorf("unexpected section [%s] (want [%s])", tag, wantTag)
			}
			sawHeader = true
			continue
		}
		m := entryRe.FindStringSubmatch(t)
		if m == nil {
			return nil, fmt.Errorf("unexpected non-entry line: %s", excerptLine(t))
		}
		d, ok := normalizeDate(m[1])
		if !ok {
			return nil, fmt.Errorf("invalid date in line: %s", excerptLine(t))
		}
		if tag != wantTag {
			return nil, fmt.Errorf("entry outside [%s]: %s", wantTag, excerptLine(t))
		}
		body := strings.TrimSpace(m[3])
		if body == "" {
			return nil, fmt.Errorf("empty entry text: %s", excerptLine(t))
		}
		if wantTag == "LOG" && m[2] == "" {
			return nil, fmt.Errorf("log entry missing HH:MM: %s", excerptLine(t))
		}
		if wantTag == "STATE" && m[2] != "" {
			return nil, fmt.Errorf("state entry must be per-day (no time): %s", excerptLine(t))
		}
		out = append(out, Entry{Tag: wantTag, Date: d, Time: m[2], Text: body})
	}
	if !sawHeader {
		return nil, fmt.Errorf("missing [%s] header", wantTag)
	}
	return out, nil
}

func excerptLine(s string) string {
	r := []rune(s)
	if len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return s
}

// ParseLogDelta validates a log-extraction response and returns its entries.
func ParseLogDelta(str string) ([]Entry, error) { return ParseStrictDelta(str, "LOG") }

// ParseStateDelta validates a state-summary response and returns its entries.
func ParseStateDelta(str string) ([]Entry, error) { return ParseStrictDelta(str, "STATE") }

// sheet is the parsed record: an insertion-ordered set of sections keyed by
// (tag, entry key) so a newer line replaces the older one in place.
type sheet struct {
	order []string
	byTag map[string]map[string]Entry
}

func newSheet() *sheet { return &sheet{byTag: map[string]map[string]Entry{}} }

func (s *sheet) add(e Entry) {
	m := s.byTag[e.Tag]
	if m == nil {
		m = map[string]Entry{}
		s.byTag[e.Tag] = m
		s.order = append(s.order, e.Tag)
	}
	m[e.key()] = e
}

func parseSheet(str string) *sheet {
	sh := newSheet()
	tag := ""
	for _, raw := range strings.Split(str, "\n") {
		t := strings.TrimSpace(raw)
		if t == "" || strings.HasPrefix(t, "[End of") {
			continue
		}
		if h := headerRe.FindStringSubmatch(t); h != nil {
			tag = normalizeTag(h[1])
			continue
		}
		m := entryRe.FindStringSubmatch(t)
		if m == nil {
			continue
		}
		d, ok := normalizeDate(m[1])
		if !ok {
			continue
		}
		e := Entry{Date: d, Time: m[2], Text: strings.TrimSpace(m[3])}
		switch {
		case tag != "":
			e.Tag = tag
		case e.Time != "":
			e.Tag = "LOG"
		default:
			e.Tag = "STATE"
		}
		sh.add(e)
	}
	return sh
}

// orderedTags puts STATE first, LOG second, then any other section in the
// order it first appeared.
func (s *sheet) orderedTags() []string {
	out := make([]string, 0, len(s.order))
	seen := map[string]bool{}
	for _, t := range []string{"STATE", "LOG"} {
		if _, ok := s.byTag[t]; ok {
			out = append(out, t)
			seen[t] = true
		}
	}
	for _, t := range s.order {
		if !seen[t] {
			out = append(out, t)
			seen[t] = true
		}
	}
	return out
}

func (s *sheet) tagsExcept(skip ...string) []string {
	skipSet := map[string]bool{}
	for _, t := range skip {
		skipSet[t] = true
	}
	var out []string
	for _, t := range s.order {
		if !skipSet[t] {
			out = append(out, t)
		}
	}
	return out
}

func (s *sheet) entries(tag string) []Entry {
	m := s.byTag[tag]
	if len(m) == 0 {
		return nil
	}
	out := make([]Entry, 0, len(m))
	for _, e := range m {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := dateOrder(out[i].Date), dateOrder(out[j].Date)
		if di != dj {
			return di < dj
		}
		return out[i].Time < out[j].Time
	})
	return out
}

func (s *sheet) render() string {
	var sb strings.Builder
	first := true
	for _, tag := range s.orderedTags() {
		es := s.entries(tag)
		if len(es) == 0 {
			continue
		}
		if !first {
			sb.WriteString("\n")
		}
		first = false
		sb.WriteString(sectionHeader(tag) + "\n")
		for _, e := range es {
			sb.WriteString(e.Line() + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// removeTag drops an empty section from the insertion order.
func (s *sheet) removeTag(tag string) {
	if len(s.byTag[tag]) > 0 {
		return
	}
	delete(s.byTag, tag)
	for i, t := range s.order {
		if t == tag {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// protectKey identifies one entry for retention protection.
func protectKey(tag string, e Entry) string { return tag + "\x00" + e.key() }

// dropOldestExcept removes the single oldest entry whose tag/key is not in
// protected. On the same date a timestamped row sorts before a per-day state
// row; ties between tags are broken deterministically so the result does not
// depend on Go map iteration order. Returns the removed tag and whether
// anything was dropped.
func (s *sheet) dropOldestExcept(protected map[string]bool) (string, bool) {
	var best Entry
	var bestTag, bestKey string
	found := false
	for _, tag := range s.orderedTags() {
		for _, k := range sortedKeys(s.byTag[tag]) {
			if protected[protectKey(tag, s.byTag[tag][k])] {
				continue
			}
			e := s.byTag[tag][k]
			if !found || dateOrder(e.Date) < dateOrder(best.Date) ||
				(dateOrder(e.Date) == dateOrder(best.Date) && e.Time < best.Time) ||
				(dateOrder(e.Date) == dateOrder(best.Date) && e.Time == best.Time &&
					(tag < bestTag || (tag == bestTag && k < bestKey))) {
				best, bestTag, bestKey, found = e, tag, k, true
			}
		}
	}
	if !found {
		return "", false
	}
	delete(s.byTag[bestTag], bestKey)
	s.removeTag(bestTag)
	return bestTag, true
}

func sortedKeys(m map[string]Entry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *sheet) counts() map[string]int {
	out := map[string]int{}
	for tag, m := range s.byTag {
		if len(m) > 0 {
			out[tag] = len(m)
		}
	}
	return out
}

// Merge unions the previous record with an incoming one so a model that drops
// whole days (or individual entries) cannot lose history. For the same
// (section, date[, time]) the newer entry wins; otherwise both are kept. The
// result is re-rendered in canonical chronological order.
func Merge(prev, next string) string {
	a, b := parseSheet(prev), parseSheet(next)
	for _, tag := range b.orderedTags() {
		for _, e := range b.entries(tag) {
			a.add(e)
		}
	}
	return a.render()
}

// ApplyDelta merges an extracted delta into the canonical record. It is the
// same union as Merge (new state replaces that day's state, new log lines are
// appended and deduped by timestamp) — nothing already stored is ever lost.
func ApplyDelta(prev, delta string) string { return Merge(prev, delta) }

// ---- append-only log/state databases --------------------------------------
//
// The split design (2026-12-28): user logs (L2, detailed timestamped events)
// and user state (L1, one concise summary per day) are separate append-only
// JSONL files. Every distillation run appends one slot record; loading folds
// the records into the current view (logs dedup by date+time, state is latest
// per date). Context injection then simply filters by a day window: logs keep
// the newest N days (default 3), state the newest M days (default 7).
//
// distilled.md remains a derived, human-readable snapshot for export/backfill
// and legacy data; legacy [STATE]/[LOG] entries are still read as a fallback.

// LogRecord is one appended log slot (one distillation run).
type LogRecord struct {
	Slot    string  `json:"slot"`
	From    int     `json:"from,omitempty"`
	To      int     `json:"to,omitempty"`
	Entries []Entry `json:"entries"`
}

// StateRecord is one appended state revision (one state run, one or more days).
type StateRecord struct {
	Slot    string  `json:"slot"`
	From    int     `json:"from,omitempty"`
	To      int     `json:"to,omitempty"`
	Entries []Entry `json:"entries"`
}

func logsPath(root, char string) string  { return filepath.Join(dir(root, char), "user_logs.jsonl") }
func statePath(root, char string) string { return filepath.Join(dir(root, char), "user_state.jsonl") }

func appendJSONL(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// AppendLogs appends one log slot and refreshes the derived distilled.md.
func AppendLogs(root, char string, rec LogRecord) error {
	if rec.Slot == "" {
		rec.Slot = time.Now().Format(time.RFC3339)
	}
	for i := range rec.Entries {
		rec.Entries[i].Tag = "LOG"
	}
	if err := appendJSONL(logsPath(root, char), rec); err != nil {
		return err
	}
	return refreshDerived(root, char)
}

// AppendStates appends one state revision and refreshes the derived distilled.md.
func AppendStates(root, char string, rec StateRecord) error {
	if rec.Slot == "" {
		rec.Slot = time.Now().Format(time.RFC3339)
	}
	for i := range rec.Entries {
		rec.Entries[i].Tag = "STATE"
		rec.Entries[i].Time = ""
	}
	if err := appendJSONL(statePath(root, char), rec); err != nil {
		return err
	}
	return refreshDerived(root, char)
}

func sortEntries(es []Entry) {
	sort.SliceStable(es, func(i, j int) bool {
		di, dj := dateOrder(es[i].Date), dateOrder(es[j].Date)
		if di != dj {
			return di < dj
		}
		if es[i].Time != es[j].Time {
			return es[i].Time < es[j].Time
		}
		return es[i].Text < es[j].Text
	})
}

// LoadLogs returns the full folded user log (all time, oldest-first). Legacy
// non-STATE entries in distilled.md are merged in first, then JSONL slots on
// top (same date+time key replaced by the newer record).
func LoadLogs(root, char string) []Entry {
	byKey := map[string]Entry{}
	if sh := parseSheet(Load(root, char)); sh != nil {
		for tag, m := range sh.byTag {
			if tag == "STATE" {
				continue
			}
			for _, e := range m {
				if e.Tag == "" {
					e.Tag = "LOG"
				}
				byKey[e.Tag+"\x00"+e.key()] = e
			}
		}
	}
	if b, err := os.ReadFile(logsPath(root, char)); err == nil {
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" {
				continue
			}
			var rec LogRecord
			if json.Unmarshal([]byte(ln), &rec) != nil {
				continue
			}
			for _, e := range rec.Entries {
				e.Tag = "LOG"
				if _, ok := normalizeDate(e.Date); !ok {
					continue
				}
				byKey["LOG\x00"+e.key()] = e
			}
		}
	}
	out := make([]Entry, 0, len(byKey))
	for _, e := range byKey {
		out = append(out, e)
	}
	sortEntries(out)
	return out
}

// LoadStates returns the folded per-day state (latest record per date wins),
// oldest-first. Legacy [STATE] lines in distilled.md are merged first.
func LoadStates(root, char string) []Entry {
	byDate := map[string]Entry{}
	if sh := parseSheet(Load(root, char)); sh != nil {
		for _, e := range sh.entries("STATE") {
			e.Tag = "STATE"
			byDate[e.Date] = e
		}
	}
	if b, err := os.ReadFile(statePath(root, char)); err == nil {
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" {
				continue
			}
			var rec StateRecord
			if json.Unmarshal([]byte(ln), &rec) != nil {
				continue
			}
			for _, e := range rec.Entries {
				e.Tag = "STATE"
				e.Time = ""
				if _, ok := normalizeDate(e.Date); !ok {
					continue
				}
				byDate[e.Date] = e
			}
		}
	}
	out := make([]Entry, 0, len(byDate))
	for _, e := range byDate {
		out = append(out, e)
	}
	sortEntries(out)
	return out
}

// renderDerived builds the human-readable distilled.md view from both stores.
func renderDerived(root, char string) string {
	states := LoadStates(root, char)
	logs := LoadLogs(root, char)
	var sb strings.Builder
	if len(states) > 0 {
		sb.WriteString("[USER STATE]\n")
		for _, e := range states {
			sb.WriteString(e.Line() + "\n")
		}
	}
	if len(logs) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("[LOG]\n")
		for _, e := range logs {
			sb.WriteString(e.Line() + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func refreshDerived(root, char string) error {
	return Save(root, char, renderDerived(root, char))
}

func dateOfEntry(e Entry, loc *time.Location) (time.Time, bool) {
	t, err := time.ParseInLocation("02-01-2006", e.Date, loc)
	return t, err == nil
}

// FilterWindow keeps entries whose calendar date is within the newest days
// including today (days <= 0 disables the filter).
func FilterWindow(entries []Entry, days int, now time.Time) []Entry {
	if days <= 0 {
		return entries
	}
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	cutoff := today.AddDate(0, 0, -(days - 1))
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		t, ok := dateOfEntry(e, loc)
		if !ok || !t.Before(cutoff) {
			out = append(out, e)
		}
	}
	return out
}

// EntriesInWindow returns non-STATE log entries from the newest days.
func EntriesInWindow(root, char string, days int, now time.Time) []Entry {
	return FilterWindow(Entries(root, char), days, now)
}

// StatesInWindow returns per-day state entries from the newest days.
func StatesInWindow(root, char string, days int, now time.Time) []Entry {
	return FilterWindow(LoadStates(root, char), days, now)
}

// StateForContext renders the L1 state block (one line per day, newest window).
func StateForContext(root, char string, days int, now time.Time) string {
	es := StatesInWindow(root, char, days, now)
	lines := make([]string, 0, len(es))
	for _, e := range es {
		lines = append(lines, e.Line())
	}
	return strings.Join(lines, "\n")
}

// ShapeLogs applies the code-side per-entry and per-day caps to a log window
// before it is injected (or shown to the next distiller).
func ShapeLogs(entries []Entry, maxEntryChars, maxPerDay int) []Entry {
	out := make([]Entry, 0, len(entries))
	byDate := map[string][]Entry{}
	for _, e := range entries {
		if maxEntryChars > 0 {
			e.Text = capText(e.Text, maxEntryChars)
		}
		byDate[e.Date] = append(byDate[e.Date], e)
	}
	for _, e := range entries {
		// Rebuild in original chronological order but only keep the newest
		// maxPerDay entries for each date.
		group := byDate[e.Date]
		keep := true
		if maxPerDay > 0 && len(group) > maxPerDay {
			for _, old := range group[:len(group)-maxPerDay] {
				if old.key() == e.key() {
					keep = false
					break
				}
			}
		}
		if keep {
			if maxEntryChars > 0 {
				e.Text = capText(e.Text, maxEntryChars)
			}
			out = append(out, e)
		}
	}
	return out
}

// RetainOptions is the deterministic retention policy passed in from
// settings. Zero/negative limits mean "not set" for that cap.
type RetainOptions struct {
	MaxChars      int // total rune budget for the whole record
	MaxEntryChars int // per-entry rune cap
	StateMaxDays  int // newest N distinct STATE dates kept
	KeepDays      int // always keep the newest N distinct dates (floor)
	MaxPerDay     int // per-section, per-day entry cap (newest kept)
}

// RetainStats reports what Retain changed, for logs and audit files.
type RetainStats struct {
	BeforeChars int
	AfterChars  int
	Before      map[string]int
	After       map[string]int
	Evicted     map[string]int
}

// RetainWithStats applies the deterministic code-side retention policy and
// reports per-section counts. Order:
//  1. per-entry char cap on every section;
//  2. per-section/per-day cap (newest kept);
//  3. STATE capped to the newest StateMaxDays distinct days;
//  4. total MaxChars budget: drop oldest entries across ALL sections,
//     protecting the newest STATE snapshot and the newest KeepDays distinct
//     dates. STATE is no longer exempt from the budget: a huge STATE section
//     can never starve [LOG] out of existence.
//
// The LLM never deletes; this function is the only thing that does.
func RetainWithStats(str string, o RetainOptions) (string, RetainStats) {
	sh := parseSheet(str)
	stats := RetainStats{
		BeforeChars: len([]rune(sh.render())),
		Before:      sh.counts(),
		Evicted:     map[string]int{},
	}
	if o.MaxEntryChars > 0 {
		for _, m := range sh.byTag {
			for k, e := range m {
				e.Text = capText(e.Text, o.MaxEntryChars)
				m[k] = e
			}
		}
	}
	// Per-day cap for every non-STATE section (usually [LOG]): keep the newest
	// MaxPerDay entries of each date.
	if o.MaxPerDay > 0 {
		for _, tag := range sh.orderedTags() {
			if tag == "STATE" {
				continue
			}
			byDate := map[string][]Entry{}
			for _, e := range sh.entries(tag) {
				byDate[e.Date] = append(byDate[e.Date], e)
			}
			for _, es := range byDate {
				if len(es) <= o.MaxPerDay {
					continue
				}
				for _, e := range es[:len(es)-o.MaxPerDay] {
					delete(sh.byTag[tag], e.key())
					stats.Evicted[tag]++
				}
			}
			sh.removeTag(tag)
		}
	}
	// STATE is per-day by design, but must not grow forever: keep only the
	// newest StateMaxDays dates.
	if o.StateMaxDays > 0 {
		es := sh.entries("STATE")
		if len(es) > o.StateMaxDays {
			for _, e := range es[:len(es)-o.StateMaxDays] {
				delete(sh.byTag["STATE"], e.key())
				stats.Evicted["STATE"]++
			}
			sh.removeTag("STATE")
		}
	}
	// Total budget: evict oldest entries across all sections, but protect the
	// latest STATE snapshot and the KeepDays floor.
	if o.MaxChars > 0 {
		protected := map[string]bool{}
		if es := sh.entries("STATE"); len(es) > 0 {
			last := es[len(es)-1]
			protected[protectKey("STATE", last)] = true
		}
		if o.KeepDays > 0 {
			dateSet := map[string]bool{}
			for _, m := range sh.byTag {
				for _, e := range m {
					dateSet[dateOrder(e.Date)] = true
				}
			}
			dates := make([]string, 0, len(dateSet))
			for d := range dateSet {
				dates = append(dates, d)
			}
			sort.Strings(dates)
			idx := len(dates) - o.KeepDays
			if idx < 0 {
				idx = 0
			}
			if idx < len(dates) {
				cutoff := dates[idx]
				for tag, m := range sh.byTag {
					for _, e := range m {
						if dateOrder(e.Date) >= cutoff {
							protected[protectKey(tag, e)] = true
						}
					}
				}
			}
		}
		for len([]rune(sh.render())) > o.MaxChars {
			tag, ok := sh.dropOldestExcept(protected)
			if !ok {
				break
			}
			stats.Evicted[tag]++
		}
	}
	out := sh.render()
	stats.After = sh.counts()
	stats.AfterChars = len([]rune(out))
	return out, stats
}

// Retain is the convenience wrapper returning only the retained record.
func Retain(str string, o RetainOptions) string {
	out, _ := RetainWithStats(str, o)
	return out
}

// MissingEntries returns the delta entries (matched by section + date[, time]
// key) that are absent from record. Used as a fail-closed guard so a run can
// never silently write a record whose freshly extracted entries were all
// evicted in the same cycle.
func MissingEntries(record, delta string) []Entry {
	have := parseSheet(record)
	want := parseSheet(delta)
	var out []Entry
	for _, tag := range want.orderedTags() {
		for _, e := range want.entries(tag) {
			if _, ok := have.byTag[tag][e.key()]; !ok {
				out = append(out, e)
			}
		}
	}
	return out
}

// capText truncates free text to max runes.
func capText(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// Rebuild unions many historical sheets into one canonical record. Used by the
// one-off backfill (no LLM involved): every distilled_memory row ever written
// to chat.jsonl is replayed so previously dropped days are recovered.
func Rebuild(sheets []string) string {
	out := ""
	for _, s := range sheets {
		if strings.TrimSpace(s) == "" {
			continue
		}
		out = Merge(out, s)
	}
	return out
}

// IsValid reports whether an LLM sheet is parseable (at least one dated entry
// under some section). Used to refuse overwriting a good record with prose.
func IsValid(str string) bool {
	if strings.TrimSpace(str) == "" {
		return false
	}
	sh := parseSheet(str)
	for _, m := range sh.byTag {
		if len(m) > 0 {
			return true
		}
	}
	return false
}

// UnparsedDatedLines returns lines that look like dated entries but were not
// recognised by the parser (e.g. a model invented a slash layout). Used for
// observability so silent data loss becomes visible.
func UnparsedDatedLines(str string) []string {
	var out []string
	for _, raw := range strings.Split(str, "\n") {
		t := strings.TrimSpace(raw)
		if t == "" || strings.HasPrefix(t, "[End of") || headerRe.MatchString(t) {
			continue
		}
		if entryRe.MatchString(t) {
			continue
		}
		if dateishRe.MatchString(t) {
			out = append(out, t)
		}
	}
	return out
}

// DayCount returns how many distinct dated days a record holds (for audit/logs).
func DayCount(str string) int {
	days := map[string]bool{}
	for _, m := range parseSheet(str).byTag {
		for _, e := range m {
			days[e.Date] = true
		}
	}
	return len(days)
}

// LoadState returns the [STATE] lines (canonical, oldest-first), capped to the
// newest maxDays when maxDays > 0. This is the L1 constant.
func LoadState(root, char string, maxDays int) string {
	es := LoadStates(root, char)
	lines := make([]string, 0, len(es))
	for _, e := range es {
		lines = append(lines, e.Line())
	}
	if maxDays > 0 && len(lines) > maxDays {
		lines = lines[len(lines)-maxDays:]
	}
	return strings.Join(lines, "\n")
}

// Entries returns every user-log entry (all time, oldest-first). This is the
// L2 source; callers that inject into the prompt should use EntriesInWindow /
// ShapeLogs to bound it to the configured days.
func Entries(root, char string) []Entry {
	return LoadLogs(root, char)
}

// Section is one named group of entries, for the WebUI boxes.
type Section struct {
	Tag     string  `json:"tag"`
	Entries []Entry `json:"entries"`
}

// Sections returns the parsed record grouped by section, in canonical order
// (STATE, LOG, then first-seen). Used by the Memory page to render one box per
// section.
func Sections(root, char string) []Section {
	var out []Section
	if es := LoadStates(root, char); len(es) > 0 {
		out = append(out, Section{Tag: "STATE", Entries: es})
	}
	if es := LoadLogs(root, char); len(es) > 0 {
		out = append(out, Section{Tag: "LOG", Entries: es})
	}
	return out
}

// BuildUser turns the current state, the recent diary tail, the movement
// evidence and the new timeline into the extractor's input.
//
// Section ORDER is deliberate and matches DefaultPrompt: identity/state first,
// then what was already written (so it does not repeat it), then the external
// evidence, then the new material being extracted from.
//
// recentLog and movement are optional; when empty their sections are omitted
// entirely rather than filled with a placeholder, because a "[Recent Entries]
// (none)" line invites the model to comment on its own emptiness, and an empty
// "[Movement]" would still invite trace transcription.
func BuildUser(state, recentLog, movement, timeline string) string {
	var sb strings.Builder
	sb.WriteString("[Current State]\n")
	if strings.TrimSpace(state) == "" {
		sb.WriteString("(none yet)\n")
	} else {
		sb.WriteString(state + "\n")
	}
	if s := strings.TrimSpace(recentLog); s != "" {
		sb.WriteString("\n[Recent Entries]\n")
		sb.WriteString(s + "\n")
	}
	if s := strings.TrimSpace(movement); s != "" {
		sb.WriteString("\n")
		sb.WriteString(s + "\n") // movement already carries its own [Recent Movement] header
	}
	sb.WriteString("\n[New Messages]\n")
	sb.WriteString(timeline)
	sb.WriteString("\n")
	return sb.String()
}

// BuildLogUser builds the input for the L2 user-log extractor.
func BuildLogUser(recentLogs, movement, timeline string) string {
	var sb strings.Builder
	if s := strings.TrimSpace(recentLogs); s != "" {
		sb.WriteString("[Recent Logs]\n")
		sb.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(movement); s != "" {
		sb.WriteString(s + "\n\n")
	}
	sb.WriteString("[New Messages]\n")
	sb.WriteString(timeline)
	sb.WriteString("\n\n[Output requirement — CRITICAL]\n")
	sb.WriteString("You are not chatting and must not reply to the conversation or write a paragraph summary. ")
	sb.WriteString("Return ONLY the [LOG] header followed by new line(s) formatted `[DD-MM-YYYY HH:MM] <event>`; ")
	sb.WriteString("if there is no new event, return exactly `[LOG]`. No prose, no Markdown, no commentary.\n")
	return sb.String()
}

// BuildStateUser builds the input for the L1 user-state summariser. It reads
// only the current state and the clean user log (never raw chat/movement).
func BuildStateUser(state, recentLogs string) string {
	var sb strings.Builder
	sb.WriteString("[Current State]\n")
	if strings.TrimSpace(state) == "" {
		sb.WriteString("(none yet)\n")
	} else {
		sb.WriteString(strings.TrimSpace(state) + "\n")
	}
	if s := strings.TrimSpace(recentLogs); s != "" {
		sb.WriteString("\n[Recent Logs]\n")
		sb.WriteString(s + "\n")
	}
	sb.WriteString("\n[Output requirement — CRITICAL]\n")
	sb.WriteString("You are not chatting. Return ONLY the [STATE] header followed by updated day line(s) formatted `[DD-MM-YYYY] <concise summary>`; ")
	sb.WriteString("if nothing changed, return exactly `[STATE]`. No prose, no Markdown, no commentary.\n")
	return sb.String()
}

// RecentLogEntries returns the newest n non-STATE entries, oldest-first among
// themselves, in the same "[DD-MM-YYYY HH:MM] ..." shape the model sees in the
// rest of the input. This is what gives the extractor continuity.
//
// The tail is hard-bounded on purpose. The extractor's safety property is that
// it never sees the whole diary, so its output cannot grow with history; an
// unbounded tail would quietly remove that guarantee.
func RecentLogEntries(root, char string, n int) string {
	if n <= 0 {
		return ""
	}
	es := Entries(root, char)
	if len(es) > n {
		es = es[len(es)-n:]
	}
	lines := make([]string, 0, len(es))
	for _, e := range es {
		lines = append(lines, e.Line())
	}
	return strings.Join(lines, "\n")
}
