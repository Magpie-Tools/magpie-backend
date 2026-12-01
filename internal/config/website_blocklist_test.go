package config

import (
	"reflect"
	"testing"
)

func TestNormalizeWebsiteBlacklist(t *testing.T) {
	input := []string{" Example.com ", "http://Example.com/path", "sub.example.com", "https://sub.example.com"}
	want := []string{"example.com", "sub.example.com"}

	got := NormalizeWebsiteBlacklist(input)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeWebsiteBlacklist(%v) = %v, want %v", input, got, want)
	}
}

func TestIsWebsiteBlocked(t *testing.T) {
	updateWebsiteBlocklist([]string{"example.com"})
	defer updateWebsiteBlocklist(nil)

	cases := []struct {
		url      string
		blocked  bool
		testName string
	}{
		{"http://example.com", true, "exact host"},
		{"https://api.example.com/resource", true, "subdomain"},
		{"https://example.net", false, "different domain"},
	}

	for _, tc := range cases {
		if got := IsWebsiteBlocked(tc.url); got != tc.blocked {
			t.Errorf("%s: IsWebsiteBlocked(%q) = %v, want %v", tc.testName, tc.url, got, tc.blocked)
		}
	}
}

func TestNormalizeCanonicalHost(t *testing.T) {
	cases := map[string]string{
		"Example.COM.":         "example.com",
		"my_host.example.com":  "my_host.example.com",
		"bücher.example":       "xn--bcher-kva.example",
		"::ffff:10.0.0.1":      "10.0.0.1",
		"[::FFFF:10.0.0.1]":    "10.0.0.1",
		"2001:0DB8:0000::0001": "2001:db8::1",
	}
	for raw, want := range cases {
		got, err := NormalizeCanonicalHost(raw)
		if err != nil || got != want {
			t.Fatalf("NormalizeCanonicalHost(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "[]", "fe80::1%eth0", "..."} {
		if got, err := NormalizeCanonicalHost(raw); err == nil {
			t.Fatalf("NormalizeCanonicalHost(%q) = %q, want an error", raw, got)
		}
	}
}

func TestWebsiteBlocklistMatchesEquivalentHostSpellings(t *testing.T) {
	set := NewWebsiteBlocklistSet([]string{"10.0.0.1", "bücher.example"})
	for _, target := range []string{
		"http://[::ffff:10.0.0.1]/list.txt",
		"https://xn--bcher-kva.example/list.txt",
		"https://BÜCHER.example./list.txt",
	} {
		if blocked := FindBlockedURLs([]string{target}, set); len(blocked) != 1 {
			t.Fatalf("%s was not matched by the blocklist", target)
		}
	}
}

func TestBlacklistLookupDoesNotParseDNSNamesAsIPs(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() { _, _ = parseIPLiteral("azenv.net") }); allocs != 0 {
		t.Fatalf("parseIPLiteral allocated %.0f times for a DNS name; the checker runs it per judge lookup", allocs)
	}
	for _, literal := range []string{"10.0.0.1", "::ffff:10.0.0.1", "2001:db8::1"} {
		if _, err := parseIPLiteral(literal); err != nil {
			t.Fatalf("parseIPLiteral(%q) = %v", literal, err)
		}
	}
}
