package searxng

import (
	"testing"

	"maglane/internal/config"
)

func TestNormalizeCandidateURL(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{
			name:   "github_blob_rewrites_to_raw",
			input:  "https://github.com/TheSpeedX/PROXY-List/blob/master/http.txt#L10",
			want:   "https://raw.githubusercontent.com/TheSpeedX/PROXY-List/master/http.txt",
			wantOK: true,
		},
		{
			name:   "github_raw_rewrites_to_raw",
			input:  "https://github.com/org/repo/raw/main/lists/socks5.txt",
			want:   "https://raw.githubusercontent.com/org/repo/main/lists/socks5.txt",
			wantOK: true,
		},
		{
			name:   "github_blob_markdown_rejected",
			input:  "https://github.com/org/repo/blob/main/README.md",
			wantOK: false,
		},
		{
			name:   "github_blob_python_rejected",
			input:  "https://github.com/org/repo/blob/main/scraper.py",
			wantOK: false,
		},
		{
			name:   "github_repo_root_rejected_directly",
			input:  "https://github.com/TheSpeedX/PROXY-List",
			wantOK: false,
		},
		{
			name:   "github_profile_rejected",
			input:  "https://github.com/TheSpeedX",
			wantOK: false,
		},
		{
			name:   "github_tree_rejected_directly",
			input:  "https://github.com/org/repo/tree/main/proxies",
			wantOK: false,
		},
		{
			name:   "gist_page_rewrites_to_raw",
			input:  "https://gist.github.com/proxyuser/0123456789abcdef0123456789abcdef",
			want:   "https://gist.githubusercontent.com/proxyuser/0123456789abcdef0123456789abcdef/raw",
			wantOK: true,
		},
		{
			name:   "gist_pinned_raw_unpins_commit_hash",
			input:  "https://gist.github.com/proxyuser/0123456789abcdef0123456789abcdef/raw/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/http.txt",
			want:   "https://gist.githubusercontent.com/proxyuser/0123456789abcdef0123456789abcdef/raw/http.txt",
			wantOK: true,
		},
		{
			name:   "gist_githubusercontent_pinned_raw_unpins",
			input:  "https://gist.githubusercontent.com/proxyuser/0123456789abcdef0123456789abcdef/raw/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/socks5.txt",
			want:   "https://gist.githubusercontent.com/proxyuser/0123456789abcdef0123456789abcdef/raw/socks5.txt",
			wantOK: true,
		},
		{
			name:   "gist_profile_rejected",
			input:  "https://gist.github.com/proxyuser",
			wantOK: false,
		},
		{
			name:   "gist_revisions_rejected",
			input:  "https://gist.github.com/proxyuser/0123456789abcdef0123456789abcdef/revisions",
			wantOK: false,
		},
		{
			name:   "gitlab_blob_rewrites_to_raw",
			input:  "https://gitlab.com/group/sub/repo/-/blob/main/proxies.txt",
			want:   "https://gitlab.com/group/sub/repo/-/raw/main/proxies.txt",
			wantOK: true,
		},
		{
			name:   "gitlab_repo_root_rejected_directly",
			input:  "https://gitlab.com/group/repo",
			wantOK: false,
		},
		{
			name:   "gitlab_tree_rejected_directly",
			input:  "https://gitlab.com/group/repo/-/tree/main/proxies",
			wantOK: false,
		},
		{
			name:   "pastebin_rewrites_to_raw",
			input:  "https://pastebin.com/AbCd1234",
			want:   "https://pastebin.com/raw/AbCd1234",
			wantOK: true,
		},
		{
			name:   "pastebin_reserved_path_not_rewritten_to_raw",
			input:  "https://pastebin.com/archive",
			want:   "https://pastebin.com/archive",
			wantOK: true,
		},
		{
			name:   "canonicalizes_host_and_default_port",
			input:  "HTTPS://Raw.GitHubUserContent.com:443/org/repo/main/list.txt#top",
			want:   "https://raw.githubusercontent.com/org/repo/main/list.txt",
			wantOK: true,
		},
		{
			name:   "rejects_github_issues_and_topics",
			input:  "https://github.com/org/repo/issues/42",
			wantOK: false,
		},
		{
			name:   "rejects_github_topics",
			input:  "https://github.com/topics/proxy-list",
			wantOK: false,
		},
		{
			name:   "rejects_social_noise_domains",
			input:  "https://www.reddit.com/r/proxies/comments/123/free_proxies",
			wantOK: false,
		},
		{
			name:   "rejects_youtube",
			input:  "https://youtube.com/watch?v=abc",
			wantOK: false,
		},
		{
			name:   "rejects_docs_subdomain",
			input:  "https://docs.proxyvendor.example/api/free-proxies",
			wantOK: false,
		},
		{
			name:   "rejects_developer_subdomain",
			input:  "https://developer.proxyvendor.example/guides/socks5",
			wantOK: false,
		},
		{
			name:   "rejects_readthedocs_domain",
			input:  "https://myproxy.readthedocs.io/en/latest/usage.html",
			wantOK: false,
		},
		{
			name:   "rejects_api_docs_path",
			input:  "https://proxyvendor.example/api-docs/v2/proxies",
			wantOK: false,
		},
		{
			name:   "rejects_docs_path",
			input:  "https://proxyvendor.example/docs/http-proxies",
			wantOK: false,
		},
		{
			name:   "rejects_blog_path",
			input:  "https://proxyvendor.example/blog/best-free-proxies-2026",
			wantOK: false,
		},
		{
			name:   "allows_api_proxy_endpoint",
			input:  "https://api.proxyscrape.example/v2/?request=getproxies&protocol=http",
			want:   "https://api.proxyscrape.example/v2/?request=getproxies&protocol=http",
			wantOK: true,
		},
		{
			name:   "allows_php_proxy_list",
			input:  "https://freeproxies.example/list.php?type=socks5",
			want:   "https://freeproxies.example/list.php?type=socks5",
			wantOK: true,
		},
		{
			name:   "allows_raw_txt_under_docs_path",
			input:  "https://example.org/docs/proxies.txt",
			want:   "https://example.org/docs/proxies.txt",
			wantOK: true,
		},
		{
			name:   "rejects_binary_extensions",
			input:  "https://example.org/files/proxies.zip",
			wantOK: false,
		},
		{
			name:   "rejects_embedded_credentials",
			input:  "https://user:pass@example.org/proxies.txt",
			wantOK: false,
		},
		{
			name:   "rejects_non_http_scheme",
			input:  "ftp://example.org/proxies.txt",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NormalizeCandidateURL(tc.input)
			if ok != tc.wantOK {
				t.Fatalf("NormalizeCandidateURL(%q) ok = %v, want %v (got=%q)", tc.input, ok, tc.wantOK, got)
			}
			if got != tc.want {
				t.Fatalf("NormalizeCandidateURL(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestFilterCandidateURL_EnforcesSSRFGuardAndWebsiteBlacklist(t *testing.T) {
	t.Chdir(t.TempDir())
	// Search results stay public-only even when operators allow private egress.
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "true")
	original := config.GetConfig()
	t.Cleanup(func() {
		_ = config.SetConfig(original)
	})

	cfg := original
	cfg.WebsiteBlacklist = []string{"blocked.example.org"}
	if err := config.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	for _, unsafe := range []string{
		"http://127.0.0.1:8080/proxies.txt",
		"http://localhost/proxies.txt",
		"http://10.0.0.5/proxies.txt",
		"http://169.254.169.254/latest/meta-data",
		"http://192.168.1.10/list.txt",
		"https://blocked.example.org/proxies.txt",
		"https://sub.blocked.example.org/proxies.txt",
	} {
		if got, ok := FilterCandidateURL(unsafe); ok {
			t.Fatalf("FilterCandidateURL(%q) accepted disallowed URL %q", unsafe, got)
		}
	}

	got, ok := FilterCandidateURL("https://github.com/org/repo/blob/main/http.txt")
	if !ok || got != "https://raw.githubusercontent.com/org/repo/main/http.txt" {
		t.Fatalf("FilterCandidateURL valid github blob = (%q, %v)", got, ok)
	}
}
