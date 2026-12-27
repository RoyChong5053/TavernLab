package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RoyChong5053/TavernLab/internal/engine"
	"github.com/RoyChong5053/TavernLab/internal/settings"
)

// Recall enhancement modules (Memory page, opt-in):
//
//  1. Reranker collection routing: compare the current user message against a
//     per-collection probe sentence with the local llama.cpp reranker. When the
//     top-scoring collection wins by at least rag_rerank_margin, recall ONLY
//     that collection; otherwise fall back to the character's whole recall set.
//  2. LLM query rewrite: ask the same model that powers distilled memory
//     (settings.distill_model, fallback main chat model) to turn the latest
//     user message + recent context into one standalone retrieval query.
//
// Both helpers are fail-open enhancers: any error, timeout or low margin
// falls back to the pre-existing behaviour (raw latest user text / all recall
// collections). Neither touches mneme's own no-fail-open recall contract.

// defaultRouteProbes are the built-in comparison sentences for known
// collections. The Memory page shows them in editable boxes; a custom probe in
// settings overrides the preset, empty/blank falls back to it.
var defaultRouteProbes = map[string]string{
	"leer-chat":         "角色自己的聊天记忆：与用户聊过的日常生活、手机/电脑使用体验、用户偏好、共同经历与回忆",
	"leer-chat-jina-v5": "角色自己的聊天记忆：与用户聊过的日常生活、手机/电脑使用体验、用户偏好、共同经历与回忆",
	"lenneth-chat":      "角色自己的聊天记忆：与用户聊过的日常生活、情绪、偏好、共同经历与回忆",
	"global_memory":     "工程与开发知识：TavernLab、mneme、RAG 检索、代码架构、部署与调试经验",
	"osho-book":         "奥修书籍知识库：哲学、灵性、静心、观察者与被观察者",
	"book_cache":        "哲学类书籍：单独中的洞见、灵性书籍、哲学思想",
	"web_cache":         "网页归档资料：新闻、教程、网上查到的信息",
	"video_transcript":  "视频转录稿：视频里讲过的内容与观点",
	"my_note":           "个人笔记与归档：书签、网赚账号、旧资料",
	"mycode_memory":     "代码库记忆：项目源码与实现细节",
}

func defaultRouteProbe(collection string) string {
	if p, ok := defaultRouteProbes[collection]; ok && strings.TrimSpace(p) != "" {
		return p
	}
	return "关于 " + collection + " 的记忆、资料或知识"
}

func routeProbe(s settings.Settings, collection string) string {
	if p := strings.TrimSpace(s.RAGRouteProbes[collection]); p != "" {
		return p
	}
	return defaultRouteProbe(collection)
}

// ragRerankURL returns the reranker endpoint for recall routing. Empty
// rag_rerank_url follows the existing expression reranker URL (the m64 box
// serves jina-reranker on 11437).
func ragRerankURL(s settings.Settings) string {
	return firstNonEmpty(strings.TrimSpace(s.RAGRerankURL), strings.TrimSpace(s.RerankURL), "http://127.0.0.1:11437")
}

func effectiveRAGRerankMargin(s settings.Settings) float64 {
	if s.RAGRerankMargin <= 0 {
		return 0.15
	}
	return s.RAGRerankMargin
}

// ragQueryModel is the standalone-query rewriter: same model selection as
// distilled memory (dedicated distill_model, e.g. auto-agent, else main model).
func ragQueryModel(s settings.Settings) string {
	return firstNonEmpty(s.DistillModel, defaultChatModel(s))
}

type rerankCandidate struct {
	Collection string  `json:"collection"`
	Score      float64 `json:"score"`
}

// routeRecallCollections picks the winning collection from cols using the
// reranker. It returns the collections that should actually be searched plus a
// telemetry map stored in the audit record. Never returns an empty selection
// when cols is non-empty.
func routeRecallCollections(ctx context.Context, s settings.Settings, cols []string, query string) ([]string, map[string]any) {
	info := map[string]any{
		"enabled":           true,
		"query":             query,
		"input_collections": cols,
		"threshold":         effectiveRAGRerankMargin(s),
	}
	if len(cols) == 0 {
		info["used_collections"] = []string{}
		info["reason"] = "no_collections"
		return cols, info
	}
	if len(cols) == 1 {
		info["used_collections"] = cols
		info["reason"] = "single_collection"
		return cols, info
	}
	if strings.TrimSpace(query) == "" {
		info["used_collections"] = cols
		info["reason"] = "empty_query"
		return cols, info
	}

	url := strings.TrimRight(ragRerankURL(s), "/") + "/v1/rerank"
	docs := make([]string, len(cols))
	for i, c := range cols {
		docs[i] = routeProbe(s, c)
	}
	body, _ := json.Marshal(map[string]any{
		"query": query, "documents": docs, "top_n": len(docs),
	})
	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return routeFallback(info, cols, "rerank_error", err)
	}
	req.Header.Set("Content-Type", "application/json")
	started := time.Now()
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return routeFallback(info, cols, "rerank_error", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	info["latency_ms"] = time.Since(started).Milliseconds()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return routeFallback(info, cols, "rerank_error", fmt.Errorf("rerank HTTP %d: %s", resp.StatusCode, excerpt(string(raw), 200)))
	}
	var out struct {
		Results []struct {
			Index int     `json:"index"`
			Score float64 `json:"relevance_score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return routeFallback(info, cols, "rerank_error", err)
	}
	if len(out.Results) != len(cols) {
		return routeFallback(info, cols, "rerank_error", fmt.Errorf("rerank returned %d scores for %d collections", len(out.Results), len(cols)))
	}
	cands := make([]rerankCandidate, 0, len(cols))
	for _, r := range out.Results {
		if r.Index < 0 || r.Index >= len(cols) {
			return routeFallback(info, cols, "rerank_error", fmt.Errorf("rerank returned bad index %d", r.Index))
		}
		cands = append(cands, rerankCandidate{Collection: cols[r.Index], Score: r.Score})
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].Score > cands[j].Score })
	info["candidates"] = cands
	top := cands[0]
	second := cands[1]
	margin := top.Score - second.Score
	info["top"] = top.Collection
	info["margin"] = margin
	info["threshold"] = effectiveRAGRerankMargin(s)
	if margin >= effectiveRAGRerankMargin(s) {
		info["picked"] = top.Collection
		info["used_collections"] = []string{top.Collection}
		info["reason"] = "top1_margin"
		return []string{top.Collection}, info
	}
	// Ambiguous: keep the old behaviour and search all recall collections.
	info["picked"] = ""
	info["used_collections"] = cols
	info["reason"] = "low_margin"
	return cols, info
}

func routeFallback(info map[string]any, cols []string, reason string, err error) ([]string, map[string]any) {
	info["used_collections"] = cols
	info["reason"] = reason
	info["fallback"] = true
	if err != nil {
		info["error"] = err.Error()
	}
	return cols, info
}

const ragRewritePrompt = `你是 TavernLab 的检索查询改写器。根据最近对话，把用户当前消息改写成一句不依赖上下文的中文检索查询。

规则：
1. 如果当前消息省略、指代或承接上一轮（例如“swap也是个问题”“你觉得怎么样”“你还记得吗”），用最近对话补全主语和关键名词。
2. 如果当前消息本身完整独立，保留原意和关键词，只做最小整理。
3. 保留所有专有名词、型号、书名、技术词；不要回答问题，不要解释，不要输出标签或关键词列表。
4. 只输出改写后的这一句查询本身，不要使用 Markdown、引号或前缀，控制在 60~120 字以内。`

// ragContextCues are the anaphoric / continuation markers that make a short
// follow-up depend on the previous turn. Messages without any of these (e.g.
// "奥修怎么看待静心和观察者", "手机被杀后台通知就收不到了") are treated as
// self-contained and skip the extra LLM call entirely.
var ragContextCues = []string{
	"这个", "那个", "这些", "那些", "这件事", "那件事", "它", "它们",
	"上述", "上面", "前面", "刚才", "刚刚", "上次", "之前", "继续", "接着",
	"还有", "另外", "然后", "所以", "但是", "不过", "也是", "也", "呢",
	"还记得", "记得", "你说的", "怎么办", "你觉得", "你认为",
	"换一个", "详细", "举例", "展开", "再说", "同样",
}

// ragNeedsContextualization reports whether a message likely needs the
// previous turns to be understood. Long standalone messages skip the rewriter
// to avoid wasting an LLM round trip (5-15s with reasoning models) and to
// prevent the model from contaminating a topic switch with old context.
func ragNeedsContextualization(current string) bool {
	t := strings.TrimSpace(current)
	if t == "" {
		return false
	}
	// Long messages are almost always self-contained; still rewrite if they
	// explicitly point back at previous context.
	long := utf8.RuneCountInString(t) >= 60
	for _, cue := range ragContextCues {
		if strings.Contains(t, cue) {
			// "也" alone matches too broadly; only treat it as a cue when the
			// marker is strong or the message is too short to stand alone.
			if cue == "也" && utf8.RuneCountInString(t) > 12 {
				continue
			}
			return true
		}
	}
	if long {
		return false
	}
	// Very short fragments (<= 6 runes) are usually responses like "展开说说"
	// or "为什么" even without an explicit marker.
	return utf8.RuneCountInString(t) <= 6
}

// rewriteRecallQuery asks the distill/auto-agent model for one standalone
// retrieval query. It is only called when there is previous conversation to
// anchor the current message. Empty query return means "fall back to raw".
func rewriteRecallQuery(ctx context.Context, s settings.Settings, chat []engine.Message) (string, map[string]any) {
	info := map[string]any{
		"enabled": true,
		"model":   ragQueryModel(s),
	}
	current, contextText := ragRewriteInputs(chat)
	if current == "" {
		info["reason"] = "empty_query"
		return "", info
	}
	if contextText == "" {
		info["reason"] = "no_context"
		return "", info
	}
	if !ragNeedsContextualization(current) {
		info["reason"] = "self_contained"
		return "", info
	}
	if strings.TrimSpace(s.Upstream) == "" {
		info["reason"] = "no_upstream"
		info["fallback"] = true
		return "", info
	}
	userContent := "最近对话（按时间顺序）：\n" + contextText + "\n\n当前用户消息：" + current + "\n\n只输出改写后的检索查询："
	// auto-agent is a reasoning model: it can spend a few hundred tokens on
	// reasoning before the answer. 1024 leaves room for that (512 truncated
	// ~2/3 of live calls to empty content); 30s covers its slower tail.
	body, _ := json.Marshal(map[string]any{
		"model":       ragQueryModel(s),
		"stream":      false,
		"max_tokens":  1024,
		"temperature": 0,
		"messages": []map[string]any{
			{"role": "system", "content": ragRewritePrompt},
			{"role": "user", "content": userContent},
		},
	})
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, strings.TrimRight(s.Upstream, "/")+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		info["reason"] = "request_error"
		info["fallback"] = true
		info["error"] = err.Error()
		return "", info
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	started := time.Now()
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		info["latency_ms"] = time.Since(started).Milliseconds()
		info["reason"] = "upstream_error"
		info["fallback"] = true
		info["error"] = err.Error()
		return "", info
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	info["latency_ms"] = time.Since(started).Milliseconds()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		info["reason"] = "upstream_error"
		info["fallback"] = true
		info["error"] = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, excerpt(string(raw), 200))
		return "", info
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		info["reason"] = "decode_error"
		info["fallback"] = true
		info["error"] = err.Error()
		return "", info
	}
	if out.Error != nil {
		info["reason"] = "upstream_error"
		info["fallback"] = true
		info["error"] = out.Error.Message
		return "", info
	}
	if len(out.Choices) == 0 {
		info["reason"] = "empty_response"
		info["fallback"] = true
		return "", info
	}
	rewritten := cleanRewrittenQuery(out.Choices[0].Message.Content)
	if rewritten == "" {
		info["reason"] = "empty_rewrite"
		info["fallback"] = true
		return "", info
	}
	info["applied"] = true
	info["query"] = rewritten
	info["reason"] = "rewritten"
	return rewritten, info
}

// ragRewriteInputs extracts the latest user message and a bounded slice of
// trailing conversation (last few turns, assistant output clipped) so the
// rewriter sees enough context without sending the whole history.
func ragRewriteInputs(chat []engine.Message) (current, contextText string) {
	last := -1
	for i := len(chat) - 1; i >= 0; i-- {
		if chat[i].Role == "user" && strings.TrimSpace(chat[i].Content) != "" {
			last = i
			current = strings.TrimSpace(chat[i].Content)
			break
		}
	}
	if last <= 0 {
		return current, ""
	}
	var lines []string
	for i := last - 1; i >= 0 && len(lines) < 4; i-- {
		c := strings.TrimSpace(chat[i].Content)
		if c == "" {
			continue
		}
		switch chat[i].Role {
		case "user":
			c = "用户：" + capRunes(c, 300)
		case "assistant":
			c = "助手：" + capRunes(c, 400)
		default:
			continue
		}
		lines = append(lines, c)
	}
	// reverse back to chronological order
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return current, strings.Join(lines, "\n")
}

func cleanRewrittenQuery(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		ln = strings.NewReplacer("**", "", "__", "", "##", "").Replace(ln)
		ln = strings.TrimSpace(ln)
		for _, prefix := range []string{"改写后的查询：", "改写后的检索查询：", "检索查询：", "查询：", "Query:", "query:", "- ", "* "} {
			if strings.HasPrefix(ln, prefix) {
				ln = strings.TrimSpace(strings.TrimPrefix(ln, prefix))
			}
		}
		ln = strings.Trim(ln, "\"'“”‘’`")
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		// The prompt asks for one query; if a reasoning model still appends a
		// second explanatory sentence, keep only the first one.
		if i := strings.IndexAny(ln, "。！？!?"); i > 0 && i < len(ln)-1 {
			if first := strings.TrimSpace(ln[:i]); utf8.RuneCountInString(first) >= 12 {
				ln = first
			}
		}
		if utf8.RuneCountInString(ln) > 240 {
			ln = capRunes(ln, 240)
		}
		return ln
	}
	return ""
}
