// Package store persists chats and audits as plain files so the whole
// data/ dir stays rclone-friendly (no sqlite native modules, no AVX).
//
// Layout invariant: every character is a self-contained package under
// data/characters/<name>/ holding card.json + avatar.* + chat.jsonl +
// archive/ + media/. session == character name; switching a character only
// changes which package is read, it never deletes or overwrites chat data.
package store

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ChatMessage is one JSONL row. Images holds media paths relative to the
// character package ("media/<id>.<ext>"), never absolute so data/ stays
// portable. ID is stable for client-side de-duplication (SSE/ntfy).
type ChatMessage struct {
	ID     string   `json:"id,omitempty"`
	Role   string   `json:"role"`
	Text   string   `json:"text"`
	Images []string `json:"images,omitempty"`
	Time   string   `json:"time"`
}

// Audit records one generation: the "why did the model say that" answer.
type Audit struct {
	ID          string         `json:"id"`
	Time        string         `json:"time"`
	Model       string         `json:"model"`
	Window      int            `json:"window,omitempty"`   // max_input_tokens hard ceiling
	Headroom    int            `json:"headroom,omitempty"` // configured headroom setting (safety margin)
	Overflow    bool           `json:"overflow,omitempty"` // assembled prompt exceeded max input
	Budget      int            `json:"budget_tokens"`
	TotalTok    int            `json:"total_tokens"`
	Estimate    int            `json:"estimate_tokens,omitempty"` // heuristic pre-call estimate
	Actual      int            `json:"actual_tokens,omitempty"`   // upstream usage.prompt_tokens
	Completion  int            `json:"completion_tokens,omitempty"`
	Finish      string         `json:"finish_reason,omitempty"` // stop | length | error | ...
	StreamError string         `json:"stream_error,omitempty"`  // non-empty when the upstream stream was cut
	Cut         bool           `json:"cut_detected,omitempty"`  // heuristic/explicit upstream-cut signature fired
	RetriedFrom string         `json:"retried_from,omitempty"`  // audit id of the cut attempt this one retries
	Superseded  string         `json:"superseded_by,omitempty"` // audit id of the retry that replaced this attempt
	Transport   map[string]any `json:"transport,omitempty"`     // per-hop stream counters (proxy.Forward)
	MaxTokens   int            `json:"max_tokens,omitempty"`
	ImageCount  int            `json:"image_count,omitempty"`
	Modules     []ModuleRow    `json:"modules"`
	Dropped     []string       `json:"dropped"`
	Raw         map[string]any `json:"raw_request"`
	ReplyText   string         `json:"reply_text,omitempty"`
	// Reasoning is the model's thinking payload (reasoning_content/reasoning),
	// audit-only: never persisted to chat history or shown in the chat UI.
	ReasoningText     string         `json:"reasoning_text,omitempty"`
	ReasoningChars    int            `json:"reasoning_chars,omitempty"`
	ReasoningTokens   int            `json:"reasoning_tokens,omitempty"`
	ReasoningReported bool           `json:"reasoning_reported,omitempty"`
	Upstream          map[string]any `json:"upstream_usage,omitempty"`
	Memory            map[string]any `json:"memory,omitempty"` // mcp recall: query/collection/hits/error
	// PromptText is the human-readable prompt actually sent to the provider,
	// i.e. AFTER any context_sanitize cleaning. When the audit Sanitize block
	// is present, PromptText == "what the model saw".
	PromptText string `json:"prompt_text,omitempty"`
	// Sanitize is the symbol-cleaning report (enabled / total_dropped /
	// by_category / per_message). Nil unless context_sanitize is enabled.
	Sanitize map[string]any `json:"sanitize,omitempty"`
}

// ModuleRow mirrors engine.ModuleUsage for storage.
type ModuleRow struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Order   int    `json:"order"`
	Level   int    `json:"level,omitempty"`
	Tokens  int    `json:"tokens"`
	Cut     bool   `json:"truncated"`
	Evicted int    `json:"evicted,omitempty"`
	Note    string `json:"dropped_note,omitempty"`
}

// Store is a data-root wrapper.
type Store struct {
	Root string
	mu   sync.Mutex // serializes append/archive against each other
}

// CleanSession maps a character name to a safe directory/file stem.
// Session is fixed to the character name (no user-facing session picker);
// path separators and ".." are neutralized, empty falls back to "main".
func CleanSession(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	for strings.Contains(name, "..") {
		name = strings.ReplaceAll(name, "..", "_")
	}
	if name == "" || name == "." {
		name = "main"
	}
	return name
}

// SafeCharName validates a user-supplied character name for creation.
// Returns the cleaned stem and false when the name is unusable or would
// collide after sanitizing with a different raw name.
func SafeCharName(name string) (string, bool) {
	raw := strings.TrimSpace(name)
	if raw == "" || raw == "." || raw == ".." {
		return "", false
	}
	clean := CleanSession(raw)
	if clean != raw {
		return "", false // reject path-ish names rather than silently remap
	}
	return clean, true
}

// New creates a store rooted at data/.
func New(root string) *Store { return &Store{Root: root} }

// CharDir returns the self-contained package dir for a character.
func (s *Store) CharDir(session string) string {
	return filepath.Join(s.Root, "characters", CleanSession(session))
}

func (s *Store) chatPath(session string) string {
	return filepath.Join(s.CharDir(session), "chat.jsonl")
}

// ChatSize returns the byte size of a character's chat.jsonl (0 when the
// file does not exist yet). Clients use it as the estimated payload size for
// a full history download so they can show a progress bar and speed.
func (s *Store) ChatSize(session string) int64 {
	fi, err := os.Stat(s.chatPath(session))
	if err != nil {
		return 0
	}
	return fi.Size()
}

// NewID returns a short random id for messages/media (no external deps).
func NewID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return time.Now().Format("20060102-150405.000000")
	}
	return hex.EncodeToString(b)
}

// isNoteRole reports whether a row is a transcript note: a record of
// something the server did on a turn. Notes are kept for the human reading
// the transcript and left out of the prompt, so they never count as the
// user message of a turn.
func isNoteRole(role string) bool {
	switch role {
	case "user", "assistant", "system":
		return false
	}
	return true
}

// AppendChat appends one message and returns the stored row (with id/time)
// so callers can broadcast it to SSE/ntfy subscribers. images are media
// paths relative to the character package.
func (s *Store) AppendChat(session, role, text string, images ...string) (ChatMessage, error) {
	return s.AppendChatID(session, "", role, text, images...)
}

// AppendChatID is AppendChat with a caller-supplied id, which doubles as an
// idempotency key. The phone client retries a turn it is not sure landed; if
// the first attempt did land, this returns the original row instead of writing
// a second copy. An empty id keeps the old random-id behaviour.
//
// Dedup scans only the tail of the file: a turn that is old enough to be out of
// the tail window is also long since confirmed by the client's own poller, and
// the scan stays cheap enough to run on every request.
func (s *Store) AppendChatID(session, id, role, text string, images ...string) (ChatMessage, error) {
	msg, _, err := s.AppendChatIDCreated(session, id, role, text, images...)
	return msg, err
}

// AppendChatIDCreated is AppendChatID plus whether a new row was written.
// created=false means a row with the same id already existed in the tail and is
// returned unchanged. Callers use this to avoid re-broadcasting a reply that a
// racing retry already persisted, so a duplicated client turn can never settle
// as two replies. See main.go assistantReplyID for the reply-side key.
func (s *Store) AppendChatIDCreated(session, id, role, text string, images ...string) (msg ChatMessage, created bool, err error) {
	session = CleanSession(session)
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.chatPath(session)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return ChatMessage{}, false, err
	}
	if id = sanitizeMessageID(id); id != "" {
		if existing, ok := s.tailHasID(session, id); ok {
			return existing, false, nil
		}
	} else {
		id = NewID()
	}

	msg = ChatMessage{
		ID:     id,
		Role:   role,
		Text:   text,
		Images: images,
		Time:   time.Now().Format(time.RFC3339),
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return ChatMessage{}, false, err
	}
	defer f.Close()
	b, _ := json.Marshal(msg)
	if _, err := f.Write(append(b, '\n')); err != nil {
		return ChatMessage{}, false, err
	}
	return msg, true, nil
}

// chatTailWindow is how many trailing rows the idempotency scan considers.
const chatTailWindow = 400

// chatTailBytes caps how much of chat.jsonl the scan reads from the end. The
// file is append-only, so the last slice is all a retry can possibly collide
// with; reading it keeps a turn's cost constant instead of O(chat length).
const chatTailBytes = 256 * 1024

// sanitizeMessageID keeps client-supplied ids to a shape that is safe in a
// JSONL field and in log lines. Anything else is discarded, which silently
// turns the call back into a normal append rather than rejecting the turn.
func sanitizeMessageID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 64 {
		return ""
	}
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return ""
		}
	}
	return raw
}

// tailHasID reports whether the tail of the session already contains id.
// Caller must hold s.mu.
func (s *Store) tailHasID(session, id string) (ChatMessage, bool) {
	found, _, hasRow, _ := s.findTurn(session, id)
	return found, hasRow
}

// findTurn locates the row with id in the session tail and reports the
// assistant row that belongs to it. A retried user turn with no reply means
// the previous attempt died mid-generation; one with a reply means the turn
// is fully done and the caller must not generate again.
//
// The reply is not always the very next row: a /web_search command leaves a
// transcript note ("web_search" role) between the user row and the assistant
// reply, because the note is written when the command runs and the reply
// comes after the generation. Treating that note as "no reply" made the phone's
// idempotent retry look unanswered, so the whole turn ran twice (a second
// web_search, a second generation). Note rows are therefore skipped while
// looking for the reply, exactly like DropTrailingAssistant does.
// Caller must hold s.mu.
func (s *Store) findTurn(session, id string) (row ChatMessage, next ChatMessage, hasRow, hasNext bool) {
	if id == "" {
		return ChatMessage{}, ChatMessage{}, false, false
	}
	f, err := os.Open(s.chatPath(session))
	if err != nil {
		return ChatMessage{}, ChatMessage{}, false, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return ChatMessage{}, ChatMessage{}, false, false
	}
	start := int64(0)
	if fi.Size() > chatTailBytes {
		start = fi.Size() - chatTailBytes
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ChatMessage{}, ChatMessage{}, false, false
	}
	buf := make([]byte, fi.Size()-start)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return ChatMessage{}, ChatMessage{}, false, false
	}
	lines := strings.Split(string(buf[:n]), "\n")
	// The first line is partial whenever we started mid-file.
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	if len(lines) > chatTailWindow {
		lines = lines[len(lines)-chatTailWindow:]
	}
	parsed := make([]ChatMessage, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m ChatMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		parsed = append(parsed, m)
	}
	for i := len(parsed) - 1; i >= 0; i-- {
		if parsed[i].ID != id {
			continue
		}
		// Scan forward for the reply. Transcript notes (web_search records)
		// sit between the user row and the reply and do not end the turn.
		for j := i + 1; j < len(parsed); j++ {
			if parsed[j].Role == "assistant" {
				return parsed[i], parsed[j], true, true
			}
			if parsed[j].Role == "user" {
				break // the next turn starts here: this one has no reply
			}
			if !isNoteRole(parsed[j].Role) {
				break // something unexpected: do not guess
			}
		}
		return parsed[i], ChatMessage{}, true, false
	}
	return ChatMessage{}, ChatMessage{}, false, false
}

// FindTurn is the exported form of findTurn: it locates a user turn by its
// client-supplied id and reports whether a reply to it already exists.
func (s *Store) FindTurn(session, id string) (row ChatMessage, reply ChatMessage, hasRow, hasReply bool) {
	session = CleanSession(session)
	if sanitizeMessageID(id) == "" {
		return ChatMessage{}, ChatMessage{}, false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findTurn(session, id)
}

// DropTrailingAssistant removes trailing assistant rows (including empty
// replies) from the session and atomically rewrites chat.jsonl, so a regenerate
// re-runs the last user turn instead of continuing the partial reply. The
// rewrite is temp+rename so a crash can never leave a half-written file.
//
// Returns the last remaining user row, the rows that were removed, and whether
// there is a user turn to regenerate from. When nothing needs dropping (the
// last row is already a user row) the file is left untouched.
func (s *Store) DropTrailingAssistant(session string) (lastUser ChatMessage, removed []ChatMessage, hasUser bool, err error) {
	session = CleanSession(session)
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.chatPath(session)
	all, err := loadJSONL(p)
	if err != nil {
		if os.IsNotExist(err) {
			return ChatMessage{}, nil, false, nil
		}
		return ChatMessage{}, nil, false, err
	}
	// Find the last user row. Transcript notes (web_search, distilled_memory,
	// ...) and assistant rows may sit after it: a distillation can append a
	// note after the assistant reply, which used to hide both the assistant
	// and the user from this function.
	ui := -1
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Role == "user" {
			ui = i
			break
		}
	}
	if ui < 0 {
		return ChatMessage{}, nil, false, nil
	}
	lastUser = all[ui]
	hasUser = true
	// Drop every assistant row after the last user (normally just the last
	// reply, possibly several rows if a legacy retry left duplicates), but
	// keep notes in place: they are part of the transcript/memory.
	kept := make([]ChatMessage, 0, len(all))
	for i, m := range all {
		if i > ui && m.Role == "assistant" {
			removed = append(removed, m)
			continue
		}
		kept = append(kept, m)
	}
	if len(removed) == 0 {
		return lastUser, nil, hasUser, nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".chat-*.tmp")
	if err != nil {
		return ChatMessage{}, nil, false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	w := bufio.NewWriter(tmp)
	for i := range kept {
		b, _ := json.Marshal(kept[i])
		if _, werr := w.Write(append(b, '\n')); werr != nil {
			_ = tmp.Close()
			return ChatMessage{}, nil, false, werr
		}
	}
	if ferr := w.Flush(); ferr != nil {
		_ = tmp.Close()
		return ChatMessage{}, nil, false, ferr
	}
	if serr := tmp.Sync(); serr != nil {
		_ = tmp.Close()
		return ChatMessage{}, nil, false, serr
	}
	if cerr := tmp.Close(); cerr != nil {
		return ChatMessage{}, nil, false, cerr
	}
	if rerr := os.Rename(tmpName, p); rerr != nil {
		return ChatMessage{}, nil, false, rerr
	}
	return lastUser, removed, hasUser, nil
}

// DeleteMessage removes the single row with id from the session and
// atomically rewrites chat.jsonl (temp+rename, same crash-safety as
// DropTrailingAssistant). Reports whether a row was actually removed.
// Only rows carrying a stable ID can be deleted; local-only optimistic
// bubbles have no ID and are simply never sent here.
func (s *Store) DeleteMessage(session, id string) (bool, error) {
	session = CleanSession(session)
	if sanitizeMessageID(id) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.chatPath(session)
	all, err := loadJSONL(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	kept := all[:0]
	removed := false
	for _, m := range all {
		if !removed && m.ID == id {
			removed = true
			continue
		}
		kept = append(kept, m)
	}
	if !removed {
		return false, nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".chat-*.tmp")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	w := bufio.NewWriter(tmp)
	for i := range kept {
		b, _ := json.Marshal(kept[i])
		if _, werr := w.Write(append(b, '\n')); werr != nil {
			_ = tmp.Close()
			return false, werr
		}
	}
	if ferr := w.Flush(); ferr != nil {
		_ = tmp.Close()
		return false, ferr
	}
	if serr := tmp.Sync(); serr != nil {
		_ = tmp.Close()
		return false, serr
	}
	if cerr := tmp.Close(); cerr != nil {
		return false, cerr
	}
	if rerr := os.Rename(tmpName, p); rerr != nil {
		return false, rerr
	}
	return true, nil
}

// SaveMedia writes an image under the character package media/ dir and
// returns its package-relative path ("media/<id>.<ext>").
func (s *Store) SaveMedia(session, ext string, data []byte) (string, error) {
	session = CleanSession(session)
	ext = strings.TrimPrefix(strings.ToLower(ext), ".")
	if ext == "" {
		ext = "png"
	}
	dir := filepath.Join(s.CharDir(session), "media")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := NewID() + "." + ext
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		return "", err
	}
	return "media/" + name, nil
}

// LoadAll reads every message oldest-first. Corrupt lines are skipped so one
// bad row never kills the whole history.
func (s *Store) LoadAll(session string) ([]ChatMessage, error) {
	session = CleanSession(session)
	f, err := os.Open(s.chatPath(session))
	if err != nil {
		if os.IsNotExist(err) {
			return []ChatMessage{}, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []ChatMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m ChatMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, sc.Err()
}

// Tail returns the total message count plus a window: the last `limit`
// messages, skipping `before` messages from the end (for "load earlier").
// limit<=0 means all.
func (s *Store) Tail(session string, limit, before int) (msgs []ChatMessage, total int, err error) {
	all, err := s.LoadAll(session)
	if err != nil {
		return nil, 0, err
	}
	total = len(all)
	if before < 0 {
		before = 0
	}
	if before >= total {
		return []ChatMessage{}, total, nil
	}
	end := total - before
	start := 0
	if limit > 0 && end-limit > 0 {
		start = end - limit
	}
	return all[start:end], total, nil
}

// TailAfter returns rows appended after the row with afterID (exclusive),
// plus the total count. ok=false means afterID was not found (deleted,
// archived, or unknown client state) and the caller should fall back to a
// full Tail. An empty afterID returns all rows with ok=true.
func (s *Store) TailAfter(session, afterID string) (msgs []ChatMessage, total int, ok bool, err error) {
	all, err := s.LoadAll(session)
	if err != nil {
		return nil, 0, false, err
	}
	total = len(all)
	if afterID == "" {
		return all, total, true, nil
	}
	for i, m := range all {
		if m.ID == afterID {
			return all[i+1:], total, true, nil
		}
	}
	return nil, total, false, nil
}

// Archive seals the current chat ("new chat" in ST terms): moves
// <角色>/chat.jsonl to <角色>/archive/<ts>.jsonl and starts fresh.
// Returns the archive filename ("" when there was nothing to archive).
func (s *Store) Archive(session string) (string, error) {
	session = CleanSession(session)
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.chatPath(session)
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return "", nil
	}
	dir := filepath.Join(s.CharDir(session), "archive")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := time.Now().Format("20060102-150405") + ".jsonl"
	if err := os.Rename(src, filepath.Join(dir, name)); err != nil {
		return "", err
	}
	return name, nil
}

// ListArchives returns archive filenames (newest first) for a character.
func (s *Store) ListArchives(session string) ([]string, error) {
	dir := filepath.Join(s.CharDir(session), "archive")
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	var names []string
	for _, e := range es {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	return names, nil
}

// LoadArchive reads one archived floor (name from ListArchives).
func (s *Store) LoadArchive(session, name string) ([]ChatMessage, error) {
	if strings.Contains(name, "/") || strings.Contains(name, "..") {
		return nil, os.ErrNotExist
	}
	return loadJSONL(filepath.Join(s.CharDir(session), "archive", name))
}

// loadJSONL reads messages from an explicit jsonl path.
func loadJSONL(p string) ([]ChatMessage, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []ChatMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m ChatMessage
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		out = append(out, m)
	}
	return out, sc.Err()
}

func (s *Store) SaveAudit(a Audit) error {
	dir := filepath.Join(s.Root, "audit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if a.Time == "" {
		a.Time = time.Now().Format(time.RFC3339)
	}
	b, _ := json.MarshalIndent(a, "", "  ")
	return os.WriteFile(filepath.Join(dir, a.ID+".json"), b, 0o644)
}

// ListAudits returns newest-first ids (cap 200).
func (s *Store) ListAudits() ([]string, error) {
	dir := filepath.Join(s.Root, "audit")
	es, err := os.ReadDir(dir)
	if err != nil {
		return []string{}, nil
	}
	ids := make([]string, 0, len(es))
	for _, e := range es {
		n := e.Name()
		// Distill runs share data/audit (one rclone backup) but belong to the
		// Distilled Memory panel, not the chat generation dropdown.
		if strings.HasSuffix(n, "-distill.json") {
			continue
		}
		if strings.HasSuffix(n, ".json") {
			ids = append(ids, strings.TrimSuffix(n, ".json"))
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	if len(ids) > 200 {
		ids = ids[:200]
	}
	return ids, nil
}

// LoadAudit reads one audit.
func (s *Store) LoadAudit(id string) (Audit, error) {
	var a Audit
	b, err := os.ReadFile(filepath.Join(s.Root, "audit", id+".json"))
	if err != nil {
		return a, err
	}
	err = json.Unmarshal(b, &a)
	return a, err
}

var archiveStamp = regexp.MustCompile(`-\d{8}-\d{6}\.jsonl$`)

// MigrateLegacyChats moves the pre-self-contained data/chats/<name>.jsonl
// (and data/chats/archive/*.jsonl) into each character package. It is
// idempotent and append-safe: existing target content is preserved.
func (s *Store) MigrateLegacyChats() {
	legacy := filepath.Join(s.Root, "chats")
	es, err := os.ReadDir(legacy)
	if err != nil {
		return
	}
	for _, e := range es {
		if e.IsDir() {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".jsonl")
		if name == e.Name() || name == "" {
			continue
		}
		s.moveLegacyChat(filepath.Join(legacy, e.Name()), name)
	}
	// legacy archives
	adir := filepath.Join(legacy, "archive")
	if aes, err := os.ReadDir(adir); err == nil {
		for _, e := range aes {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			char := archiveStamp.ReplaceAllString(e.Name(), "")
			if char == "" {
				continue
			}
			dstDir := filepath.Join(s.CharDir(char), "archive")
			_ = os.MkdirAll(dstDir, 0o755)
			dst := filepath.Join(dstDir, e.Name())
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			_ = os.Rename(filepath.Join(adir, e.Name()), dst)
		}
	}
}

func (s *Store) moveLegacyChat(src, session string) {
	base := s.CharDir(session)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return
	}
	dst := filepath.Join(base, "chat.jsonl")
	sb, err := os.ReadFile(src)
	if err != nil {
		return
	}
	if _, err := os.Stat(dst); os.IsNotExist(err) {
		_ = os.WriteFile(dst, sb, 0o644)
	} else {
		// append with newline separation, preserving both histories
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		if len(sb) > 0 && sb[len(sb)-1] != '\n' {
			sb = append(sb, '\n')
		}
		_, _ = f.Write(sb)
		_ = f.Close()
	}
	_ = os.Remove(src)
}
