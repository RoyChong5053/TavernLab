package engine

// Module kinds. These are the compiled-in "tools" the binary understands.
// A module's Kind is the single discriminator for how it is resolved at
// assemble time; there is no user-extensible macro language.
const (
	KindSystem     = "system"
	KindTimeAnchor = "time_anchor"
	KindCharacter  = "character"
	KindDistilled  = "distilled"
	KindRAG        = "rag"
	KindWebSearch  = "web_search"
	KindChat       = "chat"
	KindNote       = "note"
)

// ModuleSpec describes one compiled-in module kind for the Prompts-IDE UI.
// It is the single source of truth: the frontend renders whatever the backend
// reports here instead of hardcoding labels, descriptions or placeholders.
type ModuleSpec struct {
	Kind              string   `json:"kind"`
	Title             string   `json:"title"`
	Description       string   `json:"description"`
	Role              string   `json:"role"`
	Editable          bool     `json:"editable"`        // exposes a prompt textarea
	Placeholders      []string `json:"placeholders"`    // compiled placeholders (editable kinds)
	ImportsContext    bool     `json:"imports_context"` // pulls external data into the prompt
	DefaultLevel      Level    `json:"default_level"`
	DefaultFloor      int      `json:"default_floor,omitempty"`       // items kept regardless of budget (list modules)
	DefaultFloorChars int      `json:"default_floor_chars,omitempty"` // chars kept regardless of budget (text modules)
	DefaultOrder      int      `json:"default_order"`
	DefaultTemplate   string   `json:"default_template,omitempty"`
	Singleton         bool     `json:"singleton"` // at most one instance (compiled kinds)
}

// Catalog returns every module kind compiled into this binary, in default
// order. Only `note` is non-singleton and freely addable.
func Catalog() []ModuleSpec {
	return []ModuleSpec{
		{
			Kind: KindSystem, Title: "System Prompt", Role: "system", Editable: true,
			Description:  "Free-text system instruction. Sent as a system message verbatim.",
			DefaultLevel: LevelLocked, DefaultOrder: 0, Singleton: true,
			DefaultTemplate: "You are a helpful roleplay partner. Follow the character card and user instructions.",
		},
		{
			Kind: KindTimeAnchor, Title: "Time & Location", Role: "system", Editable: true,
			Description:    "Live anchor rendered by the binary each turn: the exact current time (user timezone) and the user's location from phone GPS. The Location line states its own fix age, so stale data is never ambiguous. Format is stable.",
			Placeholders:   []string{"{{isodate}}", "{{date}}", "{{time}}", "{{time12}}", "{{weekday}}", "{{weekday_zh}}", "{{daypart}}", "{{datetime}}", "{{timestamp}}", "{{timezone}}", "{{location}}", "{{user}}"},
			ImportsContext: true,
			DefaultLevel:   LevelLocked, DefaultOrder: 5, Singleton: true,
			DefaultTemplate: DefaultTimeAnchorTemplate,
		},
		{
			Kind: KindCharacter, Title: "Character Card", Role: "system",
			Description:    "The active character's description, injected from its card.json. Edit it on the Characters page.",
			ImportsContext: true,
			DefaultLevel:   LevelLocked, DefaultOrder: 10, Singleton: true,
			DefaultTemplate: "{{character_card}}",
		},
		{
			Kind: KindDistilled, Title: "Distilled Memory", Role: "system",
			Description:    "The newest distilled memory slots (one slot per distillation run, timestamps inside). Newest slots are kept; the floor guarantees at least N slots, and extra slots stay while they fit the budget.",
			ImportsContext: true,
			DefaultLevel:   LevelTrim, DefaultFloor: 6, DefaultOrder: 40, Singleton: true,
			DefaultTemplate: "<Memory>\n{{items}}\n</Memory>",
		},
		{
			Kind: KindRAG, Title: "Retrieved Context (RAG)", Role: "system",
			Description:    "External knowledge retrieved from the active character's recall collections via MCP. Configure recall on the Memory page.",
			ImportsContext: true,
			DefaultLevel:   LevelRAG, DefaultFloor: 3, DefaultOrder: 55, Singleton: true,
			DefaultTemplate: "<RAG_qdrant>\n{{rag}}\n</RAG_qdrant>",
		},
		{
			Kind: KindWebSearch, Title: "Web Search", Role: "system",
			Description: "Raw results of the web search that ran on this turn, injected by the server when you use the /web_search command. " +
				"The material is fresh: it stays for the number of turns set on this module and then leaves the context. " +
				"The floor is a minimum number of characters kept under budget pressure. " +
				"What was found also lives in the web collection, so later turns recall it through RAG instead.",
			ImportsContext:    true,
			DefaultLevel:      LevelOther,
			DefaultFloorChars: 500,
			DefaultOrder:      56,
			Singleton:         true,
			DefaultTemplate:   "<Web_Search>\n{{web_search}}\n</Web_Search>",
		},
		{
			Kind: KindChat, Title: "Chat History", Role: "user",
			Description:    "The conversation, slid server-side from full history. The floor is the minimum number of turns kept; window and headroom are fixed (16384 / 4096).",
			ImportsContext: true,
			DefaultLevel:   LevelChat, DefaultOrder: 100, Singleton: true,
		},
		{
			Kind: KindNote, Title: "Author Note", Role: "system", Editable: true,
			Description:  "An extra instruction you add ad hoc. Give it a title and prompt; add as many as you need.",
			DefaultLevel: LevelLocked, DefaultOrder: 20, Singleton: false,
		},
	}
}

// SpecFor returns the catalog entry for a kind, and whether it exists.
func SpecFor(kind string) (ModuleSpec, bool) {
	for _, s := range Catalog() {
		if s.Kind == kind {
			return s, true
		}
	}
	return ModuleSpec{}, false
}
