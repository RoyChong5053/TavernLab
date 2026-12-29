package engine

import (
	"strings"
	"testing"
)

func lockedSys(sys string) []Module {
	return []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: sys},
		{ID: "chat", Kind: KindChat, Role: "user", Order: 100, Enabled: true, Level: LevelChat},
	}
}

func TestLockedFits(t *testing.T) {
	defer SetTextScale(1.0)
	res := Assemble(Input{
		Modules: lockedSys("You are helpful."),
		Cfg:     DefaultConfig(),
		Turns:   []Message{{Role: "user", Content: "hi"}},
	})
	if res.Overflow {
		t.Fatal("unexpected overflow")
	}
	if res.BudgetTok != 16384-4096 {
		t.Fatalf("want soft target 12288, got %d", res.BudgetTok)
	}
	if len(res.Messages) < 2 {
		t.Fatalf("want system+user, got %d", len(res.Messages))
	}
}

func TestLockedOverflow(t *testing.T) {
	defer SetTextScale(1.0)
	big := strings.Repeat("字", 40000) // ~40k tokens, L1, uncuttable
	res := Assemble(Input{
		Modules: []Module{
			{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: big},
			{ID: "chat", Kind: KindChat, Role: "user", Order: 100, Enabled: true, Level: LevelChat},
		},
		Cfg:   DefaultConfig(),
		Turns: []Message{{Role: "user", Content: "hi"}},
	})
	if !res.Overflow {
		t.Fatal("want overflow for 40k locked module")
	}
}

func TestOtherLevelDroppedFirst(t *testing.T) {
	defer SetTextScale(1.0)
	big := strings.Repeat("新", 20000) // 20k tokens, must be dropped
	res := Assemble(Input{
		Modules: []Module{
			{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
			{ID: "news", Kind: KindNote, Role: "system", Order: 60, Enabled: true, Level: LevelOther, Template: big},
			{ID: "chat", Kind: KindChat, Role: "user", Order: 100, Enabled: true, Level: LevelChat},
		},
		Cfg:   DefaultConfig(),
		Turns: []Message{{Role: "user", Content: "hi"}},
	})
	for _, m := range res.Messages {
		if strings.Contains(m.Content, "新") {
			t.Fatal("L5 module should have been dropped")
		}
	}
	found := false
	for _, d := range res.Dropped {
		if strings.Contains(d, "news") {
			found = true
		}
	}
	if !found {
		t.Fatalf("want dropped note for news, got %v", res.Dropped)
	}
}

func TestChatFloorProtectsNewest(t *testing.T) {
	defer SetTextScale(1.0)
	c := ContextConfig{MaxInput: 8192, Headroom: 4096, HistoryMinTurns: 2} // keep >= 4 msgs
	var turns []Message
	for i := 0; i < 12; i++ {
		turns = append(turns, Message{Role: "user", Content: strings.Repeat("字", 1000)})
	}
	turns = append(turns, Message{Role: "user", Content: "NEWEST" + strings.Repeat("字", 1000)})
	res := Assemble(Input{Modules: lockedSys("sys"), Cfg: c, Turns: turns})
	last := res.Messages[len(res.Messages)-1]
	if !strings.HasPrefix(last.Content, "NEWEST") {
		t.Fatalf("newest turn must survive, got %q", last.Content[:20])
	}
	// Only the newest few should fit in a 4k budget of ~1004-token turns.
	if len(res.Messages) > 6 {
		t.Fatalf("window should have evicted older turns, kept %d messages", len(res.Messages))
	}
}

func TestRAGLowestScoreEvictedFirst(t *testing.T) {
	defer SetTextScale(1.0)
	c := ContextConfig{MaxInput: 2600, Headroom: 0, HistoryMinTurns: 1}
	modules := []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
		{ID: "rag", Kind: KindRAG, Role: "system", Order: 55, Enabled: true, Level: LevelRAG, Template: "<r>{{rag}}</r>"},
		{ID: "chat", Kind: KindChat, Role: "user", Order: 100, Enabled: true, Level: LevelChat},
	}
	lists := []ItemList{{BlockID: "rag", Floor: 0, FloorFromHead: true, Items: []Item{
		{Text: "BEST" + strings.Repeat("字", 1200), EvictRank: 0.9},
		{Text: "MID" + strings.Repeat("字", 1200), EvictRank: 0.5},
		{Text: "WORST" + strings.Repeat("字", 1200), EvictRank: 0.1},
	}}}
	res := Assemble(Input{Modules: modules, Cfg: c, Turns: []Message{{Role: "user", Content: "hi"}}, Lists: lists})
	joined := res.PromptText
	if strings.Contains(joined, "WORST") {
		t.Fatal("lowest-score chunk must be evicted first")
	}
	if !strings.Contains(joined, "BEST") {
		t.Fatal("best chunk must survive")
	}
}

func TestImageTokensCounted(t *testing.T) {
	defer SetTextScale(1.0)
	res := Assemble(Input{
		Modules: lockedSys("sys"),
		Cfg:     DefaultConfig(),
		Turns:   []Message{{Role: "user", Content: "look", ImageTokens: 3000}},
	})
	if res.TotalTok < 3000 {
		t.Fatalf("image tokens must count toward the budget, got %d", res.TotalTok)
	}
}

func TestTextScaleCalibration(t *testing.T) {
	defer SetTextScale(1.0)
	raw := EstimateTokens("字字字字字字字字字字") // 10 CJK runes -> raw 10
	SetTextScale(0.5)
	if got := EstimateTokens("字字字字字字字字字字"); got >= raw || got != 5 {
		t.Fatalf("scale 0.5 on raw %d: want 5, got %d", raw, got)
	}
}

func intp(v int) *int { return &v }

func TestResolvePriorityDefaults(t *testing.T) {
	cases := []struct {
		m    Module
		want int
	}{
		{Module{Kind: KindChat}, 0},
		{Module{Kind: KindRAG}, 1},
		{Module{Kind: KindDistilled}, 2},
		{Module{Kind: KindChat, EvictPriority: intp(2)}, 2},
		{Module{Kind: KindRAG, EvictPriority: intp(0)}, 0},
	}
	for _, c := range cases {
		if got := resolvePriority(c.m); got != c.want {
			t.Fatalf("resolvePriority(%s) = %d, want %d", c.m.Kind, got, c.want)
		}
	}
}

func TestL2PriorityBeatsRank(t *testing.T) {
	defer SetTextScale(1.0)
	// Two equal-size L2 lists. lowpri has a HIGH rank (0.9) but priority 0;
	// highpri has a LOW rank (0.1) but priority 1. Only one item can fit.
	// The old scalar rule evicted highpri first (rank 0.1); priority must
	// instead drain the whole lowpri tier first.
	modules := []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
		{ID: "lowpri", Kind: KindNote, Role: "system", Order: 10, Enabled: true, Level: LevelTrim, Template: "<a>{{items}}</a>", EvictPriority: intp(0)},
		{ID: "highpri", Kind: KindNote, Role: "system", Order: 20, Enabled: true, Level: LevelTrim, Template: "<b>{{items}}</b>", EvictPriority: intp(1)},
	}
	lists := []ItemList{
		{BlockID: "lowpri", Items: []Item{{Text: "LOWPRI" + strings.Repeat("字", 600), EvictRank: 0.9}}},
		{BlockID: "highpri", Items: []Item{{Text: "HIGHPRI" + strings.Repeat("字", 600), EvictRank: 0.1}}},
	}
	res := Assemble(Input{Modules: modules, Cfg: ContextConfig{MaxInput: 1000, Headroom: 0, HistoryMinTurns: 1}, Lists: lists})
	if strings.Contains(res.PromptText, "LOWPRI") {
		t.Fatal("lower-priority tier must be evicted first regardless of rank")
	}
	if !strings.Contains(res.PromptText, "HIGHPRI") {
		t.Fatal("higher-priority tier must survive")
	}
}

func TestDistilledSlotEvictsOldestSlot(t *testing.T) {
	defer SetTextScale(1.0)
	// Slots are a newest-N list; the floor protects the newest slot, so under
	// pressure the engine drops the oldest slot (never the newest).
	modules := []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
		{ID: "distilled", Kind: KindDistilled, Role: "system", Order: 40, Enabled: true, Level: LevelTrim, Template: "<m>{{items}}</m>"},
	}
	lists := []ItemList{{BlockID: "distilled", Floor: 1, FloorFromHead: false, Weight: 1, Items: []Item{
		{Text: "OLD" + strings.Repeat("字", 600), EvictRank: 0},
		{Text: "NEW" + strings.Repeat("字", 600), EvictRank: 1},
	}}}
	res := Assemble(Input{Modules: modules, Cfg: ContextConfig{MaxInput: 1000, Headroom: 0, HistoryMinTurns: 1}, Lists: lists})
	if strings.Contains(res.PromptText, "OLD") {
		t.Fatal("oldest slot must be evicted first")
	}
	if !strings.Contains(res.PromptText, "NEW") {
		t.Fatal("newest slot must survive the floor")
	}
}

func TestUnresolvedDropped(t *testing.T) {
	modules := []Module{{
		ID: "note", Kind: KindNote, Role: "system", Order: 40, Enabled: true, Level: LevelLocked,
		Template: "<x>{{whatever}}</x>",
	}}
	res := Assemble(Input{Modules: modules, Cfg: DefaultConfig()})
	found := false
	for _, d := range res.Dropped {
		if strings.Contains(d, "unresolved") {
			found = true
		}
	}
	if !found {
		t.Fatalf("want unresolved drop, got %v", res.Dropped)
	}
}

func TestRAGFloorKeepsBestHitsOnline(t *testing.T) {
	defer SetTextScale(1.0)
	// Small window where only the floor of 2 RAG hits can survive; the
	// lowest-scored hit must be evicted and the best two must stay.
	modules := []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
		{ID: "rag", Kind: KindRAG, Role: "system", Order: 55, Enabled: true, Level: LevelRAG, Template: "<r>{{rag}}</r>"},
		{ID: "chat", Kind: KindChat, Role: "user", Order: 100, Enabled: true, Level: LevelChat},
	}
	lists := []ItemList{{BlockID: "rag", Floor: 2, FloorFromHead: true, Items: []Item{
		{Text: "TOP1" + strings.Repeat("字", 300), EvictRank: 0.9},
		{Text: "TOP2" + strings.Repeat("字", 300), EvictRank: 0.7},
		{Text: "LOW3" + strings.Repeat("字", 300), EvictRank: 0.2},
	}}}
	res := Assemble(Input{Modules: modules, Cfg: ContextConfig{MaxInput: 900, Headroom: 0, HistoryMinTurns: 1}, Turns: []Message{{Role: "user", Content: "hi"}}, Lists: lists})
	joined := res.PromptText
	if !strings.Contains(joined, "TOP1") || !strings.Contains(joined, "TOP2") {
		t.Fatal("protected top RAG hits must survive the floor")
	}
	if strings.Contains(joined, "LOW3") {
		t.Fatal("lowest-score hit beyond the floor must be evicted first")
	}
}

func TestEvictedItemRefillsLeftoverHeadroom(t *testing.T) {
	defer SetTextScale(1.0)
	// A big low-priority item and a small one: greedy eviction may overshoot,
	// but the re-add pass must fill leftover room with an evicted item.
	modules := []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
		{ID: "low", Kind: KindNote, Role: "system", Order: 10, Enabled: true, Level: LevelTrim, Template: "<a>{{items}}</a>", EvictPriority: intp(0)},
		{ID: "high", Kind: KindNote, Role: "system", Order: 20, Enabled: true, Level: LevelTrim, Template: "<b>{{items}}</b>", EvictPriority: intp(1)},
	}
	lists := []ItemList{
		{BlockID: "low", Items: []Item{{Text: strings.Repeat("字", 250), EvictRank: 0.5}, {Text: strings.Repeat("字", 100), EvictRank: 0.1}}},
		{BlockID: "high", Items: []Item{{Text: "KEEP" + strings.Repeat("字", 200), EvictRank: 0.9}}},
	}
	res := Assemble(Input{Modules: modules, Cfg: ContextConfig{MaxInput: 480, Headroom: 0, HistoryMinTurns: 1}, Lists: lists})
	if res.TotalTok > res.BudgetTok {
		t.Fatalf("total %d exceeds budget %d", res.TotalTok, res.BudgetTok)
	}
	if res.TotalTok < res.BudgetTok-50 {
		t.Fatalf("left %d tokens unused while items were evicted (total=%d budget=%d)", res.BudgetTok-res.TotalTok, res.TotalTok, res.BudgetTok)
	}
}

func TestTierOrderEvictsHighestLevelFirst(t *testing.T) {
	defer SetTextScale(1.0)
	// All modules exceed the target; L5 note is evicted first, then extra L4
	// chat turns, then L3 rag, while L2 distilled (and the chat floor) survive.
	modules := []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
		{ID: "distilled", Kind: KindDistilled, Role: "system", Order: 40, Enabled: true, Level: LevelTrim, Template: "<m>{{items}}</m>"},
		{ID: "rag", Kind: KindRAG, Role: "system", Order: 55, Enabled: true, Level: LevelRAG, Template: "<r>{{rag}}</r>"},
		{ID: "chat", Kind: KindChat, Role: "user", Order: 100, Enabled: true, Level: LevelChat},
		{ID: "note", Kind: KindNote, Role: "system", Order: 60, Enabled: true, Level: LevelOther, Template: "<n>{{items}}</n>"},
	}
	lists := []ItemList{
		{BlockID: "distilled", Items: []Item{{Text: "DIST" + strings.Repeat("字", 300), EvictRank: 0}}},
		{BlockID: "rag", Items: []Item{{Text: "RAG" + strings.Repeat("字", 300), EvictRank: 0}}},
		{BlockID: "note", Items: []Item{{Text: "NOTE" + strings.Repeat("字", 300), EvictRank: 0}}},
	}
	turns := []Message{
		{Role: "user", Content: "OLDCHAT" + strings.Repeat("字", 300)},
		{Role: "assistant", Content: "MIDCHAT" + strings.Repeat("字", 300)},
		{Role: "user", Content: "NEWCHAT" + strings.Repeat("字", 300)},
	}
	res := Assemble(Input{Modules: modules, Cfg: ContextConfig{MaxInput: 1200, Headroom: 0, HistoryMinTurns: 1}, Turns: turns, Lists: lists})
	if strings.Contains(res.PromptText, "NOTE") {
		t.Fatalf("L5 note must be evicted first: %s", res.PromptText)
	}
	if strings.Contains(res.PromptText, "OLDCHAT") {
		t.Fatalf("old L4 chat turns must be evicted before L3/L2: %s", res.PromptText)
	}
	if strings.Contains(res.PromptText, "RAG") {
		t.Fatalf("L3 rag must be evicted before L2: %s", res.PromptText)
	}
	if !strings.Contains(res.PromptText, "DIST") {
		t.Fatalf("L2 distilled must be trimmed last: %s", res.PromptText)
	}
	if !strings.Contains(res.PromptText, "NEWCHAT") {
		t.Fatalf("chat floor must protect the newest turn: %s", res.PromptText)
	}
}

func TestFloorsUseHeadroomUpToHardLimit(t *testing.T) {
	defer SetTextScale(1.0)
	// The newest slot (tail) is protected by the floor. Floors may exceed the
	// soft target (1000-500=500) and use the headroom up to the hard limit
	// (1000), so the newest slot survives and the older extra slot is evicted.
	modules := []Module{
		{ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked, Template: "sys"},
		{ID: "distilled", Kind: KindDistilled, Role: "system", Order: 40, Enabled: true, Level: LevelTrim, Template: "<m>{{items}}</m>"},
	}
	lists := []ItemList{{BlockID: "distilled", Floor: 1, FloorFromHead: false, Weight: 1, Items: []Item{
		{Text: "DROP" + strings.Repeat("字", 400), EvictRank: 0},
		{Text: "KEEP" + strings.Repeat("字", 400), EvictRank: 1},
	}}}
	res := Assemble(Input{Modules: modules, Cfg: ContextConfig{MaxInput: 1000, Headroom: 500, HistoryMinTurns: 1}, Lists: lists})
	if !strings.Contains(res.PromptText, "KEEP") {
		t.Fatalf("floor slot must survive: %s", res.PromptText)
	}
	if strings.Contains(res.PromptText, "DROP") {
		t.Fatalf("extra slot beyond floor should be evicted: %s", res.PromptText)
	}
	if res.Overflow {
		t.Fatalf("floors within hard limit must not overflow (total=%d)", res.TotalTok)
	}
}
