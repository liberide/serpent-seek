package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// serpbaseProvider queries serpbase.dev via POST /google/search.
// Code table (v11): permanent statuses 1000,1001,1004,1020; temporary 1029,1500,
// 1502,1503,1504 and any unknown nonzero status; permanent HTTP 401/403.
type serpbaseProvider struct {
	http *HTTPClient
}

// Code returns the provider identifier.
func (p serpbaseProvider) Code() string { return "serpbase" }

// Schema describes the provider configuration UI.
func (p serpbaseProvider) Schema() ProviderSchema {
	return ProviderSchema{
		Code:           "serpbase",
		Name:           "SerpBase",
		DefaultBaseURL: "https://api.serpbase.dev",
		Credentials:    []CredentialField{{Key: "api_key"}},
		Params: []ParamField{
			{Key: "hl", Label: "Interface language", Type: ParamTypeText, Default: "en"},
			{Key: "gl", Label: "Country code", Type: ParamTypeText, Default: "us"},
			boolParam("resolve_google_links", "Resolve Google links", true,
				"Unwrap google.com/goto and /url result links via SerpBase /google/resolve (free, up to 50 links per search)."),
			numberParam("resolve_google_links_max_unresolved", "Allowed unresolved Google links", "0",
				"Drop up to this many unresolved Google links and return the remaining results. 0 = fail on any unresolved link."),
			{Key: "fatal_codes", Label: "Fatal status codes", Type: ParamTypeText, Default: "1000,1001,1004,1020"},
			{Key: "fatal_http", Label: "Fatal HTTP codes", Type: ParamTypeText, Default: "401,403"},
			{Key: "retry_http_codes", Label: "Retry HTTP codes", Type: ParamTypeText, Default: "429,500,502,503,504"},
		},
	}
}

func (p serpbaseProvider) Search(ctx context.Context, q Query, c Credentials, params Params) Result {
	base := strings.TrimRight(defaultStr(params["base_url"], "https://api.serpbase.dev"), "/")
	key := c["api_key"]

	gl := defaultStr(params["gl"], defaultStr(q.Country, "us"))
	hl := defaultStr(params["hl"], defaultStr(q.Lang, "en"))

	fatalCodes := parseIntCSV(params["fatal_codes"], []int{1000, 1001, 1004, 1020})
	fatalHTTP := parseIntCSV(params["fatal_http"], []int{401, 403})
	retryHTTP := parseIntCSV(params["retry_http_codes"], []int{429, 500, 502, 503, 504})

	retryable := func(status *int, httpCode int) bool {
		if status == nil {
			return !containsInt(fatalHTTP, httpCode) && containsInt(retryHTTP, httpCode)
		}
		return !containsInt(fatalCodes, *status) && !containsInt(fatalHTTP, *status)
	}

	payload, _ := json.Marshal(map[string]any{
		"q":      q.Text,
		"hl":     hl,
		"gl":     gl,
		"page":   1,
		"device": "default",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/google/search", bytes.NewReader(payload))
	if err != nil {
		return fail(KindNet, false, p.Code(), "serpbase: build request: "+err.Error())
	}
	req.Header.Set("X-API-Key", key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-SerpBase-Source", "serpentseek")

	resp, err := p.http.Do(req)
	if err != nil {
		kind := ClassifyTransport(err)
		return Result{Kind: kind, Provider: p.Code(), Error: "serpbase: " + p.http.Redact(err.Error())}
	}
	body, _, readErr := p.http.ReadBody(resp)
	if readErr != nil {
		return Result{Kind: KindRead, Provider: p.Code(), HTTPStatus: resp.StatusCode,
			Error: "serpbase: body read failed: " + p.http.Redact(readErr.Error())}
	}
	data, isJSON := parseJSONObject(body)
	status, hasStatus := serpbaseStatus(data)

	if !IsJSONStatus(resp.StatusCode) {
		fatalHTTPHit := containsInt(fatalHTTP, resp.StatusCode)
		kind := KindHTTP
		if isJSON && hasStatus && !fatalHTTPHit {
			kind = KindAPI
		}
		msg := "serpbase: HTTP " + itoa(resp.StatusCode) + " " + resp.Status
		if isJSON {
			if hasStatus {
				msg += " status=" + itoa(status) + " error=" + p.http.Redact(asString(data["error"]))
			} else {
				msg += " " + p.http.HTTPError(resp.StatusCode, "", body)
			}
		} else {
			msg += " " + p.http.HTTPError(resp.StatusCode, "", body)
		}
		var statusPtr *int
		if hasStatus {
			statusPtr = &status
		}
		permanent := fatalHTTPHit || !retryable(statusPtr, resp.StatusCode)
		return Result{Kind: kind, Permanent: permanent, Provider: p.Code(), HTTPStatus: resp.StatusCode, Error: msg}
	}
	if !isJSON {
		return Result{Kind: KindJSON, Provider: p.Code(), HTTPStatus: resp.StatusCode,
			Error: "serpbase: " + p.http.HTTPError(resp.StatusCode, "body is not a json object", body)}
	}
	if hasStatus && status != 0 {
		var statusPtr = &status
		msg := "serpbase: HTTP " + itoa(resp.StatusCode) + " status=" + itoa(status) +
			" error=" + p.http.Redact(asString(data["error"])) +
			" request_id=" + asString(firstOf(data, "request_id"))
		return Result{Kind: KindAPI, Permanent: !retryable(statusPtr, resp.StatusCode),
			Provider: p.Code(), HTTPStatus: resp.StatusCode, Error: msg}
	}
	rows := collectRows(data["organic"], []string{"link", "url"}, "title", []string{"snippet", "description", "content"})
	if serpbaseResolveEnabled(params) {
		resolvedRows, err := p.resolveGoogleLinks(ctx, base, key, rows, serpbaseResolveMaxUnresolved(params))
		if err != nil {
			result := Result{Kind: KindAPI, Provider: p.Code(), HTTPStatus: resp.StatusCode,
				Error: "serpbase: Google link resolution failed: " + err.Error()}
			if resolveErr, ok := err.(*serpbaseResolveError); ok {
				result.RetryAfterMS = resolveErr.retryAfterMS
			}
			return result
		}
		rows = resolvedRows
	}
	return Result{OK: true, Kind: KindOK, Rows: rows, Provider: p.Code(), HTTPStatus: resp.StatusCode}
}

// serpbaseResolveMaxLinks is the upstream limit of one /google/resolve call.
const serpbaseResolveMaxLinks = 50

// serpbaseResolveMaxParallel bounds the additional resolver calls made for a
// single search. Larger lists are split into balanced batches instead of
// issuing one request per link (the account limit is 30 requests/minute).
const serpbaseResolveMaxParallel = 4

// serpbaseResolveSearchTimeout covers both the search and the resolver call.
// SerpBase documents that resolving links can take about 25 seconds and uses
// a 60-second timeout in its official cURL example.
const serpbaseResolveSearchTimeout = 60 * time.Second

const serpbasePacedRetryAfterMS = 120000

type serpbaseResolveError struct {
	message      string
	retryAfterMS int
}

func (e *serpbaseResolveError) Error() string { return e.message }

// MinimumSearchTimeout prevents the engine's 15/20-second defaults from
// cancelling the resolver before it can answer. A longer configured timeout
// still takes precedence in the engine.
func (p serpbaseProvider) MinimumSearchTimeout(params Params) time.Duration {
	if serpbaseResolveEnabled(params) {
		return serpbaseResolveSearchTimeout
	}
	return 0
}

// serpbaseResolveEnabled reports whether link resolution is enabled. Default: true.
func serpbaseResolveEnabled(params Params) bool {
	v := strings.TrimSpace(params["resolve_google_links"])
	if v == "" {
		return true
	}
	return asBool(v, true)
}

// serpbaseResolveMaxUnresolved returns the number of unresolved unique links
// that may be dropped before the attempt fails. Invalid values safely mean 0.
func serpbaseResolveMaxUnresolved(params Params) int {
	limit := parseInt(defaultStr(params["resolve_google_links_max_unresolved"], "0"), 0)
	if limit < 0 {
		return 0
	}
	if limit > serpbaseResolveMaxLinks {
		return serpbaseResolveMaxLinks
	}
	return limit
}

// resolveGoogleLinks unwraps Google result links through /google/resolve.
// Up to maxUnresolved unique wrappers may be dropped; exceeding that budget
// fails the attempt instead of silently returning wrapped successful rows.
func (p serpbaseProvider) resolveGoogleLinks(ctx context.Context, base, key string, rows Rows, maxUnresolved int) (Rows, error) {
	allLinks := googleWrapperLinks(rows)
	if len(allLinks) == 0 {
		return rows, nil
	}
	links := allLinks
	if len(links) > serpbaseResolveMaxLinks {
		links = links[:serpbaseResolveMaxLinks]
	}

	// A single large batch is more likely to exhaust Google's per-request
	// resolution budget. Split every multi-link list into at most four balanced
	// batches concurrently; a single link keeps the single-call behaviour.
	batches := serpbaseResolveBatches(links)
	resolved := make(map[string]string, len(links))
	reasons := make(map[string]string, len(links))
	requestErrors := make([]string, 0)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, batch := range batches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batchResolved, batchReasons, err := p.resolveGoogleLinkBatch(ctx, base, key, batch)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				requestErrors = append(requestErrors, err.Error())
			}
			for link, target := range batchResolved {
				resolved[link] = target
			}
			for link, reason := range batchReasons {
				reasons[link] = reason
			}
		}()
	}
	wg.Wait()

	out := make(Rows, len(rows))
	copy(out, rows)
	for i := range out {
		if target, ok := resolved[strings.TrimSpace(out[i].Link)]; ok {
			out[i].Link = target
		}
	}

	reasonCounts := make(map[string]int)
	unresolved := 0
	for _, link := range allLinks {
		if _, ok := resolved[link]; ok {
			continue
		}
		unresolved++
		reason := reasons[link]
		if reason == "" {
			reason = "no_result"
		}
		reasonCounts[reason]++
	}
	if unresolved == 0 {
		return out, nil
	}
	if unresolved <= maxUnresolved {
		filtered := make(Rows, 0, len(out))
		for i, row := range out {
			original := strings.TrimSpace(rows[i].Link)
			if _, ok := resolved[original]; ok {
				filtered = append(filtered, row)
				continue
			}
			if isGoogleResultWrapper(original) {
				continue
			}
			filtered = append(filtered, row)
		}
		return filtered, nil
	}

	parts := make([]string, 0, len(reasonCounts))
	for reason, count := range reasonCounts {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, count))
	}
	sort.Strings(parts)
	message := fmt.Sprintf("%d of %d links unresolved (%s), allowed drops=%d",
		unresolved, len(allLinks), strings.Join(parts, ", "), maxUnresolved)
	if len(requestErrors) > 0 {
		sort.Strings(requestErrors)
		message += "; " + strings.Join(requestErrors, "; ")
	}
	retryAfterMS := 0
	if reasonCounts["paced_over_budget"] > 0 {
		retryAfterMS = serpbasePacedRetryAfterMS
	}
	return out, &serpbaseResolveError{message: message, retryAfterMS: retryAfterMS}
}

// resolveGoogleLinkBatch resolves one batch and returns per-link failure
// reasons so the caller can explain why the strict resolution failed.
func (p serpbaseProvider) resolveGoogleLinkBatch(ctx context.Context, base, key string, links []string) (map[string]string, map[string]string, error) {
	payload, err := json.Marshal(map[string]any{"links": links})
	if err != nil {
		return nil, nil, fmt.Errorf("encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/google/resolve", bytes.NewReader(payload))
	if err != nil {
		return nil, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("X-API-Key", key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-SerpBase-Source", "serpentseek")

	resp, err := p.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("request: %s", p.http.Redact(err.Error()))
	}
	body, _, readErr := p.http.ReadBody(resp)
	if readErr != nil {
		return nil, nil, fmt.Errorf("read response: %s", p.http.Redact(readErr.Error()))
	}
	if !IsJSONStatus(resp.StatusCode) {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, ok := parseJSONObject(body)
	if !ok {
		return nil, nil, fmt.Errorf("invalid JSON response")
	}
	if status, present := serpbaseStatus(data); present && status != 0 {
		return nil, nil, fmt.Errorf("status=%d error=%s", status, p.http.Redact(asString(data["error"])))
	}
	list, ok := data["resolved_links"].([]any)
	if !ok {
		return nil, nil, fmt.Errorf("resolved_links is missing")
	}
	resolved := make(map[string]string, len(list))
	reasons := make(map[string]string, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		link := asString(m["link"])
		target := asString(m["url"])
		reason := asString(m["reason"])
		if link == "" {
			continue
		}
		if reason != "" && reason != "resolved" {
			reasons[link] = reason
			continue
		}
		if target == "" {
			reasons[link] = "missing_url"
			continue
		}
		// Reject non-HTTP(S) targets from the resolver.
		if !isHTTPLink(target) {
			reasons[link] = "invalid_target"
			continue
		}
		resolved[link] = target
	}
	return resolved, reasons, nil
}

// serpbaseResolveBatches splits multi-link lists across at most four
// concurrent requests. A single link intentionally uses only one request.
func serpbaseResolveBatches(links []string) [][]string {
	calls := len(links)
	if calls > serpbaseResolveMaxParallel {
		calls = serpbaseResolveMaxParallel
	}
	batches := make([][]string, 0, calls)
	for i := 0; i < calls; i++ {
		start := len(links) * i / calls
		end := len(links) * (i + 1) / calls
		batches = append(batches, links[start:end])
	}
	return batches
}

// googleWrapperLinks returns unique Google wrappers in row order.
// Resolution itself is capped separately at serpbaseResolveMaxLinks.
func googleWrapperLinks(rows Rows) []string {
	seen := make(map[string]bool, len(rows))
	links := make([]string, 0, len(rows))
	for _, row := range rows {
		link := strings.TrimSpace(row.Link)
		if link == "" || seen[link] || !isGoogleResultWrapper(link) {
			continue
		}
		seen[link] = true
		links = append(links, link)
	}
	return links
}

// isGoogleResultWrapper reports whether raw is a Google /url or /goto wrapper.
func isGoogleResultWrapper(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return false
	}
	if !isGoogleSearchHost(strings.ToLower(u.Hostname())) {
		return false
	}
	switch strings.ToLower(strings.TrimSuffix(u.Path, "/")) {
	case "/url", "/goto":
		return true
	}
	return false
}

// isGoogleSearchHost matches google.com and Google country domains while
// rejecting lookalike hosts.
func isGoogleSearchHost(host string) bool {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "www."), ".")
	if host == "google.com" || host == "google.cat" {
		return true
	}
	if !strings.HasPrefix(host, "google.") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(host, "google."), ".")
	switch len(parts) {
	case 1:
		return len(parts[0]) == 2
	case 2:
		if parts[0] == "com" || parts[0] == "co" {
			return len(parts[1]) == 2
		}
		return len(parts[0]) == 2 && len(parts[1]) == 2
	default:
		return false
	}
}

// isHTTPLink reports whether raw is an absolute http(s) URL with a host.
func isHTTPLink(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return true
	}
	return false
}

// serpbaseStatus extracts the numeric status field. The second result reports
// whether the field was present at all; an absent status is a valid response.
func serpbaseStatus(data map[string]any) (int, bool) {
	if data == nil {
		return 0, false
	}
	v, ok := data["status"]
	if !ok || v == nil {
		return 0, false
	}
	return asInt(v), true
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func firstOf(data map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := data[k]; ok && v != nil {
			return v
		}
	}
	return nil
}
