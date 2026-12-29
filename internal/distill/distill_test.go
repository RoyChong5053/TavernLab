package distill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RoyChong5053/TavernLab/internal/store"
)

func TestAppendListTailSlots(t *testing.T) {
	root := t.TempDir()
	char := "阿离"
	for i, txt := range []string{"first memory", "second memory", "third memory"} {
		if err := AppendSlot(root, char, Slot{
			Slot: time.Date(2026, 12, 30, 10+i, 0, 0, 0, time.UTC).Format(time.RFC3339),
			From: i * 8, To: (i + 1) * 8, Msgs: 8, UserTurns: 4, Text: txt,
		}); err != nil {
			t.Fatalf("AppendSlot %d: %v", i, err)
		}
	}
	all := ListSlots(root, char)
	if len(all) != 3 {
		t.Fatalf("want 3 slots, got %d", len(all))
	}
	if all[0].Text != "first memory" || all[2].Text != "third memory" || all[1].UserTurns != 4 {
		t.Fatalf("unexpected slots: %+v", all)
	}
	tail := TailSlots(root, char, 2)
	if len(tail) != 2 || tail[0].Text != "second memory" || tail[1].Text != "third memory" {
		t.Fatalf("tail = %+v", tail)
	}
	if got := TailSlots(root, char, 0); got != nil {
		t.Fatalf("k<=0 must return nil, got %+v", got)
	}
	if got := TailSlots(root, char, 99); len(got) != 3 {
		t.Fatalf("k > len must return all, got %d", len(got))
	}
}

func TestAppendSlotRejectsEmptyAndSkipsMalformed(t *testing.T) {
	root := t.TempDir()
	if err := AppendSlot(root, "C", Slot{Text: "   "}); err == nil {
		t.Fatal("empty slot must be rejected")
	}
	dir := filepath.Join(root, "characters", "C")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := "not json\n{\"text\":\"\"}\n{\"text\":\"valid\"}\n"
	if err := os.WriteFile(filepath.Join(dir, "distill_slots.jsonl"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	got := ListSlots(root, "C")
	if len(got) != 1 || got[0].Text != "valid" {
		t.Fatalf("malformed/empty lines must be skipped: %+v", got)
	}
}

func TestMetaRoundTrip(t *testing.T) {
	root := t.TempDir()
	m := Meta{LastIndex: 42, Initialized: true, LastRun: "2026-12-30T10:00:00Z", Runs: 3, LastStatus: "ok"}
	if err := SaveMeta(root, "C", m); err != nil {
		t.Fatal(err)
	}
	got := LoadMeta(root, "C")
	if got != m {
		t.Fatalf("meta roundtrip = %+v, want %+v", got, m)
	}
	if z := LoadMeta(root, "missing"); z != (Meta{}) {
		t.Fatalf("missing meta should be zero, got %+v", z)
	}
}

func TestFormatTimelineShapeAndAssistantCap(t *testing.T) {
	long := strings.Repeat("好", 500)
	msgs := []store.ChatMessage{
		{Role: "user", Text: "今天好累", Time: "2026-12-30T09:05:00+08:00"},
		{Role: "assistant", Text: long, Time: "2026-12-30T09:06:00+08:00"},
		{Role: "distilled_memory", Text: "legacy row", Time: "2026-12-30T09:07:00+08:00"},
		{Role: "user", Text: "晚安", Time: "not-a-date"},
	}
	got := FormatTimeline("乐儿", "RoyChong", msgs)
	lines := strings.Split(got, "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 dialogue lines (non-dialog skipped), got %d:\n%s", len(lines), got)
	}
	if !strings.HasPrefix(lines[0], "**RoyChong** [2026-12-30 09:05]: 今天好累") {
		t.Errorf("bad user line: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "**乐儿** [2026-12-30 09:06]: ") || !strings.HasSuffix(lines[1], " …") {
		t.Errorf("assistant line should be capped with ellipsis: %q", lines[1])
	}
	if len([]rune(strings.TrimPrefix(lines[1], "**乐儿** [2026-12-30 09:06]: "))) > 405 {
		t.Errorf("assistant text not capped: %d runes", len([]rune(lines[1])))
	}
	if !strings.Contains(lines[2], "[not-a-date]: 晚安") {
		t.Errorf("unparseable time should pass through: %q", lines[2])
	}
}

func TestBuildUserOmissionAndOrder(t *testing.T) {
	withMove := BuildUser("[Recent Movement]\n- 10:00-11:00 @Somewhere", "**user** [2026-12-30 10:00]: hi")
	if !strings.Contains(withMove, "[Recent Movement]") || !strings.Contains(withMove, "@Somewhere") {
		t.Fatalf("movement missing:\n%s", withMove)
	}
	if strings.Index(withMove, "[Recent Movement]") > strings.Index(withMove, "[New Messages]") {
		t.Fatalf("movement should precede new messages:\n%s", withMove)
	}
	if !strings.Contains(withMove, "[Output requirement]") {
		t.Fatalf("output requirement missing:\n%s", withMove)
	}
	noMove := BuildUser("   ", "**user** [2026-12-30 10:00]: hi")
	if strings.Contains(noMove, "[Recent Movement]") {
		t.Fatalf("empty movement must be omitted:\n%s", noMove)
	}
}

func TestValidateOutputLooseGuard(t *testing.T) {
	free := "user [2026-12-30 10:00]: 今天好累\nassistant [2026-12-30 10:01]: 我陪着你\nsome free prose without strict prefixes"
	got, err := ValidateOutput("  "+free+"  ", "stop")
	if err != nil || got != free {
		t.Fatalf("non-empty non-truncated prose must pass: got %q err %v", got, err)
	}
	if _, err := ValidateOutput("", "stop"); err == nil {
		t.Error("empty response must be rejected")
	}
	if _, err := ValidateOutput("partial", "length"); err == nil {
		t.Error("finish_reason=length must be rejected")
	}
	if _, err := ValidateOutput(strings.Repeat("x", MaxSlotChars+1), "stop"); err == nil {
		t.Error("oversized response must be rejected")
	}
}

func TestLegacyFilesAreNotRead(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "characters", "C")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"distilled.md", "user_logs.jsonl", "user_state.jsonl", "distilled.meta.json"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(`{"text":"legacy should be ignored"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := ListSlots(root, "C"); len(got) != 0 {
		t.Fatalf("legacy files must not be read as slots: %+v", got)
	}
	if m := LoadMeta(root, "C"); m.Initialized || m.LastIndex != 0 {
		t.Fatalf("legacy meta must not be read: %+v", m)
	}
}
