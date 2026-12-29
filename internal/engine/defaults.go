package engine

// DefaultTimeAnchorTemplate is the compiled-in time_anchor template.
//
// The format is deliberately self-describing: the Time line is always exact
// (rendered at assemble time, user timezone, no freshness caveat), while the
// Location line carries its OWN freshness in the wording ("GPS fix 5 min ago"
// vs "last GPS fix ... ; user may have moved since"). There is no block-level
// [LIVE]/[stale] claim that could contradict the data inside it — the old
// "[LIVE] ... 已过期" combination made models distrust (or over-trust) the
// whole line. See location.renderLocationText for the location phrasing.
const DefaultTimeAnchorTemplate = "<Current_Context>\nTime: {{isodate}} {{weekday}} {{time12}} ({{timezone}})\nLocation: {{location}}\n</Current_Context>"

// DefaultModules returns the starter set of compiled-in modules.
//
// Order decides position only. Each module carries a Level and a Floor:
//   - L1 locked : never trimmed (identity + live context).
//   - L2 distilled memory: evicted last among trimmable modules.
//   - L3 RAG     : evicted before distilled memory.
//   - L4 chat    : evicted before RAG.
//   - L5/L6 other: evicted first.
//
// Each trimmable module keeps at least its Floor (items/slots/hits/turns, or
// chars for web_search) regardless of budget; floors that exceed the soft
// target are still sent up to the hard max_input ceiling.
func DefaultModules() []Module {
	return []Module{
		{
			ID: "system", Kind: KindSystem, Role: "system", Order: 0, Enabled: true, Level: LevelLocked,
			Template: "You are a helpful roleplay partner. Follow the character card and user instructions.",
		},
		{
			ID: "time_anchor", Kind: KindTimeAnchor, Role: "system", Order: 5, Enabled: true, Level: LevelLocked,
			Template: DefaultTimeAnchorTemplate,
		},
		{
			ID: "character", Kind: KindCharacter, Role: "system", Order: 10, Enabled: true, Level: LevelLocked,
			Template: "{{character_card}}",
		},
		{
			// One slot per distillation run; newest slots are injected first.
			ID: "distilled", Kind: KindDistilled, Role: "system", Order: 40, Enabled: true,
			Level: LevelTrim, Floor: 6, Collection: "default",
			Template: "<Memory>\n{{items}}\n</Memory>",
		},
		{
			// External retrieval; kept above chat history but below distilled memory.
			ID: "rag", Kind: KindRAG, Role: "system", Order: 55, Enabled: true,
			Level: LevelRAG, Floor: 3, Collection: "personal_memory",
			Template: "<RAG_qdrant>\n{{rag}}\n</RAG_qdrant>",
		},
		{
			// Raw result of a /web_search command. Lowest tier: dropped first
			// beyond its character floor while it is in scope.
			ID: "web_search", Kind: KindWebSearch, Role: "system", Order: 56, Enabled: true,
			Level: LevelOther, KeepTurns: 1, FloorChars: 500,
			Template: "<Web_Search>\n{{web_search}}\n</Web_Search>",
		},
		{
			ID: "chat", Kind: KindChat, Role: "user", Order: 100, Enabled: true, Level: LevelChat,
		},
	}
}
