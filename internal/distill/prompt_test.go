package distill

import (
	"strings"
	"testing"
)

// TestDefaultPromptKeepsCoreRules pins the behaviour the slot memory model
// depends on: keep user's wording, condense assistant, keep timestamps,
// no strict STATE/LOG split, and the model must not roleplay.
func TestDefaultPromptKeepsCoreRules(t *testing.T) {
	for _, want := range []string{
		"{{user}}", "{{isodate}}", "{{weekday}}", "{{time}}", "{{timezone}}",
		"原始措辞", "assistant", "YYYY-MM-DD HH:MM", "浓缩回忆",
		"不限制字数", "你不是聊天对象", "角色扮演", "不编造",
	} {
		if !strings.Contains(DefaultPrompt, want) {
			t.Errorf("default prompt missing %q", want)
		}
	}
	for _, legacy := range []string{"[USER STATE]", "[LOG]", "[STATE]"} {
		if strings.Contains(DefaultPrompt, legacy) {
			t.Errorf("default prompt should not use the old split format %q", legacy)
		}
	}
}
