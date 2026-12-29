package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RoyChong5053/TavernLab/internal/distill"
	"github.com/RoyChong5053/TavernLab/internal/engine"
	"github.com/RoyChong5053/TavernLab/internal/settings"
	"github.com/RoyChong5053/TavernLab/internal/store"
)

func TestNormalizeModulesInfersKind(t *testing.T) {
	in := []engine.Module{{
		ID: "rag_mcp", Role: "system", Order: 55, Enabled: true,
		Template: "<RAG>\\n{{rag}}\\n</RAG>",
	}}
	out := normalizeModules(in)
	if len(out) != 1 {
		t.Fatalf("want 1 module, got %d", len(out))
	}
	if out[0].Kind != engine.KindRAG || out[0].Level != engine.LevelRAG || out[0].Floor != 3 {
		t.Fatalf("bad normalized module: %+v", out[0])
	}
	if again := normalizeModules(out); len(again) != 1 || again[0].Kind != engine.KindRAG {
		t.Fatalf("normalize must be idempotent, got %+v", again)
	}
}

func TestNormalizeModulesCoercesListLevels(t *testing.T) {
	in := []engine.Module{
		{ID: "rag_mcp", Kind: engine.KindRAG, Role: "system", Order: 55, Enabled: true, Level: engine.LevelLocked},
		{ID: "chat", Kind: engine.KindChat, Role: "user", Order: 100, Enabled: true, Level: engine.Level(99)},
		{ID: "distilled_state", Kind: "distilled_state", Role: "system", Order: 40, Enabled: true, Level: engine.LevelLocked},
		{ID: "distilled_log", Kind: "distilled_log", Role: "system", Order: 41, Enabled: true, Level: engine.LevelLocked,
			Template: "<User State(Distilled Memory)>\n{{distilled_state}}\n</User State>"},
		{ID: "web_search", Kind: engine.KindWebSearch, Role: "system", Order: 56, Enabled: true, Level: engine.LevelLocked},
	}
	out := normalizeModules(in)
	byID := map[string]engine.Module{}
	for _, b := range out {
		byID[b.ID] = b
	}
	if _, ok := byID["distilled_state"]; ok {
		t.Fatal("legacy distilled_state module must be dropped")
	}
	want := map[string]engine.Level{
		"rag_mcp":    engine.LevelRAG,
		"chat":       engine.LevelChat,
		"distilled":  engine.LevelTrim,
		"web_search": engine.LevelOther,
	}
	for id, lv := range want {
		m, ok := byID[id]
		if !ok {
			t.Fatalf("missing normalized module %s: %+v", id, out)
		}
		if m.Level != lv {
			t.Fatalf("%s level = %d, want %d", id, m.Level, lv)
		}
	}
	if byID["distilled"].Floor != 6 || byID["rag_mcp"].Floor != 3 || byID["web_search"].FloorChars != 500 {
		t.Fatalf("default floors not applied: %+v", out)
	}
	if !strings.Contains(byID["distilled"].Template, "{{items}}") {
		t.Fatalf("legacy distilled template must be migrated to {{items}}: %q", byID["distilled"].Template)
	}
}

func TestListInputsBuildsDistilledSlots(t *testing.T) {
	root := t.TempDir()
	for i, txt := range []string{"slot one", "slot two", "slot three"} {
		if err := distill.AppendSlot(root, "阿离", distill.Slot{
			Slot: time.Date(2026, 12, 30, 10+i, 0, 0, 0, time.UTC).Format(time.RFC3339),
			From: i * 8, To: (i + 1) * 8, Text: txt,
		}); err != nil {
			t.Fatal(err)
		}
	}
	modules := []engine.Module{{
		ID: "distilled", Kind: engine.KindDistilled, Role: "system", Order: 40, Enabled: true, Level: engine.LevelTrim, Floor: 2,
		Template: "<M>{{items}}</M>",
	}}
	s := settings.Settings{DistillContextSlots: 2}
	lists := listInputs(modules, nil, root, s, "阿离")
	if len(lists) != 1 || len(lists[0].Items) != 2 {
		t.Fatalf("want 2 newest slots (context_slots=2), got %+v", lists)
	}
	if lists[0].Floor != 2 || lists[0].FloorFromHead {
		t.Fatalf("slot floor must protect the newest 2 slots from the tail: %+v", lists[0])
	}
	if lists[0].Items[0].Text != "slot two" || lists[0].Items[1].Text != "slot three" {
		t.Fatalf("slots must be oldest-first newest-last: %+v", lists[0].Items)
	}
	if lists[0].Items[0].EvictRank >= lists[0].Items[1].EvictRank {
		t.Fatalf("oldest slot must have the lowest evict rank: %+v", lists[0].Items)
	}
}

func TestRenderModulesInjectsTimeAndCharacter(t *testing.T) {
	root := t.TempDir()
	base := charBase(root, "阿离")
	if err := saveCharCard(base, CharCard{Name: "阿离", Description: "温柔的角色卡"}); err != nil {
		t.Fatal(err)
	}
	modules := []engine.Module{
		{ID: "time", Kind: engine.KindTimeAnchor, Template: "今天是 {{isodate}} {{weekday}}"},
		{ID: "character", Kind: engine.KindCharacter, Template: "{{character_card}}"},
	}
	out := renderModules(root, "阿离", "Roy", modules)
	if strings.Contains(out[0].Content, "{{") || !strings.Contains(out[0].Content, "今天是") {
		t.Fatalf("time macros not resolved: %q", out[0].Content)
	}
	if out[1].Content != "温柔的角色卡" {
		t.Fatalf("character card not injected: %q", out[1].Content)
	}
}

func TestSaveImagesPersistsMedia(t *testing.T) {
	root := t.TempDir()
	// 1x1 transparent png
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	paths, urls, _ := saveImages(root, "阿离", []string{"data:image/png;base64," + png})
	if len(paths) != 1 || len(urls) != 1 {
		t.Fatalf("want 1 path/url, got %v %v", paths, urls)
	}
	if _, err := os.Stat(filepath.Join(charBase(root, "阿离"), paths[0])); err != nil {
		t.Fatalf("media not persisted: %v", err)
	}
	if !strings.HasPrefix(urls[0], "data:image/png;base64,") {
		t.Fatalf("bad data url: %s", urls[0])
	}
}

func TestAppendChatIDDedupesRetriedTurn(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	const id = "turn-abc123"
	first, err := st.AppendChatID("阿离", id, "user", "在吗")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != id {
		t.Fatalf("client id not honoured: %+v", first)
	}
	// The phone resends the same turn because it never saw the ack.
	again, err := st.AppendChatID("阿离", id, "user", "在吗")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || again.Time != first.Time {
		t.Fatalf("retry did not return the original row: %+v vs %+v", first, again)
	}
	msgs, _ := st.LoadAll("阿离")
	if len(msgs) != 1 {
		t.Fatalf("retry duplicated the row: %d rows", len(msgs))
	}
}

func TestFindTurnReportsStoredReply(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	// Unknown id: nothing found, so a fresh turn must be generated.
	if _, _, hasRow, _ := st.FindTurn("阿离", "nope"); hasRow {
		t.Fatal("empty session reported a stored turn")
	}
	u, _ := st.AppendChatID("阿离", "turn-1", "user", "hi")
	// User row stored but generation died: hasRow, no reply.
	_, _, hasRow, hasReply := st.FindTurn("阿离", "turn-1")
	if !hasRow || hasReply {
		t.Fatalf("want row without reply, got row=%v reply=%v", hasRow, hasReply)
	}
	if _, err := st.AppendChat("阿离", "assistant", "hello back"); err != nil {
		t.Fatal(err)
	}
	row, reply, hasRow, hasReply := st.FindTurn("阿离", "turn-1")
	if !hasRow || !hasReply {
		t.Fatalf("want row with reply, got row=%v reply=%v", hasRow, hasReply)
	}
	if row.ID != u.ID || reply.Text != "hello back" {
		t.Fatalf("bad turn pair: %+v %+v", row, reply)
	}
	// A junk id must never match, and must not break the append path.
	if _, err := st.AppendChatID("阿离", "bad id/with slash", "user", "x"); err != nil {
		t.Fatal(err)
	}
	msgs, _ := st.LoadAll("阿离")
	if len(msgs) != 3 {
		t.Fatalf("junk id should append normally: %d rows", len(msgs))
	}
	if msgs[2].ID == "bad id/with slash" {
		t.Fatal("unsanitised client id was stored verbatim")
	}
}

func TestAppendChatIDCreatedReportsCreation(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	first, created, err := st.AppendChatIDCreated("阿离", "turn-x", "user", "hi")
	if err != nil || !created {
		t.Fatalf("first append: created=%v err=%v", created, err)
	}
	again, created, err := st.AppendChatIDCreated("阿离", "turn-x", "user", "hi")
	if err != nil || created {
		t.Fatalf("second append must not create: created=%v err=%v", created, err)
	}
	if again.ID != first.ID || again.Time != first.Time {
		t.Fatalf("dedup returned a different row: %+v vs %+v", first, again)
	}
	if msgs, _ := st.LoadAll("阿离"); len(msgs) != 1 {
		t.Fatalf("want 1 row, got %d", len(msgs))
	}
}

func TestAssistantReplyID(t *testing.T) {
	if got := assistantReplyID(""); got != "" {
		t.Fatalf("empty key must map to empty, got %q", got)
	}
	const id = "0331909f-f2a7-45b2-a0d1-b178ff2bea07"
	if got := assistantReplyID(id); got != id+"-r" {
		t.Fatalf("bad reply id: %q", got)
	}
	// Too long to suffix within the store's 64-char id cap: fall back to random.
	if got := assistantReplyID(strings.Repeat("a", 61)); got != "" {
		t.Fatalf("overlong key must fall back, got %q", got)
	}
}

// TestAssistantReplyAppendIdempotentOnRace models the reported double reply: a
// retried phone turn races the original generation. Both may finish and append,
// but the reply-side idempotency key must settle exactly one assistant row, and
// FindTurn must still pair the user turn with that single reply.
func TestAssistantReplyAppendIdempotentOnRace(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	const turn = "0331909f-f2a7-45b2-a0d1-b178ff2bea07"
	if _, err := st.AppendChatID("Leer", turn, "user", "hi"); err != nil {
		t.Fatal(err)
	}
	replyID := assistantReplyID(turn)
	var wg sync.WaitGroup
	for _, text := range []string{"reply A", "reply B"} {
		wg.Add(1)
		go func(t string) {
			defer wg.Done()
			_, _, _ = st.AppendChatIDCreated("Leer", replyID, "assistant", t)
		}(text)
	}
	wg.Wait()

	msgs, _ := st.LoadAll("Leer")
	assistants := 0
	for _, m := range msgs {
		if m.Role == "assistant" {
			assistants++
		}
	}
	if assistants != 1 {
		t.Fatalf("racing retry persisted %d assistant rows, want 1", assistants)
	}
	if _, _, hasRow, hasReply := st.FindTurn("Leer", turn); !hasRow || !hasReply {
		t.Fatalf("FindTurn must pair the user turn with the single reply: row=%v reply=%v", hasRow, hasReply)
	}
}

func TestLoadMediaAsDataURLsRoundTrips(t *testing.T) {
	root := t.TempDir()
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	paths, _, _ := saveImages(root, "阿离", []string{"data:image/png;base64," + png})
	urls := loadMediaAsDataURLs(root, "阿离", paths)
	if len(urls) != 1 {
		t.Fatalf("want 1 rebuilt url, got %d", len(urls))
	}
	if !strings.HasPrefix(urls[0], "data:image/png;base64,") {
		t.Fatalf("bad rebuilt url: %s", urls[0])
	}
	if !strings.HasSuffix(urls[0], png) {
		t.Fatalf("rebuilt url lost the bytes: %s", urls[0])
	}
	// A missing file is skipped rather than poisoning the upstream request.
	if got := loadMediaAsDataURLs(root, "阿离", []string{"media/gone.png"}); len(got) != 0 {
		t.Fatalf("missing media should be skipped, got %v", got)
	}
}

func TestStoreArchiveAndLoad(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	if _, err := st.AppendChat("阿离", "user", "hello"); err != nil {
		t.Fatal(err)
	}
	name, err := st.Archive("阿离")
	if err != nil || name == "" {
		t.Fatalf("archive failed: %v %q", err, name)
	}
	msgs, err := st.LoadArchive("阿离", name)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "hello" {
		t.Fatalf("load archive failed: %v %v", err, msgs)
	}
	cur, _ := st.LoadAll("阿离")
	if len(cur) != 0 {
		t.Fatalf("chat should be fresh after archive, got %d", len(cur))
	}
}

func TestMigrateLegacyChats(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "chats"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "chats", "旧角色.jsonl"), []byte(`{"role":"user","text":"老数据","time":"2026-01-01T00:00:00Z"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := store.New(root)
	st.MigrateLegacyChats()
	msgs, _ := st.LoadAll("旧角色")
	if len(msgs) != 1 || msgs[0].Text != "老数据" {
		t.Fatalf("legacy migration failed: %v", msgs)
	}
}

func TestResolveMCPTimeoutCancelsRequest(t *testing.T) {
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()

	s := settings.Settings{
		MCPEnabled:    true,
		MCPURL:        srv.URL,
		MCPTimeout:    1,
		MCPCollection: "test_col",
	}
	started := time.Now()
	_, info, rerr := resolveMCP(context.Background(), s, t.TempDir(), "test", []engine.Message{{Role: "user", Content: "query"}})
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("MCP timeout was not honored: %s", elapsed)
	}
	if rerr == nil {
		t.Fatal("a timed-out recall must return an error (no fail-open)")
	}

	errText, _ := info["error"].(string)
	if !strings.Contains(errText, "mcp search timeout") {
		t.Fatalf("expected timeout error, got %v", info)
	}
	select {
	case <-handlerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("test server handler did not finish")
	}
}

// The thin client's contract: whatever rag-mcp-server returns is injected
// unchanged — no re-sorting, no per-hit truncation, no client-side budget.
func TestResolveMCPInjectsResponseVerbatim(t *testing.T) {
	payload := "Found 2 results:\n\n--- Result 1 (score: 0.931) ---\nID: 1\n记忆A\n\n--- Result 2 (score: 0.812) ---\nID: 2\n记忆B"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{"content": []map[string]any{{"type": "text", "text": payload}}},
		})
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	s := settings.Settings{MCPEnabled: true, MCPURL: srv.URL, MCPTimeout: 5, MCPCollection: "test_col"}
	items, info, rerr := resolveMCP(context.Background(), s, t.TempDir(), "test", []engine.Message{{Role: "user", Content: "我上周睡眠咋样"}})
	if rerr != nil {
		t.Fatalf("unexpected recall error: %v", rerr)
	}
	if len(items) != 2 {
		t.Fatalf("want one evictable item per result (2), got %d", len(items))
	}
	if !strings.Contains(items[0].Text, "记忆A") || !strings.Contains(items[1].Text, "记忆B") {
		t.Fatalf("hit text altered: %+v", items)
	}
	if items[0].EvictRank != 0.931 || items[1].EvictRank != 0.812 {
		t.Fatalf("scores not parsed: %+v", items)
	}
	if joined := items[0].Text + items[1].Text; strings.Contains(joined, "Found 2 results") {
		t.Fatalf("preamble should not be sent as a hit: %q", joined)
	}
	if c, ok := info["chars"].(int); !ok || c != utf8.RuneCountInString(payload) {
		t.Fatalf("audit info must report the payload rune count, got %v", info["chars"])
	}
}

func TestTurnGatesSerialiseRetries(t *testing.T) {
	g := newTurnGates()
	key := "阿离\x00turn-1"

	if !g.enter(context.Background(), key) {
		t.Fatal("first enter must acquire a free gate")
	}
	if !g.busy(key) {
		t.Fatal("gate must look busy while held")
	}
	// A retry arriving now must wait for the in-flight turn, not run beside it.
	got := make(chan bool, 1)
	go func() { got <- g.enter(context.Background(), key) }()
	select {
	case <-got:
		t.Fatal("second enter must not acquire a busy gate")
	case <-time.After(50 * time.Millisecond):
	}
	g.leave(key) // the holder stored its reply and released
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("waiter must acquire the gate after the holder leaves")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter never woke up")
	}
	if !g.busy(key) {
		t.Fatal("the woken caller must now own the gate")
	}
	// leave is idempotent: callers release early and again on return.
	g.leave(key)
	g.leave(key)
	g.leave("")
	if g.busy(key) {
		t.Fatal("gate must be free after leave")
	}

	// A caller that hung up gives up instead of generating.
	if !g.enter(context.Background(), "k2") {
		t.Fatal("free gate must be acquired")
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	waiting := make(chan bool, 1)
	go func() { waiting <- g.enter(cctx, "k2") }()
	select {
	case ok := <-waiting:
		if ok {
			t.Fatal("a cancelled caller must not acquire a busy gate")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter never returned")
	}
	g.leave("k2")
}

func TestDefaultChatModelNeverHardcodesGoneAlias(t *testing.T) {
	// One-api is the source of truth and aliases get renamed; the fallback must
	// come from settings, defaulting to auto-chat (never the removed auto-gemini).
	if got := defaultChatModel(settings.Settings{}); got != "auto-chat" {
		t.Fatalf("empty settings default = %q, want auto-chat", got)
	}
	if got := defaultChatModel(settings.Settings{ChatModel: "auto-agent"}); got != "auto-agent" {
		t.Fatalf("configured model = %q, want auto-agent", got)
	}
}

func TestChatModelSettingRoundTrips(t *testing.T) {
	root := t.TempDir()
	s := settings.Load(root)
	if s.ChatModel != "auto-chat" {
		t.Fatalf("fresh load ChatModel = %q, want auto-chat", s.ChatModel)
	}
	s.ChatModel = "auto-agent"
	if err := settings.Save(root, s); err != nil {
		t.Fatal(err)
	}
	if got := settings.Load(root).ChatModel; got != "auto-agent" {
		t.Fatalf("reload ChatModel = %q, want auto-agent", got)
	}
}

// A character's profile.json owns its recall (multi) and write (single)
// collections; a legacy character with no profile migrates once from the old
// global setting, and other characters never see its values (no cross-talk).
func TestProfileForMigratesAndScopesPerCharacter(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(charBase(root, "阿离"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := charBase(root, "阿离")
	if err := saveCharCard(base, CharCard{Name: "阿离", Description: "x"}); err != nil {
		t.Fatal(err)
	}
	glob := settings.Settings{MCPCollection: "global_recall"}

	// No profile.json -> one-time migration from the legacy global setting,
	// seeding BOTH recall and write so nothing silently stops working.
	if got := recallCSV(root, glob, "阿离"); got != "global_recall" {
		t.Fatalf("migrated recall: got %q, want global_recall", got)
	}
	if got := writeCollection(root, glob, "阿离"); got != "global_recall" {
		t.Fatalf("migrated write: got %q, want global_recall", got)
	}
	if src := profileSource(root, "阿离"); src != "migrated" {
		t.Fatalf("source = %q, want migrated", src)
	}

	// A concrete profile wins: recall is multi, write is a single explicit id.
	prof := DefaultProfile()
	prof.RAG.Collections = []string{"ali_recall", "knowledge"}
	prof.RAG.WriteCollection = "ali_recall"
	if err := saveCharProfile(base, prof); err != nil {
		t.Fatal(err)
	}
	if got := recallCSV(root, glob, "阿离"); got != "ali_recall,knowledge" {
		t.Fatalf("explicit recall: got %q, want ali_recall,knowledge", got)
	}
	if got := writeCollection(root, glob, "阿离"); got != "ali_recall" {
		t.Fatalf("explicit write: got %q, want ali_recall", got)
	}
	if src := profileSource(root, "阿离"); src != "character" {
		t.Fatalf("source = %q, want character", src)
	}

	// A different character still migrates from the global: no cross-talk.
	if err := os.MkdirAll(charBase(root, "小北"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := recallCSV(root, glob, "小北"); got != "global_recall" {
		t.Fatalf("other character: got %q, want global_recall", got)
	}
}

// An empty recall set means "recall nothing", not "server default".
func TestEmptyRecallMeansNoMemory(t *testing.T) {
	root := t.TempDir()
	base := charBase(root, "空空")
	if err := saveCharCard(base, CharCard{Name: "空空", Description: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := saveCharProfile(base, DefaultProfile()); err != nil {
		t.Fatal(err)
	}
	s := settings.Settings{MCPEnabled: true, MCPCollection: "global_recall"}
	items, info, rerr := resolveMCP(context.Background(), s, root, "空空", []engine.Message{{Role: "user", Content: "hi"}})
	if rerr != nil {
		t.Fatalf("no-recall character must not error, got %v", rerr)
	}
	if items != nil {
		t.Fatalf("empty recall must return no items, got %+v", items)
	}
	if info["recall"] != false {
		t.Fatalf("info.recall = %v, want false", info["recall"])
	}
}

// Only card.json makes a directory a real character; a dir with just a chat
// file (legacy main/test) is an orphan that the list hides and cleanup can
// reclaim/archive.
func TestHasCharCardDistinguishesOrphans(t *testing.T) {
	root := t.TempDir()
	orphan := charBase(root, "test")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Create(filepath.Join(orphan, "chat.jsonl")); err != nil {
		t.Fatal(err)
	}
	if hasCharCard(orphan) {
		t.Fatal("chat-only dir must not count as a card")
	}
	if err := saveCharCard(orphan, CharCard{Name: "test"}); err != nil {
		t.Fatal(err)
	}
	if !hasCharCard(orphan) {
		t.Fatal("dir with card.json must count as a card")
	}
}

// charBase must sanitize like the store does, or the API and the chat store
// would address different directories for names with odd characters.
func TestCharBaseUsesCleanSession(t *testing.T) {
	got := charBase("/data", "../evil/../x")
	want := filepath.Join("/data", "characters", store.CleanSession("../evil/../x"))
	if got != want {
		t.Fatalf("charBase = %q, want %q", got, want)
	}
	if strings.Contains(got, "..") {
		t.Fatalf("charBase escaped the characters dir: %q", got)
	}
}

// The chat audit must capture the thinking payload for later debugging while
// the persisted reply stays content-only.
func TestToAuditCapturesReasoning(t *testing.T) {
	up := []byte(`{"model":"auto-chat","messages":[{"role":"user","content":"hi"}],"max_tokens":8192}`)
	for name, respBody := range map[string]string{
		"reasoning field":        `{"choices":[{"message":{"role":"assistant","content":"OK","reasoning":"deep thought"},"finish_reason":"stop"}]}`,
		"reasoning_content wins": `{"choices":[{"message":{"role":"assistant","content":"OK","reasoning":"legacy","reasoning_content":"preferred"},"finish_reason":"stop"}]}`,
		"stream rebuilt":         `{"choices":[{"message":{"role":"assistant","content":"OK","reasoning_content":"streamed think"},"finish_reason":"stop"}],"stream_rebuilt":true}`,
	} {
		rec := toAudit("t1", "auto-chat", engine.AssembleResult{}, up, []byte(respBody), nil, nil)
		if rec.ReplyText != "OK" {
			t.Fatalf("%s: ReplyText = %q, want OK", name, rec.ReplyText)
		}
		want := map[string]string{
			"reasoning field":        "deep thought",
			"reasoning_content wins": "preferred",
			"stream rebuilt":         "streamed think",
		}[name]
		if rec.ReasoningText != want {
			t.Fatalf("%s: ReasoningText = %q, want %q", name, rec.ReasoningText, want)
		}
		if rec.ReasoningChars != len([]rune(want)) {
			t.Fatalf("%s: ReasoningChars = %d, want %d", name, rec.ReasoningChars, len([]rune(want)))
		}
	}

	// No thinking payload -> empty fields, audit JSON omits them.
	rec := toAudit("t2", "auto-chat", engine.AssembleResult{}, up,
		[]byte(`{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`), nil, nil)
	if rec.ReasoningText != "" || rec.ReasoningChars != 0 {
		t.Fatalf("no-thinking reply must leave reasoning fields empty, got %q/%d", rec.ReasoningText, rec.ReasoningChars)
	}
}

func TestParseRAGItemsFallback(t *testing.T) {
	items := parseRAGItems("plain text without result markers")
	if len(items) != 1 || items[0].Text != "plain text without result markers" {
		t.Fatalf("fallback must preserve the whole text as one item: %+v", items)
	}
}

func TestContextConfigHasNoOutputReserve(t *testing.T) {
	s := settings.Settings{HistoryMinTurns: 5}
	cfg := ctxFromSettings(s)
	if cfg.MaxInput != 16384 || cfg.Headroom != 4096 {
		t.Fatalf("max_input/headroom must be fixed 16384/4096: %+v", cfg)
	}
	if cfg.HistoryMinTurns != 5 {
		t.Fatalf("history_min_turns should flow from settings: %+v", cfg)
	}
	if cfg.MaxInput-cfg.Headroom != 12288 {
		t.Fatalf("soft target must be max input minus headroom")
	}
}

func TestForwardDistillAcceptsFreeProse(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"user [2026-12-30 12:55]: 好累\nassistant [2026-12-30 12:56]: 我陪着你"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	s := settings.Settings{Upstream: srv.URL}
	rec := distill.RunAudit{Session: "t", Kind: "slot"}
	text, _, outcome, errMsg := forwardDistill(srv.Client(), s, "auto-agent", 100, "sys", "user", &rec, func() {})
	if calls != 1 || outcome != "" || errMsg != "" || text == "" {
		t.Fatalf("free-form slot output must be accepted without strict parsing: calls=%d outcome=%q err=%q text=%q", calls, outcome, errMsg, text)
	}

	// Truncated by max_tokens is retryable once, then reported as truncated.
	calls = 0
	trunc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"partial"},"finish_reason":"length"}]}`)
	}))
	defer trunc.Close()
	s.Upstream = trunc.URL
	rec = distill.RunAudit{Session: "t", Kind: "slot"}
	_, _, outcome, _ = forwardDistill(trunc.Client(), s, "auto-agent", 100, "sys", "user", &rec, func() {})
	if calls != 2 || outcome != "truncated" {
		t.Fatalf("truncated response should retry once: calls=%d outcome=%q", calls, outcome)
	}

	// An empty response is retryable once (empty is transient).
	calls = 0
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`)
	}))
	defer empty.Close()
	s.Upstream = empty.URL
	rec = distill.RunAudit{Session: "t", Kind: "slot"}
	_, _, outcome, _ = forwardDistill(empty.Client(), s, "auto-agent", 100, "sys", "user", &rec, func() {})
	if calls != 2 || outcome != "empty-delta" {
		t.Fatalf("empty response should retry once: calls=%d outcome=%q", calls, outcome)
	}
}

func TestLegacySplitSettingsPromptIgnored(t *testing.T) {
	root := t.TempDir()
	raw := `{"distill_log_interval":4,"distill_state_interval":10,"distill_prompt":"old extractor","distill_log_prompt":"old log"}`
	if err := os.WriteFile(filepath.Join(root, "settings.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	s := settings.Load(root)
	if s.DistillPrompt != "" {
		t.Fatalf("legacy split settings must ignore old distill_prompt, got %q", s.DistillPrompt)
	}
	if s.DistillInterval != 4 {
		t.Fatalf("interval should still migrate, got %d", s.DistillInterval)
	}
	// A non-legacy file honours an explicitly configured global prompt.
	if err := os.WriteFile(filepath.Join(root, "settings.json"), []byte(`{"distill_prompt":"new custom"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := settings.Load(root).DistillPrompt; got != "new custom" {
		t.Fatalf("new config distill_prompt = %q, want new custom", got)
	}
}
