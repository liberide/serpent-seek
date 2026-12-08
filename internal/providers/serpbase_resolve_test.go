package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSerpBaseResolvesGoogleLinks(t *testing.T) {
	const (
		gotoA = "https://www.google.com/goto?url=CAESiwEBxCJF19ebeHqdTTteFvpR1tOSVCE7W1kyoUCGxyrOfRTg2rlfoSJJgFjpzo-FbpbYqwZno44lDkP6Q56sZZLqR8sRHlG2v3I4fsN1LGmsdKw1tjZ3CKukibfoekLWdznqqAvYA4fvMShmxN76nplBkM5mnc9LlyfeeN40-wIihNuYQsJ0ndBa_7yV"
		urlC  = "https://www.google.com/url?q=https%3A%2F%2Freal.example%2Fc"
	)
	var (
		resolveCalls int
		gotLinks     []string
		gotKey       string
		mu           sync.Mutex
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/google/search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":0,"organic":[` +
			`{"link":"` + gotoA + `","url":"` + gotoA + `","source_url":"` + gotoA + `","title":"A","snippet":"S"},` +
			`{"link":"https://direct.example/b","source_url":"` + gotoA + `","title":"B","snippet":"S"},` +
			`{"link":"` + urlC + `","title":"C","snippet":"S"},` +
			`{"link":"` + gotoA + `","title":"A again","snippet":"S"}]}`))
	})
	mux.HandleFunc("/google/resolve", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Links []string `json:"links"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode resolve body: %v", err)
		}
		mu.Lock()
		resolveCalls++
		gotKey = r.Header.Get("X-API-Key")
		gotLinks = append(gotLinks, body.Links...)
		mu.Unlock()
		targets := map[string]string{gotoA: "https://real.example/a", urlC: "https://real.example/c"}
		items := make([]map[string]any, 0, len(body.Links))
		for _, link := range body.Links {
			items = append(items, map[string]any{"link": link, "url": targets[link], "reason": "resolved"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"resolved_links": items})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	p := serpbaseProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: "x", Count: 5}, Credentials{"api_key": "k"},
		Params{"base_url": server.URL, "resolve_google_links": "true"})
	if !res.OK || len(res.Rows) != 4 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if resolveCalls != 2 {
		t.Fatalf("expected two parallel resolve calls, got %d", resolveCalls)
	}
	if gotKey != "k" {
		t.Fatalf("resolve must carry the api key, got %q", gotKey)
	}
	wantLinks := []string{gotoA, urlC}
	if len(gotLinks) != len(wantLinks) {
		t.Fatalf("only unique Google wrappers must be sent, got %#v", gotLinks)
	}
	for _, want := range wantLinks {
		found := false
		for _, got := range gotLinks {
			found = found || got == want
		}
		if !found {
			t.Errorf("wrapper %q was not sent; got %#v", want, gotLinks)
		}
	}
	if res.Rows[0].Link != "https://real.example/a" || res.Rows[2].Link != "https://real.example/c" {
		t.Fatalf("wrapper links were not resolved: %+v", res.Rows)
	}
	if res.Rows[1].Link != "https://direct.example/b" {
		t.Fatalf("direct link must stay untouched: %+v", res.Rows[1])
	}
	if res.Rows[3].Link != "https://real.example/a" {
		t.Fatalf("duplicate wrapper must be resolved too: %+v", res.Rows[3])
	}
}

func TestSerpBaseResolvesGoogleLinksInParallel(t *testing.T) {
	const linkCount = 12
	links := make([]string, linkCount)
	targets := make(map[string]string, linkCount)
	organic := make([]map[string]any, linkCount)
	for i := 0; i < linkCount; i++ {
		link := fmt.Sprintf("https://www.google.com/goto?url=opaque-%02d", i)
		links[i] = link
		targets[link] = fmt.Sprintf("https://real.example/%02d", i)
		organic[i] = map[string]any{"link": link, "title": fmt.Sprintf("Result %02d", i)}
	}

	var resolveCalls atomic.Int32
	arrived := make(chan struct{}, serpbaseResolveMaxParallel)
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/google/search", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 0, "organic": organic})
	})
	mux.HandleFunc("/google/resolve", func(w http.ResponseWriter, r *http.Request) {
		resolveCalls.Add(1)
		arrived <- struct{}{}
		<-release
		var body struct {
			Links []string `json:"links"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		items := make([]map[string]any, 0, len(body.Links))
		for _, link := range body.Links {
			items = append(items, map[string]any{"link": link, "url": targets[link], "reason": "resolved"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 0, "resolved_links": items})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	p := serpbaseProvider{http: testClient()}
	done := make(chan Result, 1)
	go func() {
		done <- p.Search(context.Background(), Query{Text: "x", Count: linkCount}, Credentials{"api_key": "k"},
			Params{"base_url": server.URL, "resolve_google_links": "true"})
	}()

	// Two handlers waiting at the barrier prove that batches really overlap.
	for i := 0; i < 2; i++ {
		select {
		case <-arrived:
		case <-time.After(2 * time.Second):
			close(release)
			<-done
			t.Fatal("resolver batches did not run in parallel")
		}
	}
	close(release)
	res := <-done

	if !res.OK || len(res.Rows) != linkCount {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := resolveCalls.Load(); got != serpbaseResolveMaxParallel {
		t.Fatalf("expected %d balanced parallel calls, got %d", serpbaseResolveMaxParallel, got)
	}
	for i, row := range res.Rows {
		if want := targets[links[i]]; row.Link != want {
			t.Errorf("row %d link = %q, want %q", i, row.Link, want)
		}
	}
}

func TestSerpBaseResolveGoogleLinksDisabled(t *testing.T) {
	const wrapper = "https://www.google.com/goto?url=https%3A%2F%2Freal.example%2Fa"
	resolveCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/google/search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":0,"organic":[{"link":"` + wrapper + `","title":"A"}]}`))
	})
	mux.HandleFunc("/google/resolve", func(w http.ResponseWriter, r *http.Request) {
		resolveCalls++
		_, _ = w.Write([]byte(`{"resolved_links":[]}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	p := serpbaseProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: "x", Count: 1}, Credentials{"api_key": "k"},
		Params{"base_url": server.URL, "resolve_google_links": "false"})
	if !res.OK || len(res.Rows) != 1 || res.Rows[0].Link != wrapper {
		t.Fatalf("unexpected result: %+v", res)
	}
	if resolveCalls != 0 {
		t.Fatalf("resolver must be skipped when disabled, got %d calls", resolveCalls)
	}
}

func TestSerpBaseResolveGoogleLinksMaxUnresolved(t *testing.T) {
	const (
		resolvedWrapper = "https://www.google.com/goto?url=resolved"
		failedGoto      = "https://www.google.com/goto?url=failed-goto"
		failedURL       = "https://www.google.com/url?q=failed-url"
		directLink      = "https://direct.example/keep"
		resolvedLink    = "https://real.example/resolved"
	)
	organic := []map[string]any{
		{"link": resolvedWrapper, "title": "Resolved"},
		{"link": failedGoto, "title": "Drop goto"},
		{"link": directLink, "title": "Direct"},
		{"link": failedURL, "title": "Drop url"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/google/search", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 0, "organic": organic})
	})
	mux.HandleFunc("/google/resolve", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Links []string `json:"links"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		items := make([]map[string]any, 0, len(body.Links))
		for _, link := range body.Links {
			if link == resolvedWrapper {
				items = append(items, map[string]any{"link": link, "url": resolvedLink, "reason": "resolved"})
			} else {
				items = append(items, map[string]any{"link": link, "reason": "challenge"})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 0, "resolved_links": items})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	tests := []struct {
		name    string
		value   string
		wantOK  bool
		wantRow int
	}{
		{name: "default zero", value: "", wantOK: false},
		{name: "below limit", value: "1", wantOK: false},
		{name: "at limit drops wrappers", value: "2", wantOK: true, wantRow: 2},
		{name: "negative means zero", value: "-3", wantOK: false},
		{name: "invalid means zero", value: "junk", wantOK: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := serpbaseProvider{http: testClient()}
			res := p.Search(context.Background(), Query{Text: "x", Count: 4}, Credentials{"api_key": "k"},
				Params{"base_url": server.URL, "resolve_google_links_max_unresolved": tc.value})
			if res.OK != tc.wantOK {
				t.Fatalf("OK = %v, want %v; result: %+v", res.OK, tc.wantOK, res)
			}
			if !tc.wantOK {
				if len(res.Rows) != 0 || res.Error == "" {
					t.Fatalf("failed resolution must return an explicit error without rows: %+v", res)
				}
				return
			}
			if len(res.Rows) != tc.wantRow {
				t.Fatalf("rows = %d, want %d: %+v", len(res.Rows), tc.wantRow, res.Rows)
			}
			if res.Rows[0].Link != resolvedLink || res.Rows[1].Link != directLink {
				t.Fatalf("only resolved and direct rows must remain: %+v", res.Rows)
			}
		})
	}
}

func TestSerpBaseResolveMaxUnresolved(t *testing.T) {
	tests := []struct {
		value string
		want  int
	}{
		{value: "", want: 0},
		{value: "0", want: 0},
		{value: "2", want: 2},
		{value: "-1", want: 0},
		{value: "junk", want: 0},
		{value: "999", want: serpbaseResolveMaxLinks},
	}
	for _, tc := range tests {
		if got := serpbaseResolveMaxUnresolved(Params{"resolve_google_links_max_unresolved": tc.value}); got != tc.want {
			t.Errorf("limit %q = %d, want %d", tc.value, got, tc.want)
		}
	}
}

func TestSerpBaseResolveGoogleLinksFailureIsExplicit(t *testing.T) {
	const wrapper = "https://www.google.com/goto?url=https%3A%2F%2Freal.example%2Fa"
	tests := []struct {
		name             string
		handler          http.HandlerFunc
		wantRetryAfterMS int
	}{
		{
			name: "http error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
		},
		{
			name: "invalid json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("<html>nope</html>"))
			},
		},
		{
			name: "unresolved reason",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resolved_links": []map[string]any{
						{"link": wrapper, "url": "https://real.example/a", "reason": "challenge"},
					},
				})
			},
		},
		{
			name: "paced over budget",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resolved_links": []map[string]any{
						{"link": wrapper, "reason": "paced_over_budget"},
					},
				})
			},
			wantRetryAfterMS: serpbasePacedRetryAfterMS,
		},
		{
			name: "missing url",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resolved_links": []map[string]any{
						{"link": wrapper, "reason": "timeout"},
					},
				})
			},
		},
		{
			name: "unsafe url scheme",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resolved_links": []map[string]any{
						{"link": wrapper, "url": "javascript:alert(1)", "reason": "resolved"},
					},
				})
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolveCalls := 0
			mux := http.NewServeMux()
			mux.HandleFunc("/google/search", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"status":0,"organic":[{"link":"` + wrapper + `","title":"A"}]}`))
			})
			mux.HandleFunc("/google/resolve", func(w http.ResponseWriter, r *http.Request) {
				resolveCalls++
				tc.handler(w, r)
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			p := serpbaseProvider{http: testClient()}
			res := p.Search(context.Background(), Query{Text: "x", Count: 1}, Credentials{"api_key": "k"},
				Params{"base_url": server.URL})
			if res.OK || len(res.Rows) != 0 || res.Error == "" {
				t.Fatalf("resolution failure must be explicit and return no wrapped rows: %+v", res)
			}
			if res.RetryAfterMS != tc.wantRetryAfterMS {
				t.Fatalf("RetryAfterMS = %d, want %d; result: %+v", res.RetryAfterMS, tc.wantRetryAfterMS, res)
			}
			if resolveCalls != 1 {
				t.Fatalf("expected one resolve attempt, got %d", resolveCalls)
			}
		})
	}
}

func TestSerpBaseResolvesURLFieldWhenLinkMissing(t *testing.T) {
	const wrapper = "https://www.google.com/url?q=https%3A%2F%2Freal.example%2Ffallback"
	var gotLinks []string
	mux := http.NewServeMux()
	mux.HandleFunc("/google/search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":0,"organic":[{"url":"` + wrapper + `","title":"A"}]}`))
	})
	mux.HandleFunc("/google/resolve", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Links []string `json:"links"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotLinks = body.Links
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resolved_links": []map[string]any{
				{"link": wrapper, "url": "https://real.example/fallback", "reason": "resolved"},
			},
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	p := serpbaseProvider{http: testClient()}
	res := p.Search(context.Background(), Query{Text: "x", Count: 1}, Credentials{"api_key": "k"},
		Params{"base_url": server.URL})
	if !res.OK || len(res.Rows) != 1 || res.Rows[0].Link != "https://real.example/fallback" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(gotLinks) != 1 || gotLinks[0] != wrapper {
		t.Fatalf("url field must be resolved when link is absent, got %#v", gotLinks)
	}
}

func TestGoogleWrapperLinks(t *testing.T) {
	tests := []struct {
		link string
		want bool
	}{
		{"https://www.google.com/goto?url=https%3A%2F%2Fwww.example.com%2F", true},
		{"https://www.google.com/goto?url=CAESiwEBxCJF19ebeHqdTTteFvpR1tOSVCE7W1kyoUCGxyrOfRTg2rlfoSJJgFjpzo-FbpbYqwZno44lDkP6Q56sZZLqR8sRHlG2v3I4fsN1LGmsdKw1tjZ3CKukibfoekLWdznqqAvYA4fvMShmxN76nplBkM5mnc9LlyfeeN40-wIihNuYQsJ0ndBa_7yV", true},
		{"https://google.com/url?q=https%3A%2F%2Fexample.com", true},
		{"https://www.google.co.uk/url?q=x", true},
		{"https://www.google.com.au/url?q=x", true},
		{"https://www.google.de/url?q=x", true},
		{"https://google.co/url?q=x", true},
		{"https://www.google.cat/url?q=x", true},
		{"https://www.google.com/url/", true},
		{"HTTPS://WWW.GOOGLE.COM/GOTO?url=x", true},
		{"https://www.google.com/search?q=x", false},
		{"https://www.google.evil.example/goto?url=x", false},
		{"https://google.evil.com/url?q=x", false},
		{"https://example.com/url?q=x", false},
		{"ftp://www.google.com/url?q=x", false},
		{"https://www.google.com/", false},
		{"not a url", false},
	}
	for _, tc := range tests {
		if got := isGoogleResultWrapper(tc.link); got != tc.want {
			t.Errorf("isGoogleResultWrapper(%q) = %v, want %v", tc.link, got, tc.want)
		}
	}
}
