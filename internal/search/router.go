// Package search implements the multi-provider web search API.
package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// EnvListenAddress is the HTTP listen-address environment variable.
const EnvListenAddress = "SEARCHTOOL_LISTEN_ADDRESS"

// EnvBraveAPIKey is the Brave API key environment variable.
const EnvBraveAPIKey = "SEARCHTOOL_BRAVE_API_KEY" // #nosec G101 -- environment variable name, not a key value.

// EnvTavilyAPIKey is the Tavily API key environment variable.
const EnvTavilyAPIKey = "SEARCHTOOL_TAVILY_API_KEY" // #nosec G101 -- environment variable name, not a key value.

// EnvExaAPIKey is the Exa API key environment variable.
const EnvExaAPIKey = "SEARCHTOOL_EXA_API_KEY" // #nosec G101 -- environment variable name, not a key value.

// EnvFirecrawlAPIKey is the Firecrawl API key environment variable.
const EnvFirecrawlAPIKey = "SEARCHTOOL_FIRECRAWL_API_KEY" // #nosec G101 -- environment variable name, not a key value.

// EnvParallelAPIKey is the Parallel API key environment variable.
const EnvParallelAPIKey = "SEARCHTOOL_PARALLEL_API_KEY" // #nosec G101 -- environment variable name, not a key value.

// EnvProviderWeights is the optional provider weight environment variable.
const EnvProviderWeights = "SEARCHTOOL_PROVIDER_WEIGHTS"

const (
	maximumQueryBytes          = 2048
	maximumFirecrawlQueryRunes = 500
	maximumRequestBytes        = 8192
	maximumResponseBytes       = 2 << 20
	maximumResults             = 20
	maximumConcurrent          = 8
	maximumTitleBytes          = 512
	maximumSnippetBytes        = 4096
	defaultCooldown            = time.Minute
	maximumCooldown            = time.Hour
	exhaustedCooldown          = time.Hour
	tavilyPlanLimitStatus      = 432
	tavilyPaygoLimitStatus     = 433
)

type providerSpec struct {
	name     string
	keyName  string
	endpoint string
}

var providerSpecs = []providerSpec{
	{name: "brave", keyName: EnvBraveAPIKey, endpoint: "https://api.search.brave.com/res/v1/web/search"},
	{name: "tavily", keyName: EnvTavilyAPIKey, endpoint: "https://api.tavily.com/search"},
	{name: "exa", keyName: EnvExaAPIKey, endpoint: "https://api.exa.ai/search"},
	{name: "firecrawl", keyName: EnvFirecrawlAPIKey, endpoint: "https://api.firecrawl.dev/v2/search"},
	{name: "parallel", keyName: EnvParallelAPIKey, endpoint: "https://api.parallel.ai/v1/search"},
}

type provider struct {
	name     string
	key      string
	endpoint string
	weight   int
}

// Router handles searches and keeps provider cooldowns in memory.
// Access control is enforced by the deployment's network boundary.
type Router struct {
	client       *http.Client
	providers    []provider
	permits      chan struct{}
	mu           sync.Mutex
	current      map[string]int
	blockedUntil map[string]time.Time
	logger       *slog.Logger
	metrics      searchMetrics
}

type searchRequest struct {
	Query string `json:"query"`
	Count int    `json:"count"`
}

// Result is a provider-neutral search result.
type Result struct {
	Title   string `json:"title"`
	Link    string `json:"link"`
	Snippet string `json:"snippet"`
}

type searchError struct {
	status     int
	code       string
	message    string
	retryAfter string
}

type providerFailure struct {
	retry    bool
	status   int
	cooldown time.Duration
	reason   string
}

func (failure *searchError) Error() string {
	return failure.message
}

// New validates and builds a router from configured providers and weights.
func New(keys map[string]string, weights map[string]int, logger *slog.Logger) (*Router, error) {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	providers := make([]provider, 0, len(providerSpecs))
	for _, spec := range providerSpecs {
		key := keys[spec.keyName]
		if key == "" {
			continue
		}
		if strings.TrimSpace(key) != key || strings.ContainsAny(key, "\r\n	 ") {
			return nil, errors.New(spec.keyName + " must not contain whitespace")
		}
		weight := 1
		if configured, ok := weights[spec.name]; ok {
			if configured < 0 {
				return nil, errors.New(spec.name + " weight must not be negative")
			}
			weight = configured
		}
		providers = append(providers, provider{name: spec.name, key: key, endpoint: spec.endpoint, weight: weight})
	}
	if len(providers) == 0 {
		return nil, errors.New("at least one search provider API key must be set")
	}
	totalWeight := 0
	for _, provider := range providers {
		totalWeight += provider.weight
	}
	if totalWeight == 0 {
		return nil, errors.New("at least one configured provider must have a positive weight")
	}
	return &Router{
		client:       &http.Client{Timeout: 20 * time.Second, CheckRedirect: rejectRedirects},
		providers:    providers,
		permits:      make(chan struct{}, maximumConcurrent),
		current:      make(map[string]int, len(providers)),
		blockedUntil: make(map[string]time.Time, len(providers)),
		logger:       logger,
		metrics:      newSearchMetrics(providers),
	}, nil
}

// ParseProviderWeights parses comma-separated name=weight pairs. Providers
// without an entry keep the default weight of one.
func ParseProviderWeights(value string) (map[string]int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	known := make(map[string]struct{}, len(providerSpecs))
	for _, spec := range providerSpecs {
		known[spec.name] = struct{}{}
	}
	weights := make(map[string]int, len(providerSpecs))
	for part := range strings.SplitSeq(value, ",") {
		part = strings.TrimSpace(part)
		name, rawWeight, ok := strings.Cut(part, "=")
		if !ok {
			return nil, errors.New("invalid provider weight " + part + ": expected name=weight")
		}
		name = strings.TrimSpace(name)
		if _, exists := known[name]; !exists {
			return nil, errors.New("unknown provider weight: " + name)
		}
		if _, duplicate := weights[name]; duplicate {
			return nil, errors.New("duplicate provider weight: " + name)
		}
		weight, err := strconv.Atoi(strings.TrimSpace(rawWeight))
		if err != nil || weight < 0 {
			return nil, errors.New("invalid weight for " + name + ": " + rawWeight)
		}
		weights[name] = weight
	}
	totalWeight := 0
	for _, weight := range weights {
		totalWeight += weight
	}
	if totalWeight == 0 {
		return nil, errors.New("provider weights must not all be zero")
	}
	return weights, nil
}

// ServeHTTP exposes health checks, metrics, and POST /search requests.
func (router *Router) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	switch request.URL.Path {
	case "/health", "/readyz":
		if request.Method != http.MethodGet {
			writeError(writer, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", "")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
		return
	case "/metrics":
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			writeError(writer, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", "")
			return
		}
		router.serveMetrics(writer)
	case "/search":
		router.recordRequest(router.serveSearch(writer, request))
	default:
		writeError(writer, http.StatusNotFound, "not_found", "not found", "")
	}
}

func (router *Router) serveSearch(writer http.ResponseWriter, request *http.Request) int {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		return writeError(writer, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", "")
	}
	select {
	case router.permits <- struct{}{}:
		defer func() { <-router.permits }()
	default:
		return writeError(writer, http.StatusServiceUnavailable, "busy", "search router is at capacity", "1")
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumRequestBytes)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	var input searchRequest
	if err := decoder.Decode(&input); err != nil {
		return writeRequestDecodeError(writer, err, "request must contain a valid JSON query")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return writeRequestDecodeError(writer, err, "request must contain exactly one JSON object")
	}
	input.Query = strings.TrimSpace(input.Query)
	if input.Query == "" || len(input.Query) > maximumQueryBytes || input.Count < 0 || input.Count > maximumResults {
		return writeError(writer, http.StatusBadRequest, "invalid_request", "query must be non-empty and count must be between 0 and 20", "")
	}
	if input.Count == 0 {
		input.Count = 5
	}
	results, err := router.search(request.Context(), input.Query, input.Count)
	if err != nil {
		if failure, ok := errors.AsType[*searchError](err); ok {
			return writeError(writer, failure.status, failure.code, failure.message, failure.retryAfter)
		}
		return writeError(writer, http.StatusBadGateway, "upstream_error", "search provider failed", "")
	}
	return writeJSON(writer, http.StatusOK, map[string][]Result{"results": results})
}

func writeRequestDecodeError(writer http.ResponseWriter, err error, message string) int {
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return writeError(writer, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large", "")
	}
	return writeError(writer, http.StatusBadRequest, "invalid_request", message, "")
}

func (router *Router) search(ctx context.Context, query string, count int) ([]Result, error) {
	providers := router.availableProviders()
	if len(providers) == 0 {
		return nil, &searchError{status: http.StatusServiceUnavailable, code: "providers_cooling_down", message: "all search providers are cooling down", retryAfter: router.retryAfter()}
	}
	for _, provider := range providers {
		if router.coolingDown(provider.name) {
			continue
		}
		if provider.name == "firecrawl" && utf8.RuneCountInString(query) > maximumFirecrawlQueryRunes {
			// Firecrawl rejects queries over 500 characters; leave them to the other providers.
			continue
		}
		results, failure := router.searchProvider(ctx, provider, query, count)
		if failure == nil {
			return results, nil
		}
		router.logger.Warn("provider attempt failed",
			"provider", provider.name,
			"retry", failure.retry,
			"status", failure.status,
			"reason", failure.reason,
			"query_len", len(query),
		)
		if failure.cooldown > 0 {
			router.cooldown(provider.name, failure.cooldown)
		}
		if !failure.retry {
			return nil, &searchError{status: http.StatusBadGateway, code: "upstream_error", message: "search provider failed"}
		}
	}
	return nil, &searchError{status: http.StatusServiceUnavailable, code: "providers_unavailable", message: "all search providers are temporarily unavailable", retryAfter: router.retryAfter()}
}

// availableProviders orders providers by smooth weighted round-robin and
// returns the selected provider first; the remaining providers follow in
// descending weight order as failover candidates. Providers without a
// positive weight are excluded.
func (router *Router) availableProviders() []provider {
	router.mu.Lock()
	defer router.mu.Unlock()
	now := time.Now()
	available := make([]provider, 0, len(router.providers))
	for _, candidate := range router.providers {
		if candidate.weight > 0 && !now.Before(router.blockedUntil[candidate.name]) {
			available = append(available, candidate)
		}
	}
	if len(available) == 0 {
		return nil
	}
	totalWeight := 0
	order := make([]int, len(available))
	for index, candidate := range available {
		totalWeight += candidate.weight
		router.current[candidate.name] += candidate.weight
		order[index] = index
	}
	slices.SortStableFunc(order, func(left, right int) int {
		if current := router.current[available[right].name] - router.current[available[left].name]; current != 0 {
			return current
		}
		return left - right
	})
	selected := order[0]
	router.current[available[selected].name] -= totalWeight
	ordered := make([]provider, 0, len(available))
	for _, index := range order {
		ordered = append(ordered, available[index])
	}
	return ordered
}

func (router *Router) coolingDown(name string) bool {
	router.mu.Lock()
	defer router.mu.Unlock()
	return time.Now().Before(router.blockedUntil[name])
}

func (router *Router) cooldown(name string, delay time.Duration) {
	router.mu.Lock()
	defer router.mu.Unlock()
	until := time.Now().Add(delay)
	if until.After(router.blockedUntil[name]) {
		router.blockedUntil[name] = until
	}
}

func (router *Router) retryAfter() string {
	router.mu.Lock()
	defer router.mu.Unlock()
	var wait time.Duration
	for _, until := range router.blockedUntil {
		if remaining := time.Until(until); remaining > 0 && (wait == 0 || remaining < wait) {
			wait = remaining
		}
	}
	if wait == 0 {
		return ""
	}
	seconds := int64(wait / time.Second)
	if wait%time.Second != 0 {
		seconds++
	}
	return strconv.FormatInt(max(seconds, 1), 10)
}

func (router *Router) searchProvider(ctx context.Context, provider provider, query string, count int) ([]Result, *providerFailure) {
	started := time.Now()
	statusCode := 0
	defer func() { router.recordProviderAttempt(provider.name, statusCode, time.Since(started)) }()
	var body io.Reader
	method := http.MethodPost
	endpoint := provider.endpoint
	if provider.name == "brave" {
		method = http.MethodGet
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return nil, &providerFailure{reason: "request_build_error"}
		}
		values := parsed.Query()
		values.Set("q", query)
		values.Set("count", strconv.Itoa(count))
		parsed.RawQuery = values.Encode()
		endpoint = parsed.String()
	} else {
		payload := map[string]any{}
		switch provider.name {
		case "tavily":
			payload["query"] = query
			payload["max_results"] = count
			payload["search_depth"] = "basic"
			payload["include_raw_content"] = false
			payload["include_images"] = false
		case "exa":
			payload["query"] = query
			payload["type"] = "lite"
			payload["numResults"] = count
			payload["contents"] = map[string]any{"highlights": map[string]string{"query": query}}
		case "firecrawl":
			payload["query"] = query
			payload["limit"] = count
		case "parallel":
			payload["objective"] = query
			payload["search_queries"] = []string{query}
			payload["mode"] = "turbo"
			payload["advanced_settings"] = map[string]int{"max_results": count}
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, &providerFailure{reason: "request_build_error"}
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, &providerFailure{reason: "request_build_error"}
	}
	request.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	switch provider.name {
	case "brave":
		request.Header.Set("X-Subscription-Token", provider.key)
	case "parallel":
		request.Header.Set("x-api-key", provider.key)
	default:
		request.Header.Set("Authorization", "Bearer "+provider.key)
	}
	response, err := router.client.Do(request)
	if err != nil {
		return nil, &providerFailure{retry: isTimeout(err), reason: "transport_error"}
	}
	statusCode = response.StatusCode
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusTooManyRequests {
		return nil, &providerFailure{
			retry:    true,
			status:   response.StatusCode,
			cooldown: retryDelay(response.Header.Get("Retry-After"), time.Now()),
			reason:   "rate_limited",
		}
	}
	if response.StatusCode == http.StatusPaymentRequired ||
		provider.name == "tavily" && (response.StatusCode == tavilyPlanLimitStatus || response.StatusCode == tavilyPaygoLimitStatus) {
		return nil, &providerFailure{
			retry:    true,
			status:   response.StatusCode,
			cooldown: exhaustedCooldown,
			reason:   "credits_exhausted",
		}
	}
	if response.StatusCode == http.StatusRequestTimeout || response.StatusCode >= http.StatusInternalServerError {
		return nil, &providerFailure{retry: true, status: response.StatusCode, reason: "http_error"}
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, &providerFailure{status: response.StatusCode, reason: "http_error"}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if err != nil {
		return nil, &providerFailure{retry: isTimeout(err), reason: "response_read_error"}
	}
	if len(data) > maximumResponseBytes {
		return nil, &providerFailure{reason: "response_too_large"}
	}
	results, err := decodeResults(provider.name, data, count)
	if err != nil {
		return nil, &providerFailure{reason: "invalid_response"}
	}
	return results, nil
}

func isTimeout(err error) bool {
	var networkError net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout()
}

func decodeResults(name string, data []byte, count int) ([]Result, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errors.New("invalid search response")
	}
	if _, hasError := fields["error"]; hasError {
		return nil, errors.New("search response contains an error")
	}
	if raw, ok := fields["success"]; ok {
		var success bool
		if json.Unmarshal(raw, &success) != nil || !success {
			return nil, errors.New("search response was unsuccessful")
		}
	}
	type hit struct {
		Title       string   `json:"title"`
		URL         string   `json:"url"`
		Description string   `json:"description"`
		Content     string   `json:"content"`
		Highlights  []string `json:"highlights"`
		Excerpts    []string `json:"excerpts"`
	}
	var rows json.RawMessage
	switch name {
	case "brave":
		var response struct {
			Web struct {
				Results json.RawMessage `json:"results"`
			} `json:"web"`
		}
		if err := json.Unmarshal(data, &response); err != nil {
			return nil, err
		}
		rows = response.Web.Results
	case "firecrawl":
		var response struct {
			Data struct {
				Web json.RawMessage `json:"web"`
			} `json:"data"`
		}
		if err := json.Unmarshal(data, &response); err != nil {
			return nil, err
		}
		rows = response.Data.Web
	default:
		var response struct {
			Results json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(data, &response); err != nil {
			return nil, err
		}
		rows = response.Results
	}
	trimmedRows := bytes.TrimSpace(rows)
	if len(trimmedRows) == 0 || bytes.Equal(trimmedRows, []byte("null")) {
		return nil, errors.New("search response has no result array")
	}
	var hits []*hit
	if err := json.Unmarshal(rows, &hits); err != nil || hits == nil {
		return nil, errors.New("search response has invalid results")
	}
	results := make([]Result, 0, min(count, len(hits)))
	for _, item := range hits {
		if item == nil {
			return nil, errors.New("search response has a null result")
		}
		if !validResultURL(item.URL) {
			continue
		}
		snippet := item.Description
		switch name {
		case "tavily":
			snippet = item.Content
		case "exa":
			snippet = strings.Join(item.Highlights, " ")
		case "parallel":
			snippet = strings.Join(item.Excerpts, " ")
		}
		results = append(results, Result{
			Title:   limitText(item.Title, maximumTitleBytes),
			Link:    item.URL,
			Snippet: limitText(snippet, maximumSnippetBytes),
		})
		if len(results) == count {
			break
		}
	}
	return results, nil
}

func validResultURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.User == nil && parsed.Hostname() != "" && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https"))
}

func limitText(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	value = value[:maximum]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func retryDelay(value string, now time.Time) time.Duration {
	delay := defaultCooldown
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		if seconds >= int64(maximumCooldown/time.Second) {
			return maximumCooldown
		}
		delay = time.Duration(seconds) * time.Second
	} else if retryAt, err := http.ParseTime(value); err == nil {
		delay = retryAt.Sub(now)
	}
	if delay < time.Second {
		return time.Second
	}
	return min(delay, maximumCooldown)
}

func rejectRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func writeJSON(writer http.ResponseWriter, status int, value any) int {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
	return status
}

func writeError(writer http.ResponseWriter, status int, code, message, retryAfter string) int {
	if retryAfter != "" {
		writer.Header().Set("Retry-After", retryAfter)
	}
	return writeJSON(writer, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
