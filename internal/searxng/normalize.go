package searxng

import (
	"net"
	"net/url"
	"path"
	"strings"

	"magpie/internal/config"
	"magpie/internal/support"
)

const maxCandidateURLLength = 2048

// NormalizeCandidateURL canonicalizes a search result URL for plain-HTTP
// scraping and rejects URLs that cannot contain scrapable proxy lists (e.g.
// non-HTTP schemes, binary/media files, social/video platforms, or non-file
// GitHub discussion/issue pages). Common code-host viewer URLs (GitHub blob,
// GitLab blob, Pastebin paste pages) are rewritten to their raw text endpoints.
func NormalizeCandidateURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxCandidateURLLength {
		return "", false
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}

	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if parsed.User != nil {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return "", false
	}

	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	parsed.Scheme = scheme
	if port != "" {
		parsed.Host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		parsed.Host = "[" + host + "]"
	} else {
		parsed.Host = host
	}
	parsed.Fragment = ""

	if isNoiseDomain(host) {
		return "", false
	}
	if hasDisallowedExtension(parsed.Path) {
		return "", false
	}

	if rewritten, ok := rewriteKnownHostURL(parsed, host); ok {
		parsed = rewritten
		host = strings.ToLower(parsed.Hostname())
	} else if isRejectedGitHubPage(host, parsed.Path) {
		return "", false
	}

	if hasDisallowedExtension(parsed.Path) {
		return "", false
	}

	result := parsed.String()
	if len(result) > maxCandidateURLLength {
		return "", false
	}
	return result, true
}

// FilterCandidateURL normalizes raw and enforces Magpie's public-only literal
// guard, regardless of ALLOW_PRIVATE_NETWORK_EGRESS, and the website blocklist,
// so untrusted search results never take a slot for an internal or
// admin-blocked target.
func FilterCandidateURL(raw string) (string, bool) {
	normalized, ok := NormalizeCandidateURL(raw)
	if !ok {
		return "", false
	}
	if _, err := support.ValidatePublicOutboundHTTPLiteral(normalized); err != nil {
		return "", false
	}
	if config.IsWebsiteBlocked(normalized) {
		return "", false
	}
	return normalized, true
}

func rewriteKnownHostURL(parsed *url.URL, host string) (*url.URL, bool) {
	switch host {
	case "github.com", "www.github.com":
		// https://github.com/{owner}/{repo}/blob/{ref}/{file...} -> https://raw.githubusercontent.com/{owner}/{repo}/{ref}/{file...}
		// https://github.com/{owner}/{repo}/raw/{ref}/{file...}  -> https://raw.githubusercontent.com/{owner}/{repo}/{ref}/{file...}
		segments := splitNonEmptyPath(parsed.Path)
		if len(segments) >= 5 && (segments[2] == "blob" || segments[2] == "raw") {
			rawPath := "/" + segments[0] + "/" + segments[1] + "/" + strings.Join(segments[3:], "/")
			clone := *parsed
			clone.Scheme = "https"
			clone.Host = "raw.githubusercontent.com"
			clone.Path = rawPath
			clone.RawPath = ""
			clone.RawQuery = ""
			return &clone, true
		}
	case "gitlab.com", "www.gitlab.com":
		// https://gitlab.com/{group...}/{project}/-/blob/{ref}/{file...} -> /-/raw/{ref}/{file...}
		if idx := strings.Index(parsed.Path, "/-/blob/"); idx > 0 {
			clone := *parsed
			clone.Scheme = "https"
			clone.Host = "gitlab.com"
			clone.Path = parsed.Path[:idx] + "/-/raw/" + parsed.Path[idx+len("/-/blob/"):]
			clone.RawPath = ""
			clone.RawQuery = ""
			return &clone, true
		}
	case "pastebin.com", "www.pastebin.com":
		segments := splitNonEmptyPath(parsed.Path)
		if len(segments) == 1 && isPastebinPasteID(segments[0]) {
			clone := *parsed
			clone.Scheme = "https"
			clone.Host = "pastebin.com"
			clone.Path = "/raw/" + segments[0]
			clone.RawPath = ""
			clone.RawQuery = ""
			return &clone, true
		}
	}
	return nil, false
}

func isRejectedGitHubPage(host, rawPath string) bool {
	if host != "github.com" && host != "www.github.com" {
		return false
	}
	segments := splitNonEmptyPath(rawPath)
	if len(segments) == 0 {
		return true
	}
	switch strings.ToLower(segments[0]) {
	case "topics", "search", "login", "signup", "pricing", "features", "marketplace", "explore", "sponsors", "about", "orgs", "settings":
		return true
	}
	if len(segments) >= 3 {
		switch strings.ToLower(segments[2]) {
		case "issues", "pull", "pulls", "discussions", "actions", "releases", "stargazers", "forks", "watchers", "commits", "commit", "compare", "network", "graphs", "wiki", "security", "packages", "projects", "branches", "tags", "tree":
			return true
		}
	}
	return false
}

func isPastebinPasteID(segment string) bool {
	if len(segment) < 6 || len(segment) > 16 {
		return false
	}
	switch strings.ToLower(segment) {
	case "archive", "trends", "login", "signup", "settings", "messages", "alerts", "search", "pro", "faq", "tools", "doc_api", "scraping", "contact", "dmca", "privacy":
		return false
	}
	for _, r := range segment {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

func splitNonEmptyPath(rawPath string) []string {
	parts := strings.Split(rawPath, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func isNoiseDomain(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	switch host {
	case "youtube.com", "youtu.be", "reddit.com", "twitter.com", "x.com",
		"facebook.com", "instagram.com", "tiktok.com", "linkedin.com",
		"wikipedia.org", "stackoverflow.com", "stackexchange.com",
		"medium.com", "quora.com", "pinterest.com", "twitch.tv",
		"discord.com", "discord.gg", "t.me", "telegram.me",
		"google.com", "bing.com", "duckduckgo.com", "yahoo.com", "baidu.com", "yandex.com",
		"amazon.com", "play.google.com", "apps.apple.com", "npmjs.com", "pypi.org":
		return true
	}
	for _, suffix := range []string{
		".youtube.com", ".reddit.com", ".twitter.com", ".x.com",
		".facebook.com", ".instagram.com", ".tiktok.com", ".linkedin.com",
		".wikipedia.org", ".stackoverflow.com", ".stackexchange.com",
		".medium.com", ".quora.com", ".google.com", ".bing.com", ".duckduckgo.com",
	} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func hasDisallowedExtension(rawPath string) bool {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(rawPath)))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico", ".bmp",
		".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx",
		".zip", ".tar", ".gz", ".tgz", ".bz2", ".xz", ".7z", ".rar",
		".exe", ".msi", ".dmg", ".pkg", ".deb", ".rpm", ".apk", ".iso",
		".mp3", ".mp4", ".avi", ".mov", ".mkv", ".webm", ".wav", ".ogg",
		".woff", ".woff2", ".ttf", ".otf", ".eot", ".css", ".map":
		return true
	default:
		return false
	}
}
