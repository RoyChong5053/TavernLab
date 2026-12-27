package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/RoyChong5053/TavernLab/internal/engine"
	"github.com/RoyChong5053/TavernLab/internal/settings"
)

func TestRouteRecallCollectionsPicksTopByMargin(t *testing.T) {
	var gotDocs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/rerank" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var body struct {
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Query != "swap也是个问题" {
			t.Errorf("query = %q", body.Query)
		}
		gotDocs = body.Documents
		// Results out of order on purpose: mapping is by index.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"index": 1, "relevance_score": -1.9},
				{"index": 0, "relevance_score": -0.5},
			},
		})
	}))
	defer srv.Close()
	s := settings.Settings{RAGRerankURL: srv.URL, RAGRerankMargin: 0.15, RAGRouteProbes: map[string]string{"leer-chat": "custom memory probe"}}
	picked, info := routeRecallCollections(context.Background(), s, []string{"leer-chat", "osho-book"}, "swap也是个问题")
	if len(picked) != 1 || picked[0] != "leer-chat" {
		t.Fatalf("picked = %v, want [leer-chat]", picked)
	}
	if info["reason"] != "top1_margin" {
		t.Fatalf("reason = %v", info["reason"])
	}
	if len(gotDocs) != 2 || gotDocs[0] != "custom memory probe" || gotDocs[1] != defaultRouteProbe("osho-book") {
		t.Fatalf("probe docs = %#v", gotDocs)
	}
	cands, ok := info["candidates"].([]rerankCandidate)
	if !ok || len(cands) != 2 || cands[0].Collection != "leer-chat" {
		t.Fatalf("candidates = %#v", info["candidates"])
	}
}

func TestRouteRecallCollectionsLowMarginFallsBackToAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"index": 0, "relevance_score": -1.26},
				{"index": 1, "relevance_score": -1.38},
			},
		})
	}))
	defer srv.Close()
	s := settings.Settings{RAGRerankURL: srv.URL, RAGRerankMargin: 0.15}
	picked, info := routeRecallCollections(context.Background(), s, []string{"leer-chat", "osho-book"}, "你还记得吗")
	if len(picked) != 2 {
		t.Fatalf("picked = %v, want all collections", picked)
	}
	if info["reason"] != "low_margin" || info["picked"] != "" {
		t.Fatalf("info = %#v", info)
	}
}

func TestRouteRecallCollectionsErrorFallsBackToAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", 503)
	}))
	defer srv.Close()
	s := settings.Settings{RAGRerankURL: srv.URL, RAGRerankMargin: 0.15}
	picked, info := routeRecallCollections(context.Background(), s, []string{"a", "b"}, "q")
	if len(picked) != 2 || info["reason"] != "rerank_error" || info["fallback"] != true {
		t.Fatalf("picked=%v info=%#v", picked, info)
	}
	if info["error"] == nil || !strings.Contains(info["error"].(string), "503") {
		t.Fatalf("error = %v", info["error"])
	}
}

func TestRouteRecallCollectionsFallsBackToExpressionRerankURL(t *testing.T) {
	s := settings.Settings{RerankURL: "http://127.0.0.1:11437"}
	if got := ragRerankURL(s); got != "http://127.0.0.1:11437" {
		t.Fatalf("ragRerankURL = %q", got)
	}
	s.RAGRerankURL = "http://127.0.0.1:11537"
	if got := ragRerankURL(s); got != "http://127.0.0.1:11537" {
		t.Fatalf("ragRerankURL = %q", got)
	}
}

func TestRouteRecallCollectionsSingleIsNoop(t *testing.T) {
	s := settings.Settings{RAGRerankURL: "http://127.0.0.1:1", RAGRerankMargin: 0.15}
	picked, info := routeRecallCollections(context.Background(), s, []string{"only"}, "q")
	if len(picked) != 1 || picked[0] != "only" || info["reason"] != "single_collection" {
		t.Fatalf("picked=%v info=%#v", picked, info)
	}
}

func TestRewriteRecallQueryUsesContextAndCleansOutput(t *testing.T) {
	var gotModel, gotUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("unexpected request path=%s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var body struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		if len(body.Messages) > 1 {
			gotUser = body.Messages[len(body.Messages)-1].Content
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{"role": "assistant", "content": "```\n检索查询：手机被杀后台通知收不到，用户补充 swap 也是个问题\n```"},
			}},
		})
	}))
	defer srv.Close()
	s := settings.Settings{Upstream: srv.URL, APIKey: "k", DistillModel: "auto-agent"}
	chat := []engine.Message{
		{Role: "user", Content: "手机被杀后台通知就收不到了，是不是ColorOS的锅"},
		{Role: "assistant", Content: "先看看电池优化白名单。"},
		{Role: "user", Content: "swap也是个问题"},
	}
	q, info := rewriteRecallQuery(context.Background(), s, chat)
	if q != "手机被杀后台通知收不到，用户补充 swap 也是个问题" {
		t.Fatalf("rewritten = %q", q)
	}
	if info["applied"] != true || info["model"] != "auto-agent" || gotModel != "auto-agent" {
		t.Fatalf("info=%#v model=%q", info, gotModel)
	}
	if !strings.Contains(gotUser, "手机被杀后台") || !strings.Contains(gotUser, "swap也是个问题") {
		t.Fatalf("user content = %q", gotUser)
	}
}

func TestRewriteRecallQuerySkipsWithoutContextAndFallsBackOnError(t *testing.T) {
	s := settings.Settings{Upstream: "http://127.0.0.1:1"}
	if q, info := rewriteRecallQuery(context.Background(), s, []engine.Message{{Role: "user", Content: "孤立一句"}}); q != "" || info["reason"] != "no_context" {
		t.Fatalf("no context: q=%q info=%#v", q, info)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", 502)
	}))
	defer srv.Close()
	s.Upstream = srv.URL
	chat := []engine.Message{{Role: "user", Content: "上一轮"}, {Role: "assistant", Content: "回复"}, {Role: "user", Content: "继续"}}
	q, info := rewriteRecallQuery(context.Background(), s, chat)
	if q != "" || info["applied"] == true || info["fallback"] != true || info["reason"] != "upstream_error" {
		t.Fatalf("error path: q=%q info=%#v", q, info)
	}
	if !strings.Contains(info["error"].(string), "502") {
		t.Fatalf("error = %v", info["error"])
	}
}

func TestRagNeedsContextualizationSkipsSelfContainedMessages(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"swap也是个问题", true},
		{"你觉得怎么样", true},
		{"你还记得吗", true},
		{"那奥修呢", true},
		{"展开说说", true},
		{"奥修怎么看待静心和观察者", false},
		{"手机被杀后台通知就收不到了，是不是ColorOS的锅", false},
		{"今天天气怎么样", false},
		{"帮我写一段 Go 的并发限流器代码，要求支持 context 取消和令牌桶算法", false},
	}
	for _, c := range cases {
		if got := ragNeedsContextualization(c.msg); got != c.want {
			t.Errorf("ragNeedsContextualization(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
}

func TestRewriteRecallQuerySkipsSelfContainedWithoutCallingUpstream(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		http.Error(w, "should not be called", 500)
	}))
	defer srv.Close()
	s := settings.Settings{Upstream: srv.URL}
	chat := []engine.Message{
		{Role: "user", Content: "上一轮聊了手机通知"},
		{Role: "assistant", Content: "嗯。"},
		{Role: "user", Content: "奥修怎么看待静心和观察者"},
	}
	q, info := rewriteRecallQuery(context.Background(), s, chat)
	if q != "" || called || info["reason"] != "self_contained" || info["fallback"] == true {
		t.Fatalf("q=%q called=%v info=%#v", q, called, info)
	}
}

func TestCleanRewrittenQueryStripsMarkdownAndKeepsOneSentence(t *testing.T) {
	in := "**检索查询：** ColorOS 后台被杀导致通知收不到，并且 swap 内存交换也有影响，请结合电池优化白名单排查。后面还有一句解释，不应该保留。"
	got := cleanRewrittenQuery(in)
	if strings.Contains(got, "**") || strings.Contains(got, "\n") {
		t.Fatalf("got = %q", got)
	}
	if !strings.HasPrefix(got, "ColorOS 后台被杀") {
		t.Fatalf("got = %q", got)
	}
	if strings.Contains(got, "后面还有") {
		t.Fatalf("kept trailing explanation: %q", got)
	}
}
