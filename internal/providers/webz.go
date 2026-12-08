package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Webz.io search types selected by the search_type parameter.
const (
	webzTypeNews         = "news"
	webzTypeBlogs        = "blogs"
	webzTypeForums       = "forums"
	webzTypeReviews      = "reviews"
	webzTypeSemanticNews = "semantic_news"
	webzTypeNewsAnswers  = "news_answers"
)

// webzProvider implements the Webz.io APIs selected by search_type.
type webzProvider struct {
	http *HTTPClient
}

// Code returns the provider identifier.
func (p webzProvider) Code() string { return "webz" }

// Schema describes the provider configuration UI.
func (p webzProvider) Schema() ProviderSchema {
	return ProviderSchema{
		Code:           "webz",
		Name:           "Webz.io",
		DefaultBaseURL: "https://api.webz.io",
		Credentials:    credentialFields("api_key"),
		Params: []ParamField{
			selectParam("search_type", "Search type", webzTypeNews,
				ParamOption{"News", webzTypeNews},
				ParamOption{"Blogs", webzTypeBlogs},
				ParamOption{"Forums", webzTypeForums},
				ParamOption{"Reviews", webzTypeReviews},
				ParamOption{"News semantic search", webzTypeSemanticNews},
				ParamOption{"News answers", webzTypeNewsAnswers},
			),
			selectParam("sort", "Sort", "crawled",
				ParamOption{"crawled", "crawled"},
				ParamOption{"relevancy", "relevancy"},
				ParamOption{"published", "published"},
				ParamOption{"thread.published", "thread.published"},
				ParamOption{"updated", "updated"},
				ParamOption{"domain_rank", "domain_rank"},
				ParamOption{"performance_score", "performance_score"},
				ParamOption{"replies_count", "replies_count"},
				ParamOption{"participants_count", "participants_count"},
				ParamOption{"ord_in_thread", "ord_in_thread"},
				ParamOption{"rating", "rating"},
				ParamOption{"item.reviews_count", "item.reviews_count"},
				ParamOption{"item.reviewers_count", "item.reviewers_count"},
				ParamOption{"item.domain_rank", "item.domain_rank"},
			),
			selectParam("order", "Order", "",
				ParamOption{"Auto", ""},
				ParamOption{"Ascending", "asc"},
				ParamOption{"Descending", "desc"},
			),
			numberParam("window_days", "Search window (days)", "3", "Start of the crawl window; 3 by default, 31 max unless news history is enabled"),
			numberParam("from", "Result offset", "", "Offset for non-crawled sorts (0 = first page)"),
			boolParam("allow_news_history", "Allow news history", false, "News only: search deeper than 31 days (higher credit cost)"),
			boolParam("highlight", "Highlight matches", false, "Return highlightTitle/highlightText and use them in the result rows"),
			boolParam("include_syndicated", "Include syndicated", false, "News/blogs/forums: include syndicated copies"),
			boolParam("webz_reporter", "Include Webz Reporter", false, "News/blogs/forums: include Webz Reporter content"),
			textParam("extra_query", "Extra query filters", "", "Appended to q, e.g. site:example.com or rating:>=4 (news/blogs/forums/reviews)"),
			textParam("language", "Language filter", "", "e.g. english; applied to q for classic APIs and to filters for semantic search"),
			textParam("country", "Country filter", "", "ISO-2 code (US, GB…); comma-separated for semantic search"),
			numberParam("score_gte", "Minimum semantic score", "4", "Semantic news only: 0-10, 0 disables the threshold"),
			numberParam("score_lte", "Maximum semantic score", "", "Semantic news only: optional upper score bound"),
			textParam("published_from", "Published from", "", "Semantic news only: YYYY-MM-DD"),
			textParam("published_to", "Published to", "", "Semantic news only: YYYY-MM-DD"),
			boolParam("chunks_per_article", "Multiple chunks per article", false, "Semantic news only: allow several result chunks from one article"),
			{Key: "semantic_filters", Label: "Semantic filters (JSON)", Type: ParamTypeTextarea, Default: "",
				Hint: `Optional JSON object merged into semantic filters, e.g. {"sentiment":["negative"],"domain":["cnn.com"]}`},
			boolParam("detailed_answer", "Detailed answer", false, "News answers only: request the longer, more expensive answer"),
			selectParam("accuracy_confidence", "Review extraction confidence", "normal",
				ParamOption{"Normal", "normal"},
				ParamOption{"High", "high"},
			),
			numberParam("max_rps", "Max requests/sec", "1", "Webz.io allows about one request per second per token"),
			textParam("fatal_http", "Fatal HTTP codes", "400,401,402,403,404,422", ""),
			textParam("retry_http_codes", "Retry HTTP codes", "429,500,502,503,504", ""),
		},
		Hints: []string{
			"Search type switches the Webz.io product: news/blogs/forums (open web), reviews, semantic news search, or a written news answer with citations.",
			"Each type uses a different endpoint and response envelope; result rows are normalized to link/title/snippet.",
			"News answers should be placed on an answer-mode node; answer text is shown in the request answer panel and cited rows are still returned.",
			"Webz.io permits roughly one request per second per token and bills per request/page in credits.",
		},
	}
}

func (p webzProvider) Search(ctx context.Context, q Query, c Credentials, params Params) Result {
	base := strings.TrimRight(defaultStr(params["base_url"], "https://api.webz.io"), "/")
	typ := webzSearchType(params["search_type"])
	fatalHTTP := parseIntCSV(params["fatal_http"], []int{400, 401, 402, 403, 404, 422})
	retryHTTP := parseIntCSV(params["retry_http_codes"], commonRetry())

	if err := WaitLimit(ctx, p.Code(), maxRPSParam(params, 1)); err != nil {
		return Result{Kind: ClassifyTransport(err), Provider: p.Code(), Error: "webz: rate limiter wait: " + err.Error()}
	}

	req, buildErr := p.buildRequest(ctx, base, strings.TrimSpace(c["api_key"]), typ, q, params)
	if buildErr != nil {
		return fail(KindAPI, true, p.Code(), "webz: build request: "+buildErr.Error())
	}

	resp, err := p.http.Do(req)
	if err != nil {
		return Result{Kind: ClassifyTransport(err), Provider: p.Code(), Error: "webz: " + p.http.Redact(err.Error())}
	}
	body, _, readErr := p.http.ReadBody(resp)
	if readErr != nil {
		return Result{Kind: KindRead, Provider: p.Code(), HTTPStatus: resp.StatusCode,
			Error: "webz: body read failed: " + p.http.Redact(readErr.Error())}
	}

	data, isJSON := parseJSONObject(body)
	if !IsJSONStatus(resp.StatusCode) {
		kind, permanent := HTTPClassify(resp.StatusCode, retryHTTP)
		if containsInt(fatalHTTP, resp.StatusCode) {
			permanent = true
		}
		msg := "webz: " + p.http.HTTPError(resp.StatusCode, resp.Status, body)
		if isJSON {
			if detail := webzErrorDetail(data); detail != "" {
				msg = "webz: HTTP " + strconv.Itoa(resp.StatusCode) + " " + p.http.Redact(detail)
			}
		}
		if reason := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reason")); reason != "" {
			msg += " [rate-limit: " + p.http.Redact(reason) + "]"
		}
		return Result{Kind: kind, Permanent: permanent, Provider: p.Code(), HTTPStatus: resp.StatusCode,
			RetryAfterMS: retryAfterHeaderMS(resp), Error: msg}
	}
	if !isJSON {
		return Result{Kind: KindJSON, Provider: p.Code(), HTTPStatus: resp.StatusCode,
			Error: "webz: " + p.http.HTTPError(resp.StatusCode, "body is not a json object", body)}
	}

	rows, answer := webzRows(data, typ, params)
	if len(rows) == 0 && strings.TrimSpace(answer) == "" {
		return Result{OK: true, Kind: KindEmpty, Rows: nil, Provider: p.Code(), HTTPStatus: resp.StatusCode}
	}
	return Result{OK: true, Kind: KindOK, Rows: rows, Answer: answer, Provider: p.Code(), HTTPStatus: resp.StatusCode}
}

// buildRequest builds a GET for classic products and a JSON POST for semantic/answers.
func (p webzProvider) buildRequest(ctx context.Context, base, key, typ string, q Query, params Params) (*http.Request, error) {
	var (
		req *http.Request
		err error
	)
	switch typ {
	case webzTypeSemanticNews:
		body, bodyErr := webzSemanticBody(q, params)
		if bodyErr != nil {
			return nil, bodyErr
		}
		req, err = webzJSONRequest(ctx, base+"/api/news/context", body)
	case webzTypeNewsAnswers:
		req, err = webzJSONRequest(ctx, base+"/api/news/answers", webzAnswersBody(q, params))
	default:
		endpoint, parseErr := url.Parse(base + webzClassicPath(typ))
		if parseErr != nil {
			return nil, parseErr
		}
		endpoint.RawQuery = webzClassicValues(typ, q, params).Encode()
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	}
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func webzJSONRequest(ctx context.Context, endpoint string, body map[string]any) (*http.Request, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// webzSearchType normalizes the product, defaulting to news.
func webzSearchType(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case webzTypeBlogs, webzTypeForums, webzTypeReviews, webzTypeSemanticNews, webzTypeNewsAnswers:
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return webzTypeNews
	}
}

func webzClassicPath(typ string) string {
	switch typ {
	case webzTypeBlogs:
		return "/api/blogs"
	case webzTypeForums:
		return "/api/forums"
	case webzTypeReviews:
		return "/reviewFilter"
	default:
		return "/api/news"
	}
}

// webzClassicValues builds GET parameters for the classic products.
func webzClassicValues(typ string, q Query, params Params) url.Values {
	values := url.Values{}
	values.Set("q", webzClassicQuery(typ, q.Text, params))
	values.Set("ts", strconv.FormatInt(time.Now().Add(-time.Duration(webzWindowDays(typ, params))*24*time.Hour).UnixMilli(), 10))

	if q.Count > 0 {
		values.Set("size", strconv.Itoa(webzCount(q.Count, 100)))
	}
	sortValue := defaultStr(params["sort"], "crawled")
	if sortValue != "" {
		values.Set("sort", sortValue)
	}
	if order := strings.ToLower(strings.TrimSpace(params["order"])); order == "asc" || order == "desc" {
		values.Set("order", order)
	}
	if from := parseInt(params["from"], 0); from > 0 && !strings.EqualFold(sortValue, "crawled") {
		values.Set("from", strconv.Itoa(from))
	}
	if asBool(params["highlight"], false) {
		values.Set("highlight", "true")
	}
	if typ != webzTypeReviews {
		if asBool(params["allow_news_history"], false) && typ == webzTypeNews {
			values.Set("allowNewsHistory", "true")
		}
		if asBool(params["include_syndicated"], false) {
			values.Set("includeSyndicated", "true")
		}
		if asBool(params["webz_reporter"], false) {
			values.Set("webz_reporter", "true")
		}
	} else if strings.EqualFold(strings.TrimSpace(params["accuracy_confidence"]), "high") {
		values.Set("accuracy_confidence", "high")
	}
	return values
}

// webzClassicQuery appends language, country and extra filters to q.
func webzClassicQuery(typ, text string, params Params) string {
	parts := []string{strings.TrimSpace(text)}
	if extra := strings.TrimSpace(params["extra_query"]); extra != "" {
		parts = append(parts, extra)
	}
	if language := strings.TrimSpace(params["language"]); language != "" {
		for _, value := range parseCSV(language) {
			parts = append(parts, "language:"+value)
		}
	}
	if country := strings.TrimSpace(params["country"]); country != "" {
		field := "country"
		if typ == webzTypeReviews {
			field = "item.country"
		}
		for _, value := range parseCSV(country) {
			parts = append(parts, field+":"+strings.ToUpper(value))
		}
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func webzSemanticBody(q Query, params Params) (map[string]any, error) {
	body := map[string]any{"query": strings.TrimSpace(q.Text)}
	if q.Count > 0 {
		body["k"] = webzCount(q.Count, 50)
	}
	if raw := strings.TrimSpace(params["score_gte"]); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return nil, fmt.Errorf("score_gte must be an integer")
		}
		body["score_gte"] = n
	}
	if raw := strings.TrimSpace(params["score_lte"]); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return nil, fmt.Errorf("score_lte must be an integer")
		}
		body["score_lte"] = n
	}
	if asBool(params["chunks_per_article"], false) {
		body["allow_multiple_chunks_per_article"] = true
	}

	filters := map[string]any{}
	if values := parseCSV(params["language"]); len(values) > 0 {
		filters["language"] = values
	}
	if values := parseCSV(params["country"]); len(values) > 0 {
		filters["country"] = parseUpperCSV(params["country"])
	}
	if value := strings.TrimSpace(params["published_from"]); value != "" {
		filters["published_from"] = value
	}
	if value := strings.TrimSpace(params["published_to"]); value != "" {
		filters["published_to"] = value
	}
	if raw := strings.TrimSpace(params["semantic_filters"]); raw != "" {
		var extra map[string]any
		if err := json.Unmarshal([]byte(raw), &extra); err != nil {
			return nil, fmt.Errorf("semantic_filters must be a JSON object: %w", err)
		}
		for key, value := range extra {
			filters[key] = value
		}
	}
	if len(filters) > 0 {
		body["filters"] = filters
	}
	return body, nil
}

func webzAnswersBody(q Query, params Params) map[string]any {
	body := map[string]any{"query": strings.TrimSpace(q.Text)}
	if asBool(params["detailed_answer"], false) {
		body["detailed"] = true
	}
	return body
}

// webzWindowDays clamps the configured search window.
func webzWindowDays(typ string, params Params) int {
	days := parseInt(params["window_days"], 3)
	if days < 1 {
		days = 1
	}
	maxDays := 31
	if typ == webzTypeNews && asBool(params["allow_news_history"], false) {
		maxDays = 3650
	}
	if days > maxDays {
		days = maxDays
	}
	return days
}

func webzCount(count, limit int) int {
	if count > limit {
		return limit
	}
	return count
}

func webzRows(data map[string]any, typ string, params Params) (Rows, string) {
	switch typ {
	case webzTypeReviews:
		return webzReviewRows(data), ""
	case webzTypeSemanticNews:
		return webzSemanticRows(data), ""
	case webzTypeNewsAnswers:
		return webzSemanticRows(data), webzAnswer(data)
	default:
		return webzPostRows(data, asBool(params["highlight"], false)), ""
	}
}

func webzPostRows(data map[string]any, highlight bool) Rows {
	list, _ := data["posts"].([]any)
	rows := make(Rows, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		thread := webzObject(m["thread"])
		link := firstString(m, "url")
		if link == "" {
			link = firstString(thread, "url")
		}
		if link == "" {
			continue
		}
		title := firstString(m, "title")
		if title == "" {
			title = firstString(thread, "title")
		}
		snippet := firstString(m, "summary")
		if snippet == "" {
			snippet = firstString(m, "text")
		}
		if highlight {
			if value := firstString(m, "highlightTitle"); value != "" {
				title = value
			}
			if value := firstString(m, "highlightText"); value != "" {
				snippet = value
			}
		}
		rows = append(rows, Row{Link: link, Title: title, Snippet: snippet})
	}
	return rows
}

func webzReviewRows(data map[string]any) Rows {
	list, _ := data["reviews"].([]any)
	rows := make(Rows, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		reviewedItem := webzObject(m["item"])
		link := firstString(m, "url")
		if link == "" {
			link = firstString(reviewedItem, "url")
		}
		if link == "" {
			continue
		}
		title := firstString(m, "highlightTitle", "title")
		if title == "" {
			title = firstString(reviewedItem, "title")
		}
		snippet := firstString(m, "highlightText", "text")
		rows = append(rows, Row{Link: link, Title: title, Snippet: snippet})
	}
	return rows
}

// webzSemanticRows normalizes results[] and single-object responses.
func webzSemanticRows(data map[string]any) Rows {
	list, ok := data["results"].([]any)
	if !ok || len(list) == 0 {
		if _, hasArticle := data["article"]; hasArticle {
			list = []any{data}
		}
	}
	rows := make(Rows, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		article := webzObject(m["article"])
		chunk := webzObject(m["chunk"])
		link := firstString(article, "url")
		if link == "" {
			link = firstString(m, "url")
		}
		if link == "" {
			continue
		}
		title := firstString(article, "title")
		if title == "" {
			title = firstString(m, "title")
		}
		snippet := firstString(chunk, "text")
		if snippet == "" {
			snippet = firstString(article, "summary", "snippet")
		}
		rows = append(rows, Row{Link: link, Title: title, Snippet: snippet})
	}
	return rows
}

func webzAnswer(data map[string]any) string {
	if answer := webzObject(data["answer"]); answer != nil {
		return firstString(answer, "text")
	}
	return firstString(data, "answer", "text")
}

func webzObject(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// webzErrorDetail extracts a human-readable error from Webz.io envelopes.
func webzErrorDetail(data map[string]any) string {
	if detail := firstString(data, "detail", "message", "errorText"); detail != "" {
		return detail
	}
	if errObject := webzObject(data["error"]); errObject != nil {
		if detail := firstString(errObject, "message", "detail", "error"); detail != "" {
			return detail
		}
	}
	if detail := firstString(data, "error"); detail != "" {
		return detail
	}
	if list, ok := data["errors"].([]any); ok {
		parts := make([]string, 0, len(list))
		for _, item := range list {
			if value := asString(item); value != "" {
				parts = append(parts, value)
			}
		}
		return strings.Join(parts, "; ")
	}
	return ""
}
