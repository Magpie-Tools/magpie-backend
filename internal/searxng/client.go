package searxng

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"maglane/internal/config"
	"maglane/internal/support"
)

const (
	searxngUserAgent        = "maglane-searxng/1.0"
	maxSearXNGResponseBytes = 4 << 20 // 4 MiB
	defaultClientTimeout    = 15 * time.Second
)

var (
	ErrJSONFormatDisabled = errors.New("searxng: JSON output format is disabled")
	ErrDisallowedEndpoint = errors.New("searxng: endpoint targets a disallowed address")
)

type SearchRequest struct {
	BaseURL   string
	Query     string
	Engines   []string
	TimeRange string
	Page      int
	Timeout   time.Duration
}

type SearchResult struct {
	URL     string   `json:"url"`
	Title   string   `json:"title"`
	Content string   `json:"content"`
	Engine  string   `json:"engine"`
	Engines []string `json:"engines"`
	Score   float64  `json:"score"`
}

type SearchResponse struct {
	Query               string         `json:"query"`
	NumberOfResults     int            `json:"number_of_results"`
	Results             []SearchResult `json:"results"`
	UnresponsiveEngines []any          `json:"unresponsive_engines"`
}

type SearchClient interface {
	Search(ctx context.Context, req SearchRequest) (SearchResponse, error)
}

type netIPResolver interface {
	LookupNetIP(ctx context.Context, network string, host string) ([]netip.Addr, error)
}

// Client queries an admin-configured SearXNG instance over HTTP(S).
// It allows loopback and private RFC1918 addresses so self-hosted Docker
// sidecars work out of the box, while still blocking link-local/metadata,
// unspecified, and multicast targets and refusing HTTP redirects.
type Client struct {
	HTTPClient *http.Client
	resolver   netIPResolver
}

func NewClient() *Client {
	return &Client{}
}

func (c *Client) Search(ctx context.Context, req SearchRequest) (SearchResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if err := config.ValidateSearXNGBaseURL(baseURL); err != nil {
		return SearchResponse{}, err
	}
	if config.IsWebsiteBlocked(baseURL) {
		return SearchResponse{}, fmt.Errorf("%w: SearXNG base URL is on the website blacklist", ErrDisallowedEndpoint)
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResponse{}, errors.New("searxng: search query is empty")
	}

	endpoint, err := buildSearchURL(baseURL, query, req.Engines, req.TimeRange, req.Page)
	if err != nil {
		return SearchResponse{}, err
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultClientTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return SearchResponse{}, fmt.Errorf("searxng: build request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", searxngUserAgent)

	httpClient := c.httpClient()
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return SearchResponse{}, fmt.Errorf("searxng: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return SearchResponse{}, fmt.Errorf("searxng: unexpected HTTP %d redirect; configure the final SearXNG base URL directly", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotAcceptable {
		return SearchResponse{}, fmt.Errorf("%w (HTTP %d): enable 'json' under search.formats in SearXNG settings.yml", ErrJSONFormatDisabled, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SearchResponse{}, fmt.Errorf("searxng: upstream returned HTTP %d", resp.StatusCode)
	}

	body, err := support.ReadAllWithLimit(resp.Body, maxSearXNGResponseBytes)
	if err != nil {
		return SearchResponse{}, fmt.Errorf("searxng: read response: %w", err)
	}

	contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if strings.Contains(contentType, "text/html") {
		return SearchResponse{}, fmt.Errorf("%w: SearXNG returned HTML instead of JSON; enable 'json' under search.formats in SearXNG settings.yml", ErrJSONFormatDisabled)
	}

	var parsed SearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return SearchResponse{}, fmt.Errorf("searxng: decode JSON response: %w", err)
	}
	return parsed, nil
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	var resolver netIPResolver = net.DefaultResolver
	if c != nil && c.resolver != nil {
		resolver = c.resolver
	}
	base, _ := http.DefaultTransport.(*http.Transport)
	transport := &http.Transport{}
	if base != nil {
		transport = base.Clone()
	}
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialSearXNGEndpoint(ctx, network, address, resolver)
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func dialSearXNGEndpoint(ctx context.Context, network, address string, resolver netIPResolver) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addrs, err := resolveAllowedSearXNGIPs(ctx, host, resolver)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var lastErr error
	for _, addr := range addrs {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: no usable addresses for %s", ErrDisallowedEndpoint, host)
}

func resolveAllowedSearXNGIPs(ctx context.Context, host string, resolver netIPResolver) ([]netip.Addr, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, fmt.Errorf("%w: empty host", ErrDisallowedEndpoint)
	}
	if ip := net.ParseIP(host); ip != nil {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			return nil, fmt.Errorf("%w: invalid IP %q", ErrDisallowedEndpoint, host)
		}
		if addr.Is4In6() {
			addr = addr.Unmap()
		}
		if reason, blocked := config.BlockedSearXNGAddrReason(addr); blocked {
			return nil, fmt.Errorf("%w: %s (%s)", ErrDisallowedEndpoint, addr.String(), reason)
		}
		return []netip.Addr{addr}, nil
	}

	if resolver == nil {
		resolver = net.DefaultResolver
	}
	lookupCtx := ctx
	if lookupCtx == nil {
		lookupCtx = context.Background()
	}
	if _, hasDeadline := lookupCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		lookupCtx, cancel = context.WithTimeout(lookupCtx, 5*time.Second)
		defer cancel()
	}
	ips, err := resolver.LookupNetIP(lookupCtx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve searxng host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: host %q resolved without addresses", ErrDisallowedEndpoint, host)
	}
	allowed := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		if ip.Is4In6() {
			ip = ip.Unmap()
		}
		if reason, blocked := config.BlockedSearXNGAddrReason(ip); blocked {
			return nil, fmt.Errorf("%w: %s resolved to %s (%s)", ErrDisallowedEndpoint, host, ip.String(), reason)
		}
		allowed = append(allowed, ip)
	}
	return allowed, nil
}

func buildSearchURL(baseURL, query string, engines []string, timeRange string, page int) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("searxng: parse base URL: %w", err)
	}
	basePath := strings.TrimRight(parsed.Path, "/")
	if !strings.HasSuffix(basePath, "/search") {
		parsed.Path = basePath + "/search"
	} else {
		parsed.Path = basePath
	}

	params := url.Values{}
	params.Set("q", query)
	params.Set("format", "json")
	if page > 1 {
		params.Set("pageno", strconv.Itoa(page))
	} else {
		params.Set("pageno", "1")
	}
	if cleaned := cleanEngines(engines); len(cleaned) > 0 {
		params.Set("engines", strings.Join(cleaned, ","))
	}
	if tr := strings.ToLower(strings.TrimSpace(timeRange)); tr != "" {
		params.Set("time_range", tr)
	}
	parsed.RawQuery = params.Encode()
	return parsed.String(), nil
}

func cleanEngines(engines []string) []string {
	if len(engines) == 0 {
		return nil
	}
	out := make([]string, 0, len(engines))
	seen := make(map[string]struct{}, len(engines))
	for _, engine := range engines {
		trimmed := strings.ToLower(strings.TrimSpace(engine))
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}
