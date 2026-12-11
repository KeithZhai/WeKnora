package web_search

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	webfetch "github.com/Tencent/WeKnora/internal/infrastructure/web_fetch"
	"github.com/Tencent/WeKnora/internal/types"
)

func newTestTinyFish(server *httptest.Server) *TinyFishProvider {
	return &TinyFishProvider{
		client: server.Client(), searchURL: server.URL + "/search", fetchURL: server.URL + "/fetch",
		apiKey: "tf-test", checkTarget: func(string) error { return nil },
	}
}

func TestTinyFishProviderSearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/search" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("X-API-Key"); got != "tf-test" {
			t.Fatalf("X-API-Key = %q", got)
		}
		if r.Header.Get("Authorization") != "" {
			t.Fatal("the key must only travel in X-API-Key")
		}
		if got := r.Header.Get("X-TF-Client-Name"); got != "weknora" {
			t.Fatalf("X-TF-Client-Name = %q", got)
		}
		if got := r.URL.Query().Get("query"); got != "WeKnora" {
			t.Fatalf("query = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"WeKnora","page":0,"total_results":4,"results":[
			{"position":1,"site_name":"example.com","title":"First","url":"https://example.com/1",
				"snippet":"One","date":"2026-10-29T06:57:29Z"},
			{"position":2,"site_name":"dev.to","title":"Second","url":"https://example.com/2",
				"snippet":"Two","date":"May 20, 2026"},
			{"position":3,"title":"Dropped","url":"","snippet":"no url"},
			{"position":4,"title":"Capped","url":"https://example.com/4","snippet":"over the limit"}
		]}`))
	}))
	defer server.Close()

	results, err := newTestTinyFish(server).Search(context.Background(), types.WebSearchRequest{
		Query: " WeKnora ", MaxResults: 2, IncludeDate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
	if results[0].Source != "tinyfish" || results[0].Snippet != "One" || results[0].PublishedAt == nil {
		t.Fatalf("unexpected first result: %+v", results[0])
	}
	if want := time.Date(2026, 10, 29, 6, 57, 29, 0, time.UTC); !results[0].PublishedAt.Equal(want) {
		t.Fatalf("date = %v, want %v", results[0].PublishedAt, want)
	}
	if results[1].Age != "May 20, 2026" || results[1].PublishedAt == nil {
		t.Fatalf("unexpected second result: %+v", results[1])
	}
}

func TestTinyFishProviderSearchClampsAndSkipsDates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rows := make([]string, 0, 12)
		for i := 0; i < 12; i++ {
			row := `{"title":"Hit","url":"https://example.com/` + string(rune('a'+i)) + `","date":"2026-01-02"}`
			rows = append(rows, row)
		}
		_, _ = w.Write([]byte(`{"results":[` + strings.Join(rows, ",") + `]}`))
	}))
	defer server.Close()

	results, err := newTestTinyFish(server).Search(context.Background(), types.WebSearchRequest{
		Query: "q", MaxResults: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != maxTinyFishResults {
		t.Fatalf("len(results) = %d, want %d", len(results), maxTinyFishResults)
	}
	if results[0].PublishedAt != nil {
		t.Fatal("PublishedAt must stay empty unless IncludeDate is set")
	}
}

func TestTinyFishProviderSearchRejectsEmptyQuery(t *testing.T) {
	provider := &TinyFishProvider{client: http.DefaultClient, searchURL: "http://127.0.0.1:1", apiKey: "k"}
	if _, err := provider.Search(context.Background(), types.WebSearchRequest{Query: "  "}); err == nil {
		t.Fatal("expected an error for an empty query")
	}
}

func TestTinyFishProviderSearchHTTPErrorDoesNotLeakKey(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusBadGateway} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"bad"}`))
		}))
		_, err := newTestTinyFish(server).Search(context.Background(), types.WebSearchRequest{Query: "secret query"})
		server.Close()
		if err == nil {
			t.Fatalf("status %d: expected an error", status)
		}
		if strings.Contains(err.Error(), "tf-test") || strings.Contains(err.Error(), "secret query") {
			t.Fatalf("status %d: error leaks the key or query: %v", status, err)
		}
	}
}

func TestTinyFishProviderFetch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/fetch" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("X-API-Key"); got != "tf-test" {
			t.Fatalf("X-API-Key = %q", got)
		}
		if got := r.Header.Get("X-TF-Client-Name"); got != "weknora" {
			t.Fatalf("X-TF-Client-Name = %q", got)
		}
		var request tinyFishFetchRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if len(request.URLs) != 1 || request.URLs[0] != "https://example.com/page" || request.Format != "markdown" {
			t.Fatalf("unexpected request: %+v", request)
		}
		_, _ = w.Write([]byte(`{"results":[{"url":"https://example.com/page","title":" Page ",` +
			`"text":"# Hello\n\nBody","format":"markdown"}],"errors":[]}`))
	}))
	defer server.Close()

	page, err := newTestTinyFish(server).Fetch(context.Background(), " https://example.com/page ")
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Page" || page.Content != "# Hello\n\nBody" || page.Source != "tinyfish" {
		t.Fatalf("unexpected page: %+v", page)
	}
}

func TestTinyFishProviderFetchPerURLError(t *testing.T) {
	// Fetch answers 200 when a page fails; the reason is in errors[].
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[],"errors":[{"url":"https://example.com/x","error":"page_not_found"}]}`))
	}))
	defer server.Close()

	_, err := newTestTinyFish(server).Fetch(context.Background(), "https://example.com/x")
	var fetchErr *webfetch.FetchError
	if !errors.As(err, &fetchErr) || fetchErr.Retryable || !strings.Contains(err.Error(), "page_not_found") {
		t.Fatalf("err = %v", err)
	}
}

func TestTinyFishProviderFetchEmptyContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"url":"https://example.com","text":"  "}],"errors":[]}`))
	}))
	defer server.Close()

	_, err := newTestTinyFish(server).Fetch(context.Background(), "https://example.com")
	var fetchErr *webfetch.FetchError
	if !errors.As(err, &fetchErr) || fetchErr.Code != webfetch.ErrorEmptyContent {
		t.Fatalf("err = %v", err)
	}
}

func TestTinyFishProviderFetchStatus(t *testing.T) {
	cases := []struct {
		status    int
		code      webfetch.ErrorCode
		retryable bool
	}{
		{http.StatusUnauthorized, webfetch.ErrorProviderAuth, false},
		{http.StatusBadRequest, webfetch.ErrorInvalidURL, false},
		{http.StatusTooManyRequests, webfetch.ErrorHTTP429, true},
		{http.StatusServiceUnavailable, webfetch.ErrorHTTP5xx, true},
	}
	for _, tc := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		_, err := newTestTinyFish(server).Fetch(context.Background(), "https://example.com")
		server.Close()
		var fetchErr *webfetch.FetchError
		if !errors.As(err, &fetchErr) || fetchErr.Code != tc.code || fetchErr.Retryable != tc.retryable {
			t.Fatalf("status %d: err = %#v", tc.status, err)
		}
	}
}

func TestTinyFishProviderFetchRejectsBadURLs(t *testing.T) {
	provider := &TinyFishProvider{client: http.DefaultClient, fetchURL: "http://127.0.0.1:1", apiKey: "k"}
	for _, raw := range []string{"", "ftp://example.com", "https://user:pass@example.com", "http://127.0.0.1/admin"} {
		if _, err := provider.Fetch(context.Background(), raw); err == nil {
			t.Fatalf("%q: expected an error", raw)
		}
	}
}

func TestValidateTinyFishParameters(t *testing.T) {
	if err := ValidateTinyFishParameters(types.WebSearchProviderParameters{APIKey: " "}); err == nil {
		t.Fatal("expected a missing-key error")
	}
	provider, err := newTinyFishProvider(types.WebSearchProviderParameters{APIKey: " tf-key "})
	if err != nil {
		t.Fatal(err)
	}
	if provider.apiKey != "tf-key" || provider.searchURL != tinyFishSearchURL || provider.fetchURL != tinyFishFetchURL {
		t.Fatalf("unexpected provider: %+v", provider)
	}
}
