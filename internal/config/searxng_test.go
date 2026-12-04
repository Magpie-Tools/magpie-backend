package config

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestSearXNGDefaultsAndValidation(t *testing.T) {
	cfg := SearXNGPluginConfig{}
	normalizeSearXNG(&cfg)
	if cfg.Enabled {
		t.Fatal("default config must be disabled")
	}
	if cfg.TimeRange != DefaultSearXNGTimeRange ||
		cfg.IntervalMinutes != DefaultSearXNGIntervalMinutes ||
		cfg.PagesPerQuery != DefaultSearXNGPagesPerQuery ||
		cfg.MaxActiveSources != DefaultSearXNGMaxActiveSources ||
		cfg.MaxNewSourcesPerRun != DefaultSearXNGMaxNewSourcesPerRun ||
		cfg.PruneEmptyFailures != DefaultSearXNGPruneEmptyFailures ||
		cfg.PruneAfterHours != DefaultSearXNGPruneAfterHours ||
		cfg.CooldownHours != DefaultSearXNGCooldownHours ||
		cfg.RequestTimeoutMS != DefaultSearXNGRequestTimeoutMS ||
		!slices.Equal(cfg.Queries, DefaultSearXNGQueries()) {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("normalized default config failed validation: %v", err)
	}

	// Embedded default_settings.json must stay aligned with Go defaults.
	var embedded Config
	if err := json.Unmarshal(defaultConfig, &embedded); err != nil {
		t.Fatalf("unmarshal default_settings.json: %v", err)
	}
	if embedded.Plugins.SearXNG.TimeRange != DefaultSearXNGTimeRange ||
		embedded.Plugins.SearXNG.PagesPerQuery != DefaultSearXNGPagesPerQuery ||
		embedded.Plugins.SearXNG.RespectRobots != DefaultSearXNGRespectRobots ||
		embedded.Plugins.SearXNG.GitHubToken != "" ||
		!slices.Equal(embedded.Plugins.SearXNG.Queries, DefaultSearXNGQueries()) {
		t.Fatalf("default_settings.json searxng defaults drift from Go defaults: %+v", embedded.Plugins.SearXNG)
	}

	// Legacy payloads without respect_robots_txt must default it to true,
	// while explicit false values must be preserved.
	var legacyMissing Config
	legacyRaw := []byte(`{"plugins":{"searxng":{"enabled":true,"base_url":"http://searxng:8080"}}}`)
	if err := json.Unmarshal(legacyRaw, &legacyMissing); err != nil {
		t.Fatal(err)
	}
	applyLegacyDefaults(legacyRaw, &legacyMissing)
	if !legacyMissing.Plugins.SearXNG.RespectRobots {
		t.Fatal("missing respect_robots_txt in legacy config should default to true")
	}

	var explicitFalse Config
	falseRaw := []byte(`{"plugins":{"searxng":{"enabled":true,"base_url":"http://searxng:8080","respect_robots_txt":false}}}`)
	if err := json.Unmarshal(falseRaw, &explicitFalse); err != nil {
		t.Fatal(err)
	}
	applyLegacyDefaults(falseRaw, &explicitFalse)
	if explicitFalse.Plugins.SearXNG.RespectRobots {
		t.Fatal("explicit respect_robots_txt=false was overwritten by legacy defaults")
	}

	// Zero-value config (e.g., from an older settings payload) must validate when disabled.
	if err := (SearXNGPluginConfig{}).Validate(); err != nil {
		t.Fatalf("zero-value disabled config failed validation: %v", err)
	}

	validEnabled := SearXNGPluginConfig{
		Enabled:             true,
		BaseURL:             "http://searxng:8080/",
		TargetWorkspaceID:   7,
		Queries:             []string{"proxy list txt"},
		Engines:             []string{"DuckDuckGo", "github"},
		TimeRange:           "week",
		PagesPerQuery:       2,
		IntervalMinutes:     60,
		MaxActiveSources:    50,
		MaxNewSourcesPerRun: 10,
		PruneEmptyFailures:  3,
		PruneAfterHours:     24,
		CooldownHours:       72,
		AutoTagIDs:          []uint64{4, 4, 9},
		RequestTimeoutMS:    10000,
		GitHubToken:         "  github_pat_example_123  ",
	}
	if err := validEnabled.Validate(); err != nil {
		t.Fatalf("valid enabled config rejected: %v", err)
	}
	normalizeSearXNG(&validEnabled)
	if validEnabled.BaseURL != "http://searxng:8080" {
		t.Fatalf("BaseURL not trimmed: %q", validEnabled.BaseURL)
	}
	if validEnabled.GitHubToken != "github_pat_example_123" {
		t.Fatalf("GitHubToken not trimmed: %q", validEnabled.GitHubToken)
	}
	if len(validEnabled.AutoTagIDs) != 2 || validEnabled.Engines[0] != "duckduckgo" {
		t.Fatalf("unexpected normalization: tags=%v engines=%v", validEnabled.AutoTagIDs, validEnabled.Engines)
	}

	// Localhost and private RFC1918 SearXNG endpoints are explicitly permitted.
	for _, base := range []string{
		"http://127.0.0.1:8080",
		"http://localhost:8080",
		"http://10.0.0.5:8080",
		"http://172.18.0.4:8080",
		"http://192.168.1.20:8080",
		"https://search.example.test/searxng",
	} {
		if err := ValidateSearXNGBaseURL(base); err != nil {
			t.Fatalf("ValidateSearXNGBaseURL(%q) unexpectedly failed: %v", base, err)
		}
	}

	// Disallowed base URLs must be rejected even when disabled.
	for _, badBase := range []string{
		"ftp://searxng:8080",
		"http://user:pass@searxng:8080",
		"http://searxng:8080/search?q=test",
		"http://169.254.169.254/latest/meta-data",
		"http://[fe80::1]:8080",
		"http://0.0.0.0:8080",
		"http://224.0.0.1:8080",
		"not-a-url",
	} {
		if err := ValidateSearXNGBaseURL(badBase); err == nil {
			t.Fatalf("ValidateSearXNGBaseURL(%q) accepted unsafe URL", badBase)
		}
	}

	baseValid := func() SearXNGPluginConfig {
		return SearXNGPluginConfig{
			Enabled:             true,
			BaseURL:             "http://searxng:8080",
			TargetWorkspaceID:   1,
			Queries:             []string{"proxy list"},
			TimeRange:           "week",
			PagesPerQuery:       1,
			IntervalMinutes:     60,
			MaxActiveSources:    100,
			MaxNewSourcesPerRun: 20,
			PruneEmptyFailures:  3,
			PruneAfterHours:     48,
			CooldownHours:       168,
			RequestTimeoutMS:    15000,
		}
	}

	invalidCases := []struct {
		name   string
		mutate func(*SearXNGPluginConfig)
	}{
		{"missing_base_url", func(c *SearXNGPluginConfig) { c.BaseURL = "" }},
		{"missing_workspace", func(c *SearXNGPluginConfig) { c.TargetWorkspaceID = 0 }},
		{"missing_queries", func(c *SearXNGPluginConfig) { c.Queries = []string{"   "} }},
		{"too_many_queries", func(c *SearXNGPluginConfig) { c.Queries = make([]string, maxSearXNGQueries+1) }},
		{"query_too_long", func(c *SearXNGPluginConfig) { c.Queries = []string{strings.Repeat("a", maxSearXNGQueryLength+1)} }},
		{"invalid_time_range", func(c *SearXNGPluginConfig) { c.TimeRange = "decade" }},
		{"zero_pages", func(c *SearXNGPluginConfig) { c.PagesPerQuery = 0 }},
		{"too_many_pages", func(c *SearXNGPluginConfig) { c.PagesPerQuery = maxSearXNGPagesPerQuery + 1 }},
		{"interval_too_short", func(c *SearXNGPluginConfig) { c.IntervalMinutes = 5 }},
		{"interval_too_long", func(c *SearXNGPluginConfig) { c.IntervalMinutes = maxSearXNGIntervalMinutes + 1 }},
		{"zero_max_active", func(c *SearXNGPluginConfig) { c.MaxActiveSources = 0 }},
		{"too_many_active", func(c *SearXNGPluginConfig) { c.MaxActiveSources = maxSearXNGActiveSources + 1 }},
		{"zero_max_new", func(c *SearXNGPluginConfig) { c.MaxNewSourcesPerRun = 0 }},
		{"too_many_new", func(c *SearXNGPluginConfig) { c.MaxNewSourcesPerRun = maxSearXNGNewSourcesPerRun + 1 }},
		{"zero_prune_failures", func(c *SearXNGPluginConfig) { c.PruneEmptyFailures = 0 }},
		{"zero_prune_hours", func(c *SearXNGPluginConfig) { c.PruneAfterHours = 0 }},
		{"zero_cooldown", func(c *SearXNGPluginConfig) { c.CooldownHours = 0 }},
		{"timeout_too_low", func(c *SearXNGPluginConfig) { c.RequestTimeoutMS = 500 }},
		{"timeout_too_high", func(c *SearXNGPluginConfig) { c.RequestTimeoutMS = maxSearXNGRequestTimeoutMS + 1 }},
		{"invalid_engine_char", func(c *SearXNGPluginConfig) { c.Engines = []string{"google;drop"} }},
		{"zero_auto_tag", func(c *SearXNGPluginConfig) { c.AutoTagIDs = []uint64{0} }},
		{"github_token_too_long", func(c *SearXNGPluginConfig) { c.GitHubToken = strings.Repeat("a", maxSearXNGGitHubTokenLength+1) }},
		{"github_token_newline", func(c *SearXNGPluginConfig) { c.GitHubToken = "ghp_abc\r\nX-Injected: 1" }},
		{"github_token_space", func(c *SearXNGPluginConfig) { c.GitHubToken = "ghp_abc def" }},
		{"github_token_control_char", func(c *SearXNGPluginConfig) { c.GitHubToken = "ghp_abc\x00def" }},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			c := baseValid()
			tc.mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatalf("expected invalid config %q to fail validation", tc.name)
			}
		})
	}
}

func TestBlockedSearXNGAddrReason(t *testing.T) {
	for _, blocked := range []string{"169.254.169.254", "0.0.0.0", "255.255.255.255", "224.0.0.1", "::", "fe80::1", "ff02::1"} {
		addr := netip.MustParseAddr(blocked)
		if _, ok := BlockedSearXNGAddrReason(addr); !ok {
			t.Fatalf("expected %s to be blocked", blocked)
		}
	}
	for _, allowed := range []string{"127.0.0.1", "::1", "10.0.0.2", "172.17.0.3", "192.168.1.5", "93.184.216.34"} {
		addr := netip.MustParseAddr(allowed)
		if reason, ok := BlockedSearXNGAddrReason(addr); ok {
			t.Fatalf("expected %s to be allowed, got blocked (%s)", allowed, reason)
		}
	}
}
