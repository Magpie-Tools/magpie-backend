package searxng

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPProber_AcceptsValidListsAndHTMLTables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			http.NotFound(w, r)
		case "/plain.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("45.10.20.1:8080\n45.10.20.2:3128\n45.10.20.3:1080\n"))
		case "/table.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><table>
				<tr><td>91.198.174.1</td><td>8080</td></tr>
				<tr><td>91.198.174.2</td><td>3128</td></tr>
				<tr><td>91.198.174.3</td><td>1080</td></tr>
			</table></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prober := NewHTTPProber(HTTPProberOptions{
		HTTPClient: newRoutedHTTPClient(srv),
	})
	prober.validateURL = nil

	for _, path := range []string{"/plain.txt", "/table.html"} {
		res := prober.Probe(context.Background(), ProbeRequest{
			URL:           "https://proxies.example.org" + path,
			Timeout:       5 * time.Second,
			RespectRobots: true,
		})
		if !res.Accepted || res.UniqueIPs < 3 {
			t.Fatalf("Probe(%s) = %+v, want accepted with >=3 unique IPs", path, res)
		}
	}
}

func TestHTTPProber_RejectsDocsFakeExamplesPrivateIPsAndBinary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			_, _ = w.Write([]byte("User-agent: *\nDisallow: /disallowed/\n"))
		case "/docs":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><h1>Proxy API Docs</h1>
				<p>Example: curl -x http://192.0.2.10:8080 https://example.com</p>
				<p>Local: 127.0.0.1:8080, 10.0.0.1:3128, 192.168.1.5:1080</p>
				<p>Test: 198.51.100.4:8080 and 203.0.113.9:8080</p>
			</body></html>`))
		case "/single-ip-multi-port":
			_, _ = w.Write([]byte("HTTP: 45.10.20.1:8080\nHTTPS: 45.10.20.1:8443\nSOCKS5: 45.10.20.1:1080\n"))
		case "/stats.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total":8123,"http":4200,"socks5":1900}`))
		case "/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0x00, 0x01, 0x02, 0x03})
		case "/image":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("45.10.20.1:8080\n45.10.20.2:8080\n45.10.20.3:8080\n"))
		case "/disallowed/http.txt":
			_, _ = w.Write([]byte("45.10.20.1:8080\n45.10.20.2:8080\n45.10.20.3:8080\n"))
		case "/missing":
			http.NotFound(w, r)
		case "/ratelimited":
			http.Error(w, "slow down", http.StatusTooManyRequests)
		case "/servererr":
			http.Error(w, "oops", http.StatusBadGateway)
		}
	}))
	defer srv.Close()

	prober := NewHTTPProber(HTTPProberOptions{
		HTTPClient: newRoutedHTTPClient(srv),
	})
	prober.validateURL = nil

	cases := []struct {
		path          string
		wantReason    string
		wantTransient bool
	}{
		{"/docs", "probe_no_proxies", false},
		{"/single-ip-multi-port", "probe_no_proxies", false},
		{"/stats.json", "probe_no_proxies", false},
		{"/binary", "probe_binary_body", false},
		{"/image", "probe_disallowed_content_type", false},
		{"/disallowed/http.txt", "probe_robots_blocked", false},
		{"/missing", "probe_http_404", false},
		{"/ratelimited", "probe_rate_limited", true},
		{"/servererr", "probe_http_502", true},
	}

	for _, tc := range cases {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			res := prober.Probe(context.Background(), ProbeRequest{
				URL:           "https://site.example.org" + tc.path,
				Timeout:       5 * time.Second,
				RespectRobots: true,
			})
			if res.Accepted {
				t.Fatalf("Probe(%s) unexpectedly accepted: %+v", tc.path, res)
			}
			if res.RejectReason != tc.wantReason || res.Transient != tc.wantTransient {
				t.Fatalf("Probe(%s) = (reason=%q transient=%v), want (%q, %v)",
					tc.path, res.RejectReason, res.Transient, tc.wantReason, tc.wantTransient)
			}
		})
	}

	// Disabling RespectRobots must allow a disallowed path without checking robots.txt.
	res := prober.Probe(context.Background(), ProbeRequest{
		URL:           "https://site.example.org/disallowed/http.txt",
		Timeout:       5 * time.Second,
		RespectRobots: false,
	})
	if !res.Accepted {
		t.Fatalf("Probe with RespectRobots=false = %+v, want accepted", res)
	}
}

func TestHTTPProber_EnforcesStrictPublicEgressEvenWithPrivateOverride(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "true")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("45.10.20.1:8080\n45.10.20.2:8080\n45.10.20.3:8080\n"))
	}))
	defer srv.Close()

	prober := NewHTTPProber()
	res := prober.Probe(context.Background(), ProbeRequest{
		URL:           srv.URL + "/proxies.txt",
		Timeout:       5 * time.Second,
		RespectRobots: false,
	})
	if res.Accepted || res.RejectReason != "probe_unsafe_target" {
		t.Fatalf("strict-public probe of loopback = %+v, want rejected probe_unsafe_target", res)
	}
}

func TestHTTPProber_HandlesLargeProxyListWithinPrefixLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		// Write > 1 MiB of proxies while prober caps read at 64 KiB.
		line := "45.10.20.1:8080\n45.10.20.2:8080\n45.10.20.3:8080\n"
		for i := 0; i < 30000; i++ {
			_, _ = w.Write([]byte(line))
		}
	}))
	defer srv.Close()

	prober := NewHTTPProber(HTTPProberOptions{
		HTTPClient:   newRoutedHTTPClient(srv),
		MaxBodyBytes: 64 << 10,
	})
	prober.validateURL = nil

	res := prober.Probe(context.Background(), ProbeRequest{
		URL:           "https://biglist.example.org/all.txt",
		Timeout:       5 * time.Second,
		RespectRobots: false,
	})
	if !res.Accepted {
		t.Fatalf("large proxy list probe failed: %+v", res)
	}
}

func TestHTTPProber_UsesInjectedRobotsCheckerAndCachesBuiltInRobots(t *testing.T) {
	var robotsHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			robotsHits++
			_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
			return
		}
		_, _ = w.Write([]byte("45.10.20.1:8080\n45.10.20.2:8080\n45.10.20.3:8080\n"))
	}))
	defer srv.Close()

	// Built-in robots cache should fetch /robots.txt only once per host.
	cachedProber := NewHTTPProber(HTTPProberOptions{
		HTTPClient: newRoutedHTTPClient(srv),
	})
	cachedProber.validateURL = nil

	for _, p := range []string{"/list1.txt", "/list2.txt"} {
		res := cachedProber.Probe(context.Background(), ProbeRequest{
			URL:           "https://cached.example.org" + p,
			Timeout:       5 * time.Second,
			RespectRobots: true,
		})
		if !res.Accepted {
			t.Fatalf("Probe(%s) = %+v, want accepted", p, res)
		}
	}
	if robotsHits != 1 {
		t.Fatalf("robotsHits = %d, want 1 (second probe must reuse cache)", robotsHits)
	}

	// Injected CheckRobots callback blocks disallowed URLs when RespectRobots=true,
	// and is bypassed when RespectRobots=false.
	var callbackCalls int
	injectedProber := NewHTTPProber(HTTPProberOptions{
		HTTPClient: newRoutedHTTPClient(srv),
		CheckRobots: func(_ context.Context, _ string, _ time.Duration) (bool, bool, error) {
			callbackCalls++
			return false, true, nil
		},
	})
	injectedProber.validateURL = nil

	res := injectedProber.Probe(context.Background(), ProbeRequest{
		URL:           "https://cached.example.org/list3.txt",
		Timeout:       5 * time.Second,
		RespectRobots: true,
	})
	if res.Accepted || res.RejectReason != "probe_robots_blocked" || callbackCalls != 1 {
		t.Fatalf("injected robots disallow = %+v (calls=%d), want probe_robots_blocked with 1 call", res, callbackCalls)
	}

	resBypass := injectedProber.Probe(context.Background(), ProbeRequest{
		URL:           "https://cached.example.org/list3.txt",
		Timeout:       5 * time.Second,
		RespectRobots: false,
	})
	if !resBypass.Accepted || callbackCalls != 1 {
		t.Fatalf("RespectRobots=false should skip CheckRobots callback: res=%+v calls=%d", resBypass, callbackCalls)
	}
}
