package searxng

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

type stubResolver struct {
	ips []netip.Addr
	err error
}

func (r stubResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	return r.ips, r.err
}

func TestClientSearch_ParsesJSONAndBuildsParameters(t *testing.T) {
	var capturedPath, capturedQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{
			"query": "proxy list",
			"number_of_results": 2,
			"results": [
				{"url": "https://raw.githubusercontent.com/org/repo/main/http.txt", "title": "HTTP proxies", "score": 2.5},
				{"url": "https://example.org/proxies.txt", "title": "More proxies", "score": 1.0}
			]
		}`))
	}))
	defer srv.Close()

	client := NewClient()
	resp, err := client.Search(context.Background(), SearchRequest{
		BaseURL:   srv.URL + "/",
		Query:     "proxy list",
		Engines:   []string{"DuckDuckGo", "github", "duckduckgo"},
		TimeRange: "week",
		Page:      2,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if capturedPath != "/search" {
		t.Fatalf("path = %q, want /search", capturedPath)
	}
	for _, want := range []string{"format=json", "pageno=2", "q=proxy+list", "engines=duckduckgo%2Cgithub", "time_range=week"} {
		if !strings.Contains(capturedQuery, want) {
			t.Fatalf("raw query %q missing %q", capturedQuery, want)
		}
	}
	if len(resp.Results) != 2 || resp.Results[0].URL != "https://raw.githubusercontent.com/org/repo/main/http.txt" {
		t.Fatalf("unexpected parsed results: %+v", resp.Results)
	}
}

func TestClientSearch_ActionableErrorsForHTMLAnd403(t *testing.T) {
	t.Run("403_json_disabled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Forbidden", http.StatusForbidden)
		}))
		defer srv.Close()

		_, err := NewClient().Search(context.Background(), SearchRequest{BaseURL: srv.URL, Query: "proxies"})
		if !errors.Is(err, ErrJSONFormatDisabled) {
			t.Fatalf("err = %v, want ErrJSONFormatDisabled", err)
		}
	})

	t.Run("html_response_json_disabled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><body>SearXNG</body></html>"))
		}))
		defer srv.Close()

		_, err := NewClient().Search(context.Background(), SearchRequest{BaseURL: srv.URL, Query: "proxies"})
		if !errors.Is(err, ErrJSONFormatDisabled) {
			t.Fatalf("err = %v, want ErrJSONFormatDisabled", err)
		}
	})
}

func TestClientSearch_RefusesRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer srv.Close()

	_, err := NewClient().Search(context.Background(), SearchRequest{BaseURL: srv.URL, Query: "proxies"})
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect refusal error, got %v", err)
	}
}

func TestClientSearch_BlocksMetadataAddressAtDialTime(t *testing.T) {
	client := &Client{
		resolver: stubResolver{ips: []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
	}
	_, err := client.Search(context.Background(), SearchRequest{
		BaseURL: "http://metadata.internal:8080",
		Query:   "proxies",
	})
	if !errors.Is(err, ErrDisallowedEndpoint) {
		t.Fatalf("err = %v, want ErrDisallowedEndpoint", err)
	}
}

func TestClientSearch_EnforcesResponseBodyLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		chunk := strings.Repeat("a", 64*1024)
		for written := 0; written <= maxSearXNGResponseBytes+1024; written += len(chunk) {
			_, _ = w.Write([]byte(chunk))
		}
	}))
	defer srv.Close()

	_, err := NewClient().Search(context.Background(), SearchRequest{BaseURL: srv.URL, Query: "proxies"})
	if err == nil {
		t.Fatal("expected oversized response error")
	}
}
