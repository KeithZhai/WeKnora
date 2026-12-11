package web_search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	webfetch "github.com/Tencent/WeKnora/internal/infrastructure/web_fetch"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
)

const (
	// Official endpoints. Hardcoded so tenants cannot point this client elsewhere.
	// https://docs.tinyfish.ai/tinysearch
	// https://docs.tinyfish.ai/tinyfetch
	tinyFishSearchURL = "https://api.search.tinyfish.ai"
	tinyFishFetchURL  = "https://api.fetch.tinyfish.ai"
	// tinyFishClientName lets TinyFish attribute requests to WeKnora; it carries no user data.
	tinyFishClientName = "weknora"
	// One TinyFish Search page holds at most 10 results; there is no count parameter,
	// so the caller's limit is applied client-side.
	maxTinyFishResults         = 10
	defaultTinyFishResults     = 5
	maxTinyFishResponseBytes   = 4 << 20
	defaultTinyFishHTTPTimeout = 60 * time.Second
)

// TinyFishProvider calls TinyFish Search and TinyFish Fetch with one API key.
// Search returns ranked web results. Fetch renders one URL (JavaScript included)
// and returns it as Markdown.
type TinyFishProvider struct {
	client    *http.Client
	searchURL string
	fetchURL  string
	apiKey    string
	// checkTarget rejects private targets before a URL leaves for TinyFish.
	// Nil uses utils.ValidateURLForSSRF.
	checkTarget func(string) error
}

// NewTinyFishProvider creates the TinyFish search client from the saved API key.
func NewTinyFishProvider(params types.WebSearchProviderParameters) (interfaces.WebSearcher, error) {
	return newTinyFishProvider(params)
}

// NewTinyFishFetch creates the TinyFish fetch client from the saved API key.
func NewTinyFishFetch(params types.WebSearchProviderParameters) (interfaces.WebFetcher, error) {
	return newTinyFishProvider(params)
}

func newTinyFishProvider(params types.WebSearchProviderParameters) (*TinyFishProvider, error) {
	if err := ValidateTinyFishParameters(params); err != nil {
		return nil, err
	}
	client, err := NewSearchHTTPClient(max(webfetch.PageFetchTimeout(), defaultTinyFishHTTPTimeout), params.ProxyURL)
	if err != nil {
		return nil, err
	}
	// The official endpoints do not redirect. Never forward the API key to a
	// redirect destination.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &TinyFishProvider{
		client:    client,
		searchURL: tinyFishSearchURL,
		fetchURL:  tinyFishFetchURL,
		apiKey:    strings.TrimSpace(params.APIKey),
	}, nil
}

// ValidateTinyFishParameters requires the API key configured on the provider.
func ValidateTinyFishParameters(params types.WebSearchProviderParameters) error {
	if strings.TrimSpace(params.APIKey) == "" {
		return fmt.Errorf("API key is required for TinyFish provider")
	}
	return nil
}

// Name returns the provider identifier.
func (p *TinyFishProvider) Name() string { return "tinyfish" }

// Search queries GET https://api.search.tinyfish.ai.
func (p *TinyFishProvider) Search(
	ctx context.Context, request types.WebSearchRequest,
) ([]*types.WebSearchResult, error) {
	query, maxResults, includeDate := strings.TrimSpace(request.Query), request.MaxResults, request.IncludeDate
	if query == "" {
		return nil, fmt.Errorf("query is empty")
	}
	if maxResults <= 0 {
		maxResults = defaultTinyFishResults
	}
	maxResults = min(maxResults, maxTinyFishResults)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		p.searchURL+"?"+url.Values{"query": {query}}.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	status, body, err := p.do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute TinyFish search: %w", err)
	}
	if status != http.StatusOK {
		return nil, tinyFishHTTPError(status, body)
	}
	var response tinyFishSearchResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("failed to unmarshal TinyFish search response: %w", err)
	}

	results := make([]*types.WebSearchResult, 0, min(maxResults, len(response.Results)))
	for _, item := range response.Results {
		pageURL := strings.TrimSpace(item.URL)
		if pageURL == "" {
			continue
		}
		result := &types.WebSearchResult{
			Title:   strings.TrimSpace(item.Title),
			URL:     pageURL,
			Snippet: strings.TrimSpace(item.Snippet),
			Source:  p.Name(),
			// Dates come as "May 20, 2026" or RFC 3339; keep the text as Brave and SearchApi do.
			Age: strings.TrimSpace(item.Date),
		}
		if includeDate {
			if publishedAt, ok := parseTinyFishDate(item.Date); ok {
				result.PublishedAt = &publishedAt
			}
		}
		results = append(results, result)
		if len(results) == maxResults {
			break
		}
	}
	logger.Infof(ctx, "[WebSearch][TinyFish] returned %d results", len(results))
	return results, nil
}

// Fetch reads one page through POST https://api.fetch.tinyfish.ai and returns Markdown.
func (p *TinyFishProvider) Fetch(ctx context.Context, pageURL string) (*types.WebPage, error) {
	pageURL = strings.TrimSpace(pageURL)
	parsed, err := validateTinyFishFetchURL(pageURL)
	if err != nil {
		return nil, err
	}
	checkTarget := p.checkTarget
	if checkTarget == nil {
		checkTarget = utils.ValidateURLForSSRF
	}
	if err := checkTarget(pageURL); err != nil {
		return nil, &webfetch.FetchError{
			Code: webfetch.ErrorSSRFRejected, Retryable: false,
			Err: fmt.Errorf("URL rejected: %w", err),
		}
	}
	payload, err := json.Marshal(tinyFishFetchRequest{URLs: []string{pageURL}, Format: "markdown"})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.fetchURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	status, body, err := p.do(req)
	if err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return nil, &webfetch.FetchError{
				Code: webfetch.ErrorBodyTooLarge, Retryable: false,
				Err: fmt.Errorf("TinyFish fetch response exceeds %d bytes", maxTinyFishResponseBytes),
			}
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to execute TinyFish fetch: %w", err)
	}
	if status != http.StatusOK {
		return nil, tinyFishFetchStatusError(status, body)
	}
	var response tinyFishFetchResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("failed to unmarshal TinyFish fetch response: %w", err)
	}
	// Fetch answers 200 even when the page could not be read; the reason is in errors[].
	if len(response.Results) == 0 {
		reason := "no content returned"
		if len(response.Errors) > 0 && strings.TrimSpace(response.Errors[0].Error) != "" {
			reason = strings.TrimSpace(response.Errors[0].Error)
		}
		return nil, &webfetch.FetchError{
			Code: webfetch.ErrorHTTPStatus, Retryable: false,
			Err: fmt.Errorf("TinyFish could not fetch the page: %s", trimPartialUTF8(truncateString(reason, 200))),
		}
	}
	page := response.Results[0]
	content := strings.TrimSpace(page.Text)
	if content == "" {
		return nil, &webfetch.FetchError{
			Code: webfetch.ErrorEmptyContent, Retryable: false,
			Err: fmt.Errorf("TinyFish fetch returned empty content"),
		}
	}
	logger.Infof(ctx, "[WebFetch][TinyFish] fetched host=%s → %d chars", parsed.Hostname(), len(content))
	return &types.WebPage{Title: strings.TrimSpace(page.Title), Content: content, Source: p.Name()}, nil
}

func (p *TinyFishProvider) do(req *http.Request) (int, []byte, error) {
	req.Header.Set("X-API-Key", p.apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "WeKnora/1.0")
	req.Header.Set("X-TF-Client-Name", tinyFishClientName)
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readCapped(resp.Body, maxTinyFishResponseBytes)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func validateTinyFishFetchURL(rawURL string) (*url.URL, error) {
	invalid := func(format string, args ...any) error {
		return &webfetch.FetchError{
			Code: webfetch.ErrorInvalidURL, Retryable: false,
			Err: fmt.Errorf(format, args...),
		}
	}
	if rawURL == "" {
		return nil, invalid("url is empty")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, invalid("invalid URL: %v", err)
	}
	if parsed.User != nil {
		return nil, invalid("url must not contain a username or password")
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return nil, invalid("url must be an HTTP or HTTPS URL with a host")
	}
	return parsed, nil
}

// parseTinyFishDate accepts the date forms TinyFish returns ("May 20, 2026", "2026-06-01" or RFC 3339).
func parseTinyFishDate(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.DateOnly, "Jan 2, 2006"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// tinyFishHTTPError reports the status and a bounded preview, never the request or key.
func tinyFishHTTPError(statusCode int, body []byte) error {
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("TinyFish API returned status %d: check the API key", statusCode)
	case http.StatusTooManyRequests:
		return fmt.Errorf("TinyFish API returned status %d: rate limited", statusCode)
	}
	if detail := errorPreviewString(body); detail != "" {
		return fmt.Errorf("TinyFish API returned status %d: %s", statusCode, detail)
	}
	return fmt.Errorf("TinyFish API returned status %d", statusCode)
}

func tinyFishFetchStatusError(statusCode int, body []byte) error {
	code, retryable := webfetch.ErrorHTTPStatus, false
	switch statusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		code = webfetch.ErrorInvalidURL
	case http.StatusUnauthorized, http.StatusForbidden:
		// TinyFish rejected the API key; the target page was never requested.
		return &webfetch.FetchError{Code: webfetch.ErrorProviderAuth, Retryable: false, Err: fmt.Errorf(
			"TinyFish fetch API rejected the configured API key: %w", tinyFishHTTPError(statusCode, body))}
	case http.StatusTooManyRequests:
		code, retryable = webfetch.ErrorHTTP429, true
	default:
		if statusCode >= 500 {
			code, retryable = webfetch.ErrorHTTP5xx, true
		}
	}
	return &webfetch.FetchError{Code: code, Retryable: retryable, Err: tinyFishHTTPError(statusCode, body)}
}

type tinyFishSearchResponse struct {
	Results []struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Snippet string `json:"snippet"`
		Date    string `json:"date"`
	} `json:"results"`
}

type tinyFishFetchRequest struct {
	URLs   []string `json:"urls"`
	Format string   `json:"format"`
}

type tinyFishFetchResponse struct {
	Results []struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Text  string `json:"text"`
	} `json:"results"`
	Errors []struct {
		URL   string `json:"url"`
		Error string `json:"error"`
	} `json:"errors"`
}
