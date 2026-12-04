package searxng

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newRoutedHTTPClient(srv *httptest.Server) *http.Client {
	target, _ := url.Parse(srv.URL)
	base := srv.Client().Transport
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.Header.Set("X-Original-Host", req.URL.Host)
			clone.URL.Scheme = target.Scheme
			clone.URL.Host = target.Host
			return base.RoundTrip(clone)
		}),
	}
}

func TestParseExpandableURL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantOK   bool
		wantKind ExpandTargetKind
		wantURL  string
		wantRef  string
		wantDir  string
	}{
		{
			name:     "github_repo_root",
			input:    "https://github.com/TheSpeedX/PROXY-List?tab=readme-ov-file#top",
			wantOK:   true,
			wantKind: ExpandTargetGitHubRepo,
			wantURL:  "https://github.com/TheSpeedX/PROXY-List",
		},
		{
			name:     "github_tree_folder",
			input:    "https://github.com/org/proxy-repo/tree/main/proxies",
			wantOK:   true,
			wantKind: ExpandTargetGitHubTree,
			wantURL:  "https://github.com/org/proxy-repo/tree/main/proxies",
			wantRef:  "main",
			wantDir:  "proxies",
		},
		{
			name:   "github_blob_not_expandable",
			input:  "https://github.com/org/proxy-repo/blob/main/http.txt",
			wantOK: false,
		},
		{
			name:   "github_issues_not_expandable",
			input:  "https://github.com/org/proxy-repo/issues/1",
			wantOK: false,
		},
		{
			name:     "github_gist",
			input:    "https://gist.github.com/proxyuser/0123456789abcdef0123456789abcdef",
			wantOK:   true,
			wantKind: ExpandTargetGitHubGist,
			wantURL:  "https://gist.github.com/proxyuser/0123456789abcdef0123456789abcdef",
		},
		{
			name:     "gitlab_repo_root",
			input:    "https://gitlab.com/group/sub/proxy-list",
			wantOK:   true,
			wantKind: ExpandTargetGitLabRepo,
			wantURL:  "https://gitlab.com/group/sub/proxy-list",
		},
		{
			name:     "gitlab_tree_folder",
			input:    "https://gitlab.com/group/proxy-list/-/tree/main/proxies",
			wantOK:   true,
			wantKind: ExpandTargetGitLabTree,
			wantURL:  "https://gitlab.com/group/proxy-list/-/tree/main/proxies",
			wantRef:  "main",
			wantDir:  "proxies",
		},
		{
			name:   "gitlab_raw_not_expandable",
			input:  "https://gitlab.com/group/proxy-list/-/raw/main/http.txt",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseExpandableURL(tc.input)
			if ok != tc.wantOK {
				t.Fatalf("ParseExpandableURL(%q) ok = %v, want %v (%+v)", tc.input, ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if got.Kind != tc.wantKind || got.CanonicalURL != tc.wantURL || got.Ref != tc.wantRef || got.Subdir != tc.wantDir {
				t.Fatalf("ParseExpandableURL(%q) = %+v, want kind=%s url=%s ref=%s dir=%s",
					tc.input, got, tc.wantKind, tc.wantURL, tc.wantRef, tc.wantDir)
			}
		})
	}
}

func TestRepoExpander_GitHubRepoWithProxiesFolderSkipsBadgesCountriesAndStats(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/free-proxies/contents":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"name":"README.md","path":"README.md","type":"file","size":1200,"url":"https://api.github.com/repos/org/free-proxies/contents/README.md?ref=main","download_url":"https://raw.githubusercontent.com/org/free-proxies/main/README.md"},
				{"name":"proxies","path":"proxies","type":"dir","url":"https://api.github.com/repos/org/free-proxies/contents/proxies?ref=main","html_url":"https://github.com/org/free-proxies/tree/main/proxies"}
			]`))
		case "/repos/org/free-proxies/git/trees/main":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"tree": [
					{"path":"README.md","type":"blob","size":1200},
					{"path":"requirements.txt","type":"blob","size":150},
					{"path":"proxies/badges/http.svg","type":"blob","size":500},
					{"path":"proxies/countries/US.txt","type":"blob","size":900},
					{"path":"proxies/countries/DE.txt","type":"blob","size":800},
					{"path":"proxies/all.txt","type":"blob","size":20480},
					{"path":"proxies/http.txt","type":"blob","size":10240},
					{"path":"proxies/proxies.csv","type":"blob","size":15000},
					{"path":"proxies/proxies.json","type":"blob","size":18000},
					{"path":"proxies/socks4.txt","type":"blob","size":4096},
					{"path":"proxies/socks5.txt","type":"blob","size":5120},
					{"path":"proxies/stats.json","type":"blob","size":256}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exp := NewRepoExpander(RepoExpanderOptions{
		HTTPClient: newRoutedHTTPClient(srv),
	})
	exp.validateURL = nil

	target, ok := ParseExpandableURL("https://github.com/org/free-proxies")
	if !ok {
		t.Fatal("expected GitHub repo URL to be expandable")
	}

	res, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("Expand failed: %v", err)
	}
	want := []string{
		"https://raw.githubusercontent.com/org/free-proxies/main/proxies/all.txt",
		"https://raw.githubusercontent.com/org/free-proxies/main/proxies/http.txt",
		"https://raw.githubusercontent.com/org/free-proxies/main/proxies/socks4.txt",
		"https://raw.githubusercontent.com/org/free-proxies/main/proxies/socks5.txt",
		"https://raw.githubusercontent.com/org/free-proxies/main/proxies/proxies.csv",
		"https://raw.githubusercontent.com/org/free-proxies/main/proxies/proxies.json",
	}
	if !slices.Equal(res.URLs, want) {
		t.Fatalf("expanded URLs = %v, want %v", res.URLs, want)
	}
}

func TestRepoExpander_GitHubTreeFolder(t *testing.T) {
	var treeCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/org/repo/contents/proxies" && r.URL.Query().Get("ref") == "master" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"name":"badges","path":"proxies/badges","type":"dir"},
				{"name":"countries","path":"proxies/countries","type":"dir"},
				{"name":"all.txt","path":"proxies/all.txt","type":"file","size":1024,"download_url":"https://raw.githubusercontent.com/org/repo/master/proxies/all.txt"},
				{"name":"http.txt","path":"proxies/http.txt","type":"file","size":1024,"download_url":"https://raw.githubusercontent.com/org/repo/master/proxies/http.txt"},
				{"name":"stats.json","path":"proxies/stats.json","type":"file","size":128,"download_url":"https://raw.githubusercontent.com/org/repo/master/proxies/stats.json"}
			]`))
			return
		}
		if strings.Contains(r.URL.Path, "/git/trees/") {
			treeCalled = true
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	exp := NewRepoExpander(RepoExpanderOptions{HTTPClient: newRoutedHTTPClient(srv)})
	exp.validateURL = nil

	target, _ := ParseExpandableURL("https://github.com/org/repo/tree/master/proxies")
	res, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("Expand failed: %v", err)
	}
	if treeCalled {
		t.Fatal("should not call recursive tree when folder has no promising subdirectories")
	}
	want := []string{
		"https://raw.githubusercontent.com/org/repo/master/proxies/all.txt",
		"https://raw.githubusercontent.com/org/repo/master/proxies/http.txt",
	}
	if !slices.Equal(res.URLs, want) {
		t.Fatalf("expanded URLs = %v, want %v", res.URLs, want)
	}
}

func TestRepoExpander_GitHubRateLimitFallsBackToREADME(t *testing.T) {
	var apiHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Original-Host") == "api.github.com" {
			apiHits++
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "9999999999")
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		if r.URL.Path == "/org/proxy-repo/main/README.md" {
			_, _ = w.Write([]byte(`
				# Free Proxies
				- HTTP: https://raw.githubusercontent.com/org/proxy-repo/main/proxies/http.txt
				- SOCKS5: https://github.com/org/proxy-repo/blob/main/proxies/socks5.txt
				- Stats: https://raw.githubusercontent.com/org/proxy-repo/main/proxies/stats.json
				- Other repo ignored: https://raw.githubusercontent.com/someone/else/main/http.txt
			`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	exp := NewRepoExpander(RepoExpanderOptions{
		HTTPClient: newRoutedHTTPClient(srv),
		Now:        func() time.Time { return now },
	})
	exp.validateURL = nil

	target, _ := ParseExpandableURL("https://github.com/org/proxy-repo")
	res, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("Expand failed: %v", err)
	}
	want := []string{
		"https://raw.githubusercontent.com/org/proxy-repo/main/proxies/http.txt",
		"https://raw.githubusercontent.com/org/proxy-repo/main/proxies/socks5.txt",
	}
	if !slices.Equal(res.URLs, want) {
		t.Fatalf("README fallback URLs = %v, want %v", res.URLs, want)
	}
	if apiHits != 1 {
		t.Fatalf("apiHits = %d, want 1", apiHits)
	}

	// Second call while still rate-limited must skip api.github.com completely.
	res2, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("second Expand failed: %v", err)
	}
	if !slices.Equal(res2.URLs, want) {
		t.Fatalf("second README fallback URLs = %v, want %v", res2.URLs, want)
	}
	if apiHits != 1 {
		t.Fatalf("apiHits after rate-limit backoff = %d, want still 1", apiHits)
	}
}

func TestRepoExpander_GitHubGistMultiFileAndRateLimitFallback(t *testing.T) {
	gistID := "0123456789abcdef0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gists/"+gistID {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"owner": {"login": "proxyuser"},
				"files": {
					"http.txt": {"filename": "http.txt", "size": 512},
					"socks5.txt": {"filename": "socks5.txt", "size": 512},
					"README.md": {"filename": "README.md", "size": 256},
					"stats.json": {"filename": "stats.json", "size": 64}
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	exp := NewRepoExpander(RepoExpanderOptions{HTTPClient: newRoutedHTTPClient(srv)})
	exp.validateURL = nil

	target, _ := ParseExpandableURL("https://gist.github.com/proxyuser/" + gistID)
	res, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("Expand gist failed: %v", err)
	}
	want := []string{
		"https://gist.githubusercontent.com/proxyuser/" + gistID + "/raw/http.txt",
		"https://gist.githubusercontent.com/proxyuser/" + gistID + "/raw/socks5.txt",
	}
	if !slices.Equal(res.URLs, want) {
		t.Fatalf("gist expanded URLs = %v, want %v", res.URLs, want)
	}
}

func TestRepoExpander_GitLabRepoExpansion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RawPath {
		case "/api/v4/projects/group%2Fproxies":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case "/api/v4/projects/group%2Fproxies/repository/tree":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"path":"proxies/http.txt","type":"blob"},
				{"path":"proxies/socks5.txt","type":"blob"},
				{"path":"proxies/countries/US.txt","type":"blob"},
				{"path":"README.md","type":"blob"}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exp := NewRepoExpander(RepoExpanderOptions{HTTPClient: newRoutedHTTPClient(srv)})
	exp.validateURL = nil

	target, _ := ParseExpandableURL("https://gitlab.com/group/proxies")
	res, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("Expand gitlab failed: %v", err)
	}
	want := []string{
		"https://gitlab.com/group/proxies/-/raw/main/proxies/http.txt",
		"https://gitlab.com/group/proxies/-/raw/main/proxies/socks5.txt",
	}
	if !slices.Equal(res.URLs, want) {
		t.Fatalf("gitlab expanded URLs = %v, want %v", res.URLs, want)
	}
}

func TestRepoExpander_TreeCallRateLimitTriggersREADMEFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/org/repo/contents":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"name":"proxies","path":"proxies","type":"dir","url":"https://api.github.com/repos/org/repo/contents/proxies?ref=main"}
			]`))
		case r.URL.Path == "/repos/org/repo/git/trees/main":
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
		case r.URL.Path == "/org/repo/main/README.md":
			_, _ = w.Write([]byte("List: https://raw.githubusercontent.com/org/repo/main/proxies/all.txt"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exp := NewRepoExpander(RepoExpanderOptions{HTTPClient: newRoutedHTTPClient(srv)})
	exp.validateURL = nil

	target, _ := ParseExpandableURL("https://github.com/org/repo")
	res, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("Expand failed: %v", err)
	}
	want := []string{"https://raw.githubusercontent.com/org/repo/main/proxies/all.txt"}
	if !slices.Equal(res.URLs, want) {
		t.Fatalf("fallback URLs = %v, want %v", res.URLs, want)
	}
}

func TestRepoExpander_SkipsTreeCallWhenOnlySkippedSubdirsExist(t *testing.T) {
	var treeCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/org/code-only/contents" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"name":"src","path":"src","type":"dir","url":"https://api.github.com/repos/org/code-only/contents/src?ref=main"},
				{"name":".github","path":".github","type":"dir"},
				{"name":"README.md","path":"README.md","type":"file","size":100}
			]`))
			return
		}
		if strings.Contains(r.URL.Path, "/git/trees/") {
			treeCalled = true
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	exp := NewRepoExpander(RepoExpanderOptions{HTTPClient: newRoutedHTTPClient(srv)})
	exp.validateURL = nil

	target, _ := ParseExpandableURL("https://github.com/org/code-only")
	res, err := exp.Expand(context.Background(), target)
	if err != nil {
		t.Fatalf("Expand failed: %v", err)
	}
	if len(res.URLs) != 0 {
		t.Fatalf("expected 0 URLs, got %v", res.URLs)
	}
	if treeCalled {
		t.Fatal("should not call recursive tree when only skipped directories exist")
	}
}

func TestRepoExpander_EnforcesStrictPublicEgressEvenWithPrivateOverride(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "true")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	exp := NewRepoExpander(RepoExpanderOptions{
		GitHubAPIBase: srv.URL,
		GitHubRawBase: srv.URL,
	})
	target := ExpandTarget{
		Kind:         ExpandTargetGitHubRepo,
		CanonicalURL: "https://github.com/org/repo",
		Owner:        "org",
		Repo:         "repo",
	}
	res, err := exp.Expand(context.Background(), target)
	if err == nil || len(res.URLs) != 0 {
		t.Fatalf("expected strict-public rejection for loopback GitHubAPIBase, got res=%+v err=%v", res, err)
	}
}

func TestRepoExpander_TargetGitHubTokenOverridesEnvAndResetsRateLimit(t *testing.T) {
	t.Setenv("SEARXNG_GITHUB_TOKEN", "env-token")

	var authHeaders []string
	var nonGitHubAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		if origHost != "api.github.com" {
			if got := r.Header.Get("Authorization"); got != "" {
				nonGitHubAuth = got
			}
			if r.URL.Path == "/org/repo/main/README.md" {
				_, _ = w.Write([]byte("https://raw.githubusercontent.com/org/repo/main/http.txt"))
				return
			}
			if r.URL.RawPath == "/api/v4/projects/group%2Fproxies" {
				_, _ = w.Write([]byte(`{"default_branch":"main"}`))
				return
			}
			if r.URL.RawPath == "/api/v4/projects/group%2Fproxies/repository/tree" {
				_, _ = w.Write([]byte(`[{"path":"http.txt","type":"blob"}]`))
				return
			}
			http.NotFound(w, r)
			return
		}

		auth := r.Header.Get("Authorization")
		authHeaders = append(authHeaders, auth)

		// Rate-limit the env token, succeed for the settings override token.
		if auth == "Bearer env-token" {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "9999999999")
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		if r.URL.Path == "/repos/org/repo/contents" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"name":"http.txt","path":"http.txt","type":"file","size":512,"download_url":"https://raw.githubusercontent.com/org/repo/main/http.txt"}
			]`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	exp := NewRepoExpander(RepoExpanderOptions{
		HTTPClient: newRoutedHTTPClient(srv),
		Now:        func() time.Time { return now },
	})
	exp.validateURL = nil

	// 1. Blank target token falls back to SEARXNG_GITHUB_TOKEN and records rate limit for it.
	ghTarget, _ := ParseExpandableURL("https://github.com/org/repo")
	res1, err := exp.Expand(context.Background(), ghTarget)
	if err != nil {
		t.Fatalf("Expand with env fallback failed: %v", err)
	}
	if !slices.Equal(res1.URLs, []string{"https://raw.githubusercontent.com/org/repo/main/http.txt"}) {
		t.Fatalf("unexpected README fallback URLs: %v", res1.URLs)
	}

	// 2. Setting a new token on the target bypasses the previous token's backoff
	// immediately and sends the new Bearer header to api.github.com.
	ghTarget.GitHubToken = "  settings-token  "
	res2, err := exp.Expand(context.Background(), ghTarget)
	if err != nil {
		t.Fatalf("Expand with settings token failed: %v", err)
	}
	if !slices.Equal(res2.URLs, []string{"https://raw.githubusercontent.com/org/repo/main/http.txt"}) {
		t.Fatalf("unexpected API URLs with settings token: %v", res2.URLs)
	}

	// 3. GitLab requests must never receive the GitHub Authorization header.
	glTarget, _ := ParseExpandableURL("https://gitlab.com/group/proxies")
	glTarget.GitHubToken = "settings-token"
	if _, err := exp.Expand(context.Background(), glTarget); err != nil {
		t.Fatalf("Expand GitLab failed: %v", err)
	}

	wantAuth := []string{"Bearer env-token", "Bearer settings-token"}
	if !slices.Equal(authHeaders, wantAuth) {
		t.Fatalf("GitHub API Authorization headers = %v, want %v", authHeaders, wantAuth)
	}
	if nonGitHubAuth != "" {
		t.Fatalf("non-GitHub host received Authorization header: %q", nonGitHubAuth)
	}
}
