package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func webzParams(baseURL string, extra Params) Params {
	params := Params{"base_url": baseURL, "max_rps": "10000"}
	for key, value := range extra {
		params[key] = value
	}
	return params
}

func TestWebzSchemaSearchTypeSwitch(t *testing.T) {
	schema := webzProvider{}.Schema()
	var field *ParamField
	for i := range schema.Params {
		if schema.Params[i].Key == "search_type" {
			field = &schema.Params[i]
			break
		}
	}
	if field == nil || field.Type != ParamTypeSelect || field.Default != webzTypeNews {
		t.Fatalf("search_type must be a select defaulting to news: %+v", field)
	}
	want := map[string]bool{webzTypeNews: false, webzTypeBlogs: false, webzTypeForums: false, webzTypeReviews: false, webzTypeSemanticNews: false, webzTypeNewsAnswers: false}
	for _, option := range field.Options {
		if _, ok := want[option.Value]; ok {
			want[option.Value] = true
		}
	}
	for value, seen := range want {
		if !seen {
			t.Errorf("search_type option %q is missing", value)
		}
	}
	var sortField *ParamField
	for i := range schema.Params {
		if schema.Params[i].Key == "sort" {
			sortField = &schema.Params[i]
			break
		}
	}
	if sortField == nil || sortField.Type != ParamTypeSelect || sortField.Default != "crawled" {
		t.Fatalf("sort must be a select defaulting to crawled: %+v", sortField)
	}
}

func TestWebzNewsClassic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("news must use GET, got %s", r.Method)
		}
		if r.URL.Path != "/api/news" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("missing bearer auth: %q", r.Header.Get("Authorization"))
		}
		query := r.URL.Query()
		if query.Get("q") != "nvidia site:example.com language:english country:US" {
			t.Errorf("unexpected q %q", query.Get("q"))
		}
		if query.Get("size") != "5" || query.Get("sort") != "relevancy" || query.Get("order") != "desc" {
			t.Errorf("unexpected paging/sort: %v", query)
		}
		if query.Get("from") != "10" || query.Get("highlight") != "true" {
			t.Errorf("missing from/highlight: %v", query)
		}
		if query.Get("includeSyndicated") != "true" || query.Get("webz_reporter") != "true" {
			t.Errorf("missing flags: %v", query)
		}
		if query.Get("allowNewsHistory") != "" {
			t.Errorf("history must stay off: %v", query)
		}
		if ts, err := strconv.ParseInt(query.Get("ts"), 10, 64); err != nil || ts <= 0 {
			t.Errorf("ts must be a unix millisecond timestamp: %q", query.Get("ts"))
		}
		_, _ = w.Write([]byte(`{"posts":[
			{"url":"https://a","title":"A","summary":"short","highlightTitle":"A highlighted","highlightText":"match A","thread":{"url":"https://thread-a"}},
			{"thread":{"url":"https://b","title":"B thread"},"text":"full text","highlightText":""},
			{"title":"no link"},
			{"url":"https://c","title":"C","summary":"","text":"fallback text"}
		]}`))
	}))
	defer server.Close()

	p := webzProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: "nvidia", Count: 5}, Credentials{"api_key": "secret"},
		webzParams(server.URL, Params{
			"search_type": webzTypeNews, "window_days": "7", "sort": "relevancy", "order": "desc",
			"from": "10", "highlight": "true", "include_syndicated": "true", "webz_reporter": "true",
			"extra_query": "site:example.com", "language": "english", "country": "us",
		}))
	if !res.OK || res.Kind != KindOK || len(res.Rows) != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Rows[0].Link != "https://a" || res.Rows[0].Title != "A highlighted" || res.Rows[0].Snippet != "match A" {
		t.Fatalf("highlighted row mismatch: %+v", res.Rows[0])
	}
	if res.Rows[1].Link != "https://b" || res.Rows[1].Title != "B thread" || res.Rows[1].Snippet != "full text" {
		t.Fatalf("thread fallback mismatch: %+v", res.Rows[1])
	}
	if res.Rows[2].Link != "https://c" || res.Rows[2].Snippet != "fallback text" {
		t.Fatalf("text fallback mismatch: %+v", res.Rows[2])
	}
}

func TestWebzClassicTypeSwitch(t *testing.T) {
	for _, tc := range []struct {
		typ  string
		path string
	}{
		{webzTypeBlogs, "/api/blogs"},
		{webzTypeForums, "/api/forums"},
		{"unknown", "/api/news"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					t.Errorf("type %q: unexpected path %s", tc.typ, r.URL.Path)
				}
				_, _ = w.Write([]byte(`{"posts":[{"url":"https://a","title":"A","summary":"S"}]}`))
			}))
			defer server.Close()
			p := webzProvider{http: testClient()}
			res := p.Search(context.Background(), Query{Text: "x", Count: 1}, Credentials{"api_key": "k"},
				webzParams(server.URL, Params{"search_type": tc.typ}))
			if !res.OK || len(res.Rows) != 1 {
				t.Fatalf("unexpected result: %+v", res)
			}
		})
	}
}

func TestWebzReviews(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/reviewFilter" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		query := r.URL.Query()
		if query.Get("q") != `"acme blender" rating:>=4 language:english item.country:US` {
			t.Errorf("unexpected q %q", query.Get("q"))
		}
		if query.Get("accuracy_confidence") != "high" {
			t.Errorf("high confidence must be sent: %v", query)
		}
		_, _ = w.Write([]byte(`{"reviews":[
			{"url":"https://review/1","title":"Great value","text":"works well","item":{"title":"Blender","url":"https://item"}},
			{"item":{"title":"Only item","url":"https://item/2"},"highlightText":"item highlight"}
		],"totalResults":2,"requestsLeft":99}`))
	}))
	defer server.Close()

	p := webzProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: `"acme blender"`, Count: 2}, Credentials{"api_key": "k"},
		webzParams(server.URL, Params{
			"search_type": webzTypeReviews, "extra_query": "rating:>=4",
			"language": "english", "country": "us", "accuracy_confidence": "high",
		}))
	if !res.OK || len(res.Rows) != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Rows[0].Link != "https://review/1" || res.Rows[0].Title != "Great value" || res.Rows[0].Snippet != "works well" {
		t.Fatalf("review row mismatch: %+v", res.Rows[0])
	}
	if res.Rows[1].Link != "https://item/2" || res.Rows[1].Title != "Only item" || res.Rows[1].Snippet != "item highlight" {
		t.Fatalf("review fallback mismatch: %+v", res.Rows[1])
	}
}

func TestWebzSemanticNews(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/news/context" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("missing bearer auth")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["query"] != "renewable energy" || body["k"] != float64(10) || body["score_gte"] != float64(6) || body["score_lte"] != float64(9) {
			t.Errorf("unexpected semantic body: %+v", body)
		}
		if body["allow_multiple_chunks_per_article"] != true {
			t.Errorf("missing chunk flag: %+v", body)
		}
		filters, _ := body["filters"].(map[string]any)
		if filters["published_from"] != "2026-01-01" || filters["published_to"] != "2026-12-31" {
			t.Errorf("unexpected date filters: %+v", filters)
		}
		if filters["sentiment"] == nil {
			t.Errorf("semantic_filters must be merged: %+v", filters)
		}
		if langs, _ := filters["language"].([]any); len(langs) != 1 || langs[0] != "english" {
			t.Errorf("unexpected language filter: %+v", filters["language"])
		}
		if countries, _ := filters["country"].([]any); len(countries) != 2 || countries[0] != "US" || countries[1] != "GB" {
			t.Errorf("unexpected country filter: %+v", filters["country"])
		}
		_, _ = w.Write([]byte(`{"results":[
			{"score":7.1,"article":{"url":"https://news/a","title":"A","summary":"summary A"},"chunk":{"text":"chunk A"}},
			{"score":5.0,"article":{"title":"no url"},"chunk":{"text":"ignored"}}
		],"total_results":2,"requests_left":98}`))
	}))
	defer server.Close()

	p := webzProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: "renewable energy", Count: 10}, Credentials{"api_key": "k"},
		webzParams(server.URL, Params{
			"search_type": webzTypeSemanticNews, "score_gte": "6", "score_lte": "9",
			"chunks_per_article": "true", "language": "english", "country": "us,gb",
			"published_from": "2026-01-01", "published_to": "2026-12-31",
			"semantic_filters": `{"sentiment":["negative"]}`,
		}))
	if !res.OK || res.Kind != KindOK || len(res.Rows) != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Rows[0].Link != "https://news/a" || res.Rows[0].Title != "A" || res.Rows[0].Snippet != "chunk A" {
		t.Fatalf("semantic row mismatch: %+v", res.Rows[0])
	}
}

func TestWebzSemanticSingleObject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"score":8.2,"article":{"url":"https://news/one","title":"One","published_at":"2026-08-27T07:07:00Z"},"chunk":{"text":"chunk one"}}`))
	}))
	defer server.Close()

	p := webzProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: "x", Count: 1}, Credentials{"api_key": "k"},
		webzParams(server.URL, Params{"search_type": webzTypeSemanticNews}))
	if !res.OK || len(res.Rows) != 1 || res.Rows[0].Link != "https://news/one" || res.Rows[0].Snippet != "chunk one" {
		t.Fatalf("single-object response mismatch: %+v", res)
	}
}

func TestWebzNewsAnswers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/news/answers" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["query"] != "why nvidia?" || body["detailed"] != true {
			t.Errorf("unexpected answers body: %+v", body)
		}
		if _, ok := body["k"]; ok {
			t.Errorf("answers API does not accept k: %+v", body)
		}
		_, _ = w.Write([]byte(`{
			"answer":{"text":"Regulators are looking [1].","citations":[{"id":"c1"}]},
			"results":[{"score":8.7,"article":{"url":"https://news/c","title":"Citation"},"chunk":{"text":"supporting text"}}],
			"credits_used":8,"requests_left":992
		}`))
	}))
	defer server.Close()

	p := webzProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: "why nvidia?", Count: 5}, Credentials{"api_key": "k"},
		webzParams(server.URL, Params{"search_type": webzTypeNewsAnswers, "detailed_answer": "true"}))
	if !res.OK || res.Answer != "Regulators are looking [1]." || len(res.Rows) != 1 {
		t.Fatalf("unexpected answers result: %+v", res)
	}
	if res.Rows[0].Link != "https://news/c" || res.Rows[0].Snippet != "supporting text" {
		t.Fatalf("answers row mismatch: %+v", res.Rows[0])
	}
}

func TestWebzEmptyAndErrors(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"posts":[]}`))
		}))
		defer server.Close()
		p := webzProvider{http: testClient()}
		res := p.Search(context.Background(), Query{Text: "x"}, Credentials{"api_key": "k"},
			webzParams(server.URL, Params{"search_type": webzTypeNews}))
		if !res.OK || res.Kind != KindEmpty || len(res.Rows) != 0 {
			t.Fatalf("expected clean empty: %+v", res)
		}
	})

	t.Run("rate limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"detail":"rate limit exceeded"}`))
		}))
		defer server.Close()
		p := webzProvider{http: testClient()}
		res := p.Search(context.Background(), Query{Text: "x"}, Credentials{"api_key": "k"},
			webzParams(server.URL, Params{"search_type": webzTypeNews}))
		if res.OK || res.Permanent || res.RetryAfterMS != 7000 {
			t.Fatalf("429 must be retryable with Retry-After: %+v", res)
		}
		if !strings.Contains(res.Error, "rate limit exceeded") {
			t.Fatalf("detail must be surfaced: %q", res.Error)
		}
	})

	t.Run("unauthorized", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"Unknown API token"}`))
		}))
		defer server.Close()
		p := webzProvider{http: testClient()}
		res := p.Search(context.Background(), Query{Text: "x"}, Credentials{"api_key": "bad"},
			webzParams(server.URL, Params{"search_type": webzTypeNews}))
		if res.OK || !res.Permanent || res.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("401 must be permanent: %+v", res)
		}
	})

	t.Run("invalid semantic filters", func(t *testing.T) {
		p := webzProvider{http: testClient()}
		res := p.Search(context.Background(), Query{Text: "x"}, Credentials{"api_key": "k"},
			Params{"search_type": webzTypeSemanticNews, "semantic_filters": `{"broken"`})
		if res.OK || !res.Permanent || !strings.Contains(res.Error, "semantic_filters") {
			t.Fatalf("invalid filters must fail permanently: %+v", res)
		}
	})
}
