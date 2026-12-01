package searxng

import (
	"testing"

	"magpie/internal/config"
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
			name:   "gitlab_blob_rewrites_to_raw",
			input:  "https://gitlab.com/group/sub/repo/-/blob/main/proxies.txt",
			want:   "https://gitlab.com/group/sub/repo/-/raw/main/proxies.txt",
			wantOK: true,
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
