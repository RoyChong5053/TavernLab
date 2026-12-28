package distill

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const prevSheet = `[USER STATE]
[20-09-2026] mood: tired; location: home
[21-09-2026] mood: ok; location: out
[22-09-2026] mood: good

[LOG]
[20-09-2026 08:00] ate breakfast
[21-09-2026 09:00] coded the engine
[22-09-2026 10:00] deployed to m64`

// nextSheet mimics the buggy model output: it dropped day 20 entirely, dropped
// day 21's LOG entry, kept 22, and added 23.
const nextSheet = `[USER STATE]
[22-09-2026] mood: good
[23-09-2026] mood: great

[LOG]
[22-09-2026 10:00] deployed to m64
[23-09-2026 11:00] shipped the fix`

func TestMergeRestoresDroppedDays(t *testing.T) {
	got := Merge(prevSheet, nextSheet)
	for _, want := range []string{
		"[20-09-2026] mood: tired", "[21-09-2026] mood: ok", "[23-09-2026] mood: great",
		"[20-09-2026 08:00] ate breakfast",
		"[21-09-2026 09:00] coded the engine",
		"[22-09-2026 10:00] deployed to m64",
		"[23-09-2026 11:00] shipped the fix",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Merge lost %q\n---\n%s", want, got)
		}
	}
	if n := DayCount(got); n != 4 {
		t.Fatalf("want 4 days after merge, got %d\n%s", n, got)
	}
}

func TestMergeNewerTimestampWins(t *testing.T) {
	prev := "[LOG]\n[22-09-2026 10:00] old text\n"
	next := "[LOG]\n[22-09-2026 10:00] corrected text\n"
	got := Merge(prev, next)
	if !strings.Contains(got, "corrected text") || strings.Contains(got, "old text") {
		t.Fatalf("same-timestamp entry should be replaced, got:\n%s", got)
	}
}

func TestMergeChronological(t *testing.T) {
	got := Merge(prevSheet, nextSheet)
	i20 := strings.Index(got, "20-09-2026 08:00")
	i23 := strings.Index(got, "23-09-2026 11:00")
	if i20 < 0 || i23 < 0 || i20 > i23 {
		t.Fatalf("logs out of order:\n%s", got)
	}
}

// TestMergeAcceptsISODates is the regression for the original bug: the model
// emitted ISO (YYYY-MM-DD) log dates copied from the raw message timestamps and
// the parser silently discarded them.
func TestMergeAcceptsISODates(t *testing.T) {
	prev := "[USER STATE]\n[24-09-2026] busy\n\n[LOG]\n[24-09-2026 10:00] did a thing"
	next := "[USER STATE]\n[2026-09-25] calmer\n\n[LOG]\n[2026-09-25 08:00] ate breakfast"
	got := Merge(prev, next)
	for _, want := range []string{
		"[24-09-2026] busy", "[25-09-2026] calmer",
		"[24-09-2026 10:00] did a thing",
		"[25-09-2026 08:00] ate breakfast",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("ISO entry lost %q\n---\n%s", want, got)
		}
	}
	if DayCount(got) != 2 {
		t.Fatalf("want 2 days, got %d\n%s", DayCount(got), got)
	}
}

func TestApplyDeltaAppendsAndReplacesState(t *testing.T) {
	prev := "[USER STATE]\n[25-09-2026] old state\n\n[LOG]\n[25-09-2026 08:00] old entry"
	delta := "[STATE]\n[25-09-2026] new state\n\n[LOG]\n[2026-09-25 09:00] new entry"
	got := ApplyDelta(prev, delta)
	if !strings.Contains(got, "[25-09-2026] new state") || strings.Contains(got, "old state") {
		t.Fatalf("state must be replaced in place:\n%s", got)
	}
	if !strings.Contains(got, "[25-09-2026 08:00] old entry") {
		t.Fatalf("previous log must survive:\n%s", got)
	}
	if !strings.Contains(got, "[25-09-2026 09:00] new entry") {
		t.Fatalf("delta log must be appended and normalised:\n%s", got)
	}
}

func TestRetainDropsOldestOverBudget(t *testing.T) {
	var b strings.Builder
	b.WriteString("[USER STATE]\n")
	for _, d := range []string{"18-09-2026", "19-09-2026", "20-09-2026", "21-09-2026", "22-09-2026"} {
		b.WriteString("[" + d + "] mood ok\n")
	}
	b.WriteString("\n[LOG]\n")
	for _, d := range []string{"18-09-2026", "19-09-2026", "20-09-2026", "21-09-2026", "22-09-2026"} {
		b.WriteString("[" + d + " 10:00] " + strings.Repeat("y", 200) + "\n")
	}
	got := Retain(b.String(), RetainOptions{MaxChars: 500})
	// Oldest entries across all sections are evicted first, while the newest
	// snapshot and newest log survive.
	if strings.Contains(got, "18-09-2026 10:00") {
		t.Fatalf("oldest log entries should be evicted:\n%s", got)
	}
	if !strings.Contains(got, "22-09-2026 10:00") {
		t.Fatalf("newest log entry must survive:\n%s", got)
	}
	if !strings.Contains(got, "22-09-2026] mood ok") {
		t.Fatalf("latest STATE snapshot must survive:\n%s", got)
	}
	if len([]rune(got)) > 500 {
		t.Fatalf("budget exceeded: %d runes", len([]rune(got)))
	}
}

func TestRetainKeepsAllWhenUnderBudget(t *testing.T) {
	got := Retain(prevSheet, RetainOptions{MaxChars: 100000})
	if n := DayCount(got); n != 3 {
		t.Fatalf("want 3 days preserved, got %d", n)
	}
}

func TestRetainCapsEntryChars(t *testing.T) {
	sheet := "[LOG]\n[25-09-2026 05:00] " + strings.Repeat("z", 40)
	got := Retain(sheet, RetainOptions{MaxEntryChars: 10})
	if strings.Contains(got, strings.Repeat("z", 11)) {
		t.Fatalf("entry text must be capped at 10 runes:\n%s", got)
	}
	if !strings.HasPrefix(got, "[LOG]\n[25-09-2026 05:00] zzzzzzzzzz") {
		t.Fatalf("cap must keep the prefix and the dated header:\n%s", got)
	}
}

// TestGenericSections covers the v3 schema: any [TAG] section is parsed,
// merged and preserved round-trip, not just STATE/LOG.
func TestGenericSections(t *testing.T) {
	a := "[LOG]\n[20-09-2026 08:00] ate breakfast\n\n[INSIGHT]\n[20-09-2026] compass one\n\n[MONEY]\n[20-09-2026 09:30] spent 12 on lunch"
	b := "[INSIGHT]\n[21-09-2026] compass two\n\n[MONEY]\n[21-09-2026 10:00] earned 300"
	got := Merge(a, b)
	for _, want := range []string{
		"[LOG]", "[INSIGHT]", "[MONEY]",
		"[20-09-2026] compass one", "[21-09-2026] compass two",
		"[20-09-2026 09:30] spent 12 on lunch", "[21-09-2026 10:00] earned 300",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("custom section lost %q\n---\n%s", want, got)
		}
	}
	if !IsValid(got) {
		t.Fatalf("a sheet with only custom sections must be valid:\n%s", got)
	}
	// A free-form insight line (no time) stays in its own section, not STATE.
	sh := parseSheet(got)
	if len(sh.entries("INSIGHT")) != 2 || len(sh.entries("STATE")) != 0 {
		t.Fatalf("INSIGHT must keep its own entries, got %d insight / %d state", len(sh.entries("INSIGHT")), len(sh.entries("STATE")))
	}
}

func TestRebuildRecoversDroppedDays(t *testing.T) {
	a := "[USER STATE]\n[20-09-2026] s20\n\n[LOG]\n[20-09-2026 08:00] e20"
	c := "[USER STATE]\n[22-09-2026] s22\n\n[LOG]\n[22-09-2026 09:00] e22"
	got := Rebuild([]string{a, c})
	if DayCount(got) != 2 || !strings.Contains(got, "e20") || !strings.Contains(got, "e22") {
		t.Fatalf("rebuild must union all sheets:\n%s", got)
	}
}

func TestIsValid(t *testing.T) {
	if IsValid("Sure! Here is a summary of the chat.") {
		t.Fatal("prose must be invalid")
	}
	if IsValid("") {
		t.Fatal("empty must be invalid")
	}
	if !IsValid(nextSheet) {
		t.Fatal("proper sheet must be valid")
	}
	// The delta output shape must also be accepted.
	if !IsValid("[STATE]\n[25-09-2026] ok\n\n[LOG]\n[25-09-2026 10:00] did a thing") {
		t.Fatal("delta sheet must be valid")
	}
}

// TestRetainStateOverBudgetKeepsLogs is the 2026-12 regression: 45 daily STATE
// lines alone exceeded maxChars and Retain was exempting STATE from the budget,
// so every fresh [LOG] line was evicted in the same cycle.
func TestRetainStateOverBudgetKeepsLogs(t *testing.T) {
	var b strings.Builder
	b.WriteString("[USER STATE]\n")
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 40; i++ {
		b.WriteString("[" + start.AddDate(0, 0, i).Format("02-01-2006") + "] " + strings.Repeat("s", 120) + "\n")
	}
	b.WriteString("\n[LOG]\n[16-12-2026 08:00] fresh log entry\n")
	delta := "[STATE]\n[16-12-2026] today state\n\n[LOG]\n[16-12-2026 09:00] another fresh log\n"
	merged := ApplyDelta(b.String(), delta)
	got, stats := RetainWithStats(merged, RetainOptions{
		MaxChars: 5000, MaxEntryChars: 300, StateMaxDays: 30, KeepDays: 3, MaxPerDay: 40,
	})
	if !strings.Contains(got, "fresh log entry") || !strings.Contains(got, "another fresh log") {
		t.Fatalf("fresh LOG entries must survive a huge STATE:\n%s\nstats=%+v", got, stats)
	}
	if !strings.Contains(got, "today state") {
		t.Fatalf("latest STATE snapshot must survive:\n%s", got)
	}
	if len([]rune(got)) > 5000 {
		t.Fatalf("budget exceeded: %d runes", len([]rune(got)))
	}
	if missing := MissingEntries(got, delta); len(missing) != 0 {
		t.Fatalf("fresh delta entries missing after retain: %v", missing)
	}
	// Old STATE days were evicted (StateMaxDays + budget), not left unbounded.
	if strings.Contains(got, "[01-11-2026]") {
		t.Fatalf("old STATE days should have been trimmed:\n%s", got)
	}
}

func TestRetainStateMaxDaysAndPerDayCap(t *testing.T) {
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	var b strings.Builder
	b.WriteString("[USER STATE]\n")
	for i := 0; i < 45; i++ {
		b.WriteString("[" + start.AddDate(0, 0, i).Format("02-01-2006") + "] state\n")
	}
	b.WriteString("\n[LOG]\n")
	for i := 0; i < 10; i++ {
		b.WriteString(fmt.Sprintf("[10-09-2026 %02d:00] log %d\n", i, i))
	}
	got, _ := RetainWithStats(b.String(), RetainOptions{StateMaxDays: 30, MaxPerDay: 3})
	if n := len(parseSheet(got).entries("STATE")); n != 30 {
		t.Fatalf("want 30 STATE days, got %d", n)
	}
	// 45 days from 01-08: newest 30 are days 15..44 (16-08 .. 14-09).
	firstKept := start.AddDate(0, 0, 15).Format("02-01-2006")
	beforeKept := start.AddDate(0, 0, 14).Format("02-01-2006")
	if !strings.Contains(got, "["+firstKept+"] state") || strings.Contains(got, "["+beforeKept+"] state") {
		t.Fatalf("STATE trim must keep newest 30 days from %s:\n%s", firstKept, got)
	}
	sh := parseSheet(got)
	if n := len(sh.entries("LOG")); n != 3 {
		t.Fatalf("want 3 LOG entries after per-day cap, got %d\n%s", n, got)
	}
	if strings.Contains(got, "log 0") || !strings.Contains(got, "log 9") {
		t.Fatalf("per-day cap must keep newest entries:\n%s", got)
	}
}

func TestRetainKeepDaysFloor(t *testing.T) {
	sheet := "[USER STATE]\n[10-12-2026] old state morning\n[16-12-2026] current state\n\n[LOG]\n" +
		"[10-12-2026 08:00] " + strings.Repeat("a", 200) + "\n" +
		"[15-12-2026 08:00] recent\n" +
		"[16-12-2026 08:00] today\n"
	got := Retain(sheet, RetainOptions{MaxChars: 80, KeepDays: 2, StateMaxDays: 30})
	// Newest two distinct dates (15,16) are protected even over budget.
	if !strings.Contains(got, "recent") || !strings.Contains(got, "today") || !strings.Contains(got, "current state") {
		t.Fatalf("newest KeepDays dates must stay:\n%s", got)
	}
	if strings.Contains(got, "old state morning") {
		t.Fatalf("old entry should be evicted under budget:\n%s", got)
	}
}

func TestMissingEntriesGuard(t *testing.T) {
	delta := "[STATE]\n[16-12-2026] new state\n\n[LOG]\n[16-12-2026 08:00] fresh\n"
	record := "[USER STATE]\n[16-12-2026] new state\n"
	if m := MissingEntries(record, delta); len(m) != 1 || m[0].Tag != "LOG" {
		t.Fatalf("want missing LOG entry, got %v", m)
	}
	record += "\n[LOG]\n[16-12-2026 08:00] fresh"
	if m := MissingEntries(record, delta); len(m) != 0 {
		t.Fatalf("nothing should be missing, got %v", m)
	}
}

func TestUnparsedDatedLines(t *testing.T) {
	sheet := "[LOG]\n[25/09/2026 10:00] slash date"
	got := UnparsedDatedLines(sheet)
	if len(got) != 1 {
		t.Fatalf("want 1 unparsed dated line, got %v", got)
	}
	// A properly parsed ISO line must not be reported.
	if got := UnparsedDatedLines("[LOG]\n[2026-09-25 10:00] fine"); len(got) != 0 {
		t.Fatalf("parsed ISO line flagged as unparsed: %v", got)
	}
}

func TestParseStrictDeltaRejectsRoleplay(t *testing.T) {
	roleplay := "（*Leer 眨了眨眼*）\n\n**Leer乐儿** [28-12-2026 12:55]: 好的，我来陪你聊聊。"
	if _, err := ParseLogDelta(roleplay); err == nil {
		t.Fatal("roleplay prose must be rejected")
	}
	timestampHeading := "[28-12-2026 12:55] 模型跑不平，我就把它当随机数发生器用"
	if _, err := ParseLogDelta(timestampHeading); err == nil {
		t.Fatal("a bare timestamped prose line without [LOG] must be rejected")
	}
	entries, err := ParseLogDelta("[LOG]\n[28-12-2026 12:55] 起床，手机电量异常\n[2026-12-28 13:10] 检查后台进程")
	if err != nil {
		t.Fatalf("valid log delta rejected: %v", err)
	}
	if len(entries) != 2 || entries[1].Date != "28-12-2026" || entries[1].Time != "13:10" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if es, err := ParseLogDelta("[LOG]"); err != nil || len(es) != 0 {
		t.Fatalf("empty [LOG] should be valid no-change: %v %v", es, err)
	}
	if _, err := ParseStateDelta("[STATE]\n[28-12-2026] 今天起床后排查手机耗电问题"); err != nil {
		t.Fatalf("valid state delta rejected: %v", err)
	}
	if _, err := ParseStateDelta("[STATE]\n[28-12-2026 12:00] state must not have time"); err == nil {
		t.Fatal("state entry with time must be rejected")
	}
}

func TestAppendOnlyLogsAndStatesSplit(t *testing.T) {
	root := t.TempDir()
	if err := AppendLogs(root, "C", LogRecord{Slot: "t1", Entries: []Entry{
		{Date: "27-12-2026", Time: "10:00", Text: "ate breakfast"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := AppendLogs(root, "C", LogRecord{Slot: "t2", Entries: []Entry{
		{Date: "28-12-2026", Time: "09:00", Text: "woke up"},
		{Date: "28-12-2026", Time: "10:00", Text: "checked phone"},
	}}); err != nil {
		t.Fatal(err)
	}
	logs := LoadLogs(root, "C")
	if len(logs) != 3 || logs[2].Text != "checked phone" {
		t.Fatalf("logs = %+v", logs)
	}
	if got := LoadState(root, "C", 0); got != "" {
		t.Fatalf("logs must not leak into state: %q", got)
	}
	if err := AppendStates(root, "C", StateRecord{Slot: "s1", Entries: []Entry{
		{Date: "28-12-2026", Text: "早上醒来"},
		{Date: "27-12-2026", Text: "平稳的一天"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := AppendStates(root, "C", StateRecord{Slot: "s2", Entries: []Entry{
		{Date: "28-12-2026", Text: "早上醒来，下午排查手机耗电"},
	}}); err != nil {
		t.Fatal(err)
	}
	states := LoadStates(root, "C")
	if len(states) != 2 || states[0].Date != "27-12-2026" || states[1].Text != "早上醒来，下午排查手机耗电" {
		t.Fatalf("latest per-date state not folded correctly: %+v", states)
	}
	// Raw JSONL remains append-only (2 state records on disk, not rewritten).
	raw, _ := os.ReadFile(statePath(root, "C"))
	if n := strings.Count(string(raw), "\n"); n != 2 {
		t.Fatalf("user_state.jsonl should have 2 appended records, got %d lines", n)
	}
	// Context windows: 3-day logs vs 7-day state.
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	if es := EntriesInWindow(root, "C", 1, now); len(es) != 2 || es[0].Date != "28-12-2026" {
		t.Fatalf("1-day log window = %+v", es)
	}
	if got := StateForContext(root, "C", 7, now); !strings.Contains(got, "28-12-2026") || !strings.Contains(got, "27-12-2026") {
		t.Fatalf("state window = %q", got)
	}
	if got := StateForContext(root, "C", 1, now); strings.Contains(got, "27-12-2026") {
		t.Fatalf("old state leaked past window: %q", got)
	}
}
