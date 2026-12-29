// Package distill implements the slot-based Distilled Memory: every
// distillation run turns the conversation since the previous run into ONE
// timestamped memory slot, stored append-only in
// characters/<name>/distill_slots.jsonl.
//
// There is no STATE/LOG split, no calendar-day retention and no strict
// line parser. Each slot is free-form text produced by the distill model
// (timestamps inside), and the prompt injection simply takes the newest N
// slots (newest slots guaranteed by the module floor; older extra slots kept
// while they fit the context budget). Legacy files (distilled.md,
// user_logs.jsonl, user_state.jsonl, distilled_memory chat rows) are left
// untouched and never read.
package distill

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RoyChong5053/TavernLab/internal/store"
)

// DefaultPrompt is the slot distillation prompt. {{user}}, {{isodate}},
// {{weekday}}, {{time}}, {{timezone}} are filled at run time in the user's
// timezone. It deliberately tells the model it is NOT a chat partner, because
// small free models occasionally slip into roleplay when fed a long roleplay
// conversation.
const DefaultPrompt = `你是一个对话记忆蒸馏器。你不是聊天对象：绝不回复、续写或角色扮演这段对话。你只把一段对话压缩成一份带时间戳的浓缩回忆。

## 输入
- [New Messages]：自上次蒸馏以来的对话，每行格式为 **说话人** [YYYY-MM-DD HH:MM]: 内容。
- [Recent Movement]（可选）：同一时段的 GPS 停留点/移动证据。仅用于佐证和丰富对话中已经出现的事件，不要在对话之外凭空写移动记录；与对话冲突时以对话为准，绝不编造。
- 当前时间：{{isodate}}（{{weekday}}）{{time}}（{{timezone}}）。

## 规则
1. 保留 {{user}} 的原始措辞和句式，不要改写或转述 {{user}} 说的话。
2. 把 assistant 的回复压缩成 1-2 句，保留具体动作、承诺、约定和情感回应（安慰、道歉、表白、陪伴等）。
3. 这是"这段对话的浓缩回忆"，不是用户画像或分析报告：不要评价用户，不要概括性格/知识水平，不要写旁白。
4. 保留时间戳，统一写成 [YYYY-MM-DD HH:MM]；输入中的其他日期格式（如 30-09-2026）要转换。
5. 保留对以后有用的事实、决定、事件、约定、感受、偏好和共同回忆；寒暄、重复以及代码/日志等技术细节可省略或只保留话题标签。
6. 不限制字数：该详细的地方写详细，但保持紧凑。
7. 输出格式保持 user/assistant 交替，每条前带时间戳：
   user [YYYY-MM-DD HH:MM]: ...
   assistant [YYYY-MM-DD HH:MM]: ...

只输出这段回忆本身。不要标题、Markdown、代码块、解释、问候或"好的"等回应。`

// Slot is one distilled memory slot: one run = one slot.
type Slot struct {
	Slot      string `json:"slot"` // RFC3339 time of the run
	From      int    `json:"from,omitempty"`
	To        int    `json:"to,omitempty"`
	Msgs      int    `json:"msgs,omitempty"`
	UserTurns int    `json:"user_turns,omitempty"`
	Text      string `json:"text"`
}

// Meta is distillation bookkeeping for one character (distill_meta.json).
// It is distinct from the legacy distilled.meta.json so old cursors are
// never read.
type Meta struct {
	LastIndex        int    `json:"last_index"`
	Initialized      bool   `json:"initialized,omitempty"`
	LastRun          string `json:"last_run,omitempty"`
	Runs             int    `json:"runs,omitempty"`
	LastStatus       string `json:"last_status,omitempty"`
	LastVectorize    string `json:"last_vectorize,omitempty"`
	LastVectorizeErr string `json:"last_vectorize_error,omitempty"`
}

// MaxSlotChars is a sanity bound for a single slot (far above any real slot).
const MaxSlotChars = 200000

func dir(root, char string) string {
	return filepath.Join(root, "characters", store.CleanSession(char))
}
func slotsPath(root, char string) string {
	return filepath.Join(dir(root, char), "distill_slots.jsonl")
}
func metaPath(root, char string) string { return filepath.Join(dir(root, char), "distill_meta.json") }

// LoadMeta reads bookkeeping (zero value when absent).
func LoadMeta(root, char string) Meta {
	var m Meta
	b, err := os.ReadFile(metaPath(root, char))
	if err != nil {
		return m
	}
	_ = json.Unmarshal(b, &m)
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

// AppendSlot appends one slot to the append-only slot file.
func AppendSlot(root, char string, s Slot) error {
	s.Text = strings.TrimSpace(s.Text)
	if s.Text == "" {
		return fmt.Errorf("refusing to append an empty distill slot")
	}
	if s.Slot == "" {
		s.Slot = time.Now().Format(time.RFC3339)
	}
	if err := os.MkdirAll(dir(root, char), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(slotsPath(root, char), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// ListSlots returns all slots, oldest first. Malformed lines are skipped.
func ListSlots(root, char string) []Slot {
	b, err := os.ReadFile(slotsPath(root, char))
	if err != nil {
		return nil
	}
	var out []Slot
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var s Slot
		if json.Unmarshal([]byte(ln), &s) != nil {
			continue
		}
		s.Text = strings.TrimSpace(s.Text)
		if s.Text == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// TailSlots returns the newest k slots, oldest first. k <= 0 returns nothing.
func TailSlots(root, char string, k int) []Slot {
	if k <= 0 {
		return nil
	}
	all := ListSlots(root, char)
	if len(all) > k {
		all = all[len(all)-k:]
	}
	return all
}

// FormatTimeline renders messages in the distiller's input shape:
// `**Speaker** [YYYY-MM-DD HH:MM]: text`. Speaker is the user name for user
// rows and the character name for assistant rows; non-dialogue rows are
// skipped. Long assistant replies are capped so they do not bloat the input
// or tempt a small model into continuing the roleplay.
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
			ts = t.Format("2006-01-02 15:04")
		}
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		if m.Role == "assistant" && utf8.RuneCountInString(text) > 400 {
			text = string([]rune(text)[:400]) + " …"
		}
		sb.WriteString("**" + speaker + "** [" + ts + "]: " + text + "\n")
	}
	return strings.TrimSpace(sb.String())
}

// BuildUser builds the extractor's user message: optional movement evidence
// (omitted entirely when empty, because an empty section invites noise), then
// the new conversation segment, then a short output reminder.
func BuildUser(movement, timeline string) string {
	var sb strings.Builder
	if s := strings.TrimSpace(movement); s != "" {
		sb.WriteString(s)
		sb.WriteString("\n\n")
	}
	sb.WriteString("[New Messages]\n")
	sb.WriteString(timeline)
	sb.WriteString("\n\n[Output requirement]\n")
	sb.WriteString("Return ONLY the distilled memory for the messages above, with [YYYY-MM-DD HH:MM] timestamps. ")
	sb.WriteString("Do not reply to, continue, or roleplay the conversation. No prose, no Markdown, no code fences.\n")
	return sb.String()
}

// ValidateOutput is the light guard for a slot response: non-empty, not
// truncated by max_tokens, and within the sanity character bound. There is no
// strict line parser.
func ValidateOutput(raw, finishReason string) (string, error) {
	text := strings.TrimSpace(raw)
	if finishReason == "length" {
		return "", fmt.Errorf("truncated by max_tokens (finish_reason=length)")
	}
	if text == "" {
		return "", fmt.Errorf("empty response")
	}
	if utf8.RuneCountInString(text) > MaxSlotChars {
		return "", fmt.Errorf("response too long (%d chars > %d)", utf8.RuneCountInString(text), MaxSlotChars)
	}
	return text, nil
}
