package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const requestTimeout = 30 * time.Second

var (
	ErrRateLimited    = errors.New("source rate limited")
	globalIPv6Network = netip.MustParsePrefix("2000::/3")
	// Специальные диапазоны IANA, которые IsGlobalUnicast сам не исключает.
	reservedSourceNetworks = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
	sourceCooldown = struct {
		mu    sync.Mutex
		until map[string]time.Time
	}{
		until: make(map[string]time.Time),
	}
)

// HTTPClient загружает открытые HTTPS-ресурсы без прокси и переадресации.
type HTTPClient struct {
	http *http.Client
}

func NewHTTPClient(timeout time.Duration) *HTTPClient {
	if timeout <= 0 || timeout > requestTimeout {
		timeout = requestTimeout
	}
	transport := &http.Transport{
		DialContext:            dialPublicSource,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           16,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        45 * time.Second,
		TLSHandshakeTimeout:    5 * time.Second,
		MaxResponseHeaderBytes: 1 << 20,
	}

	return &HTTPClient{
		http: &http.Client{
			Transport:     transport,
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (c *HTTPClient) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil ||
		(req.URL.Port() != "" && req.URL.Port() != "443") {
		return nil, errors.New("source requires a public HTTPS URL")
	}
	host := strings.TrimSuffix(strings.ToLower(req.URL.Hostname()), ".")
	now := time.Now()
	sourceCooldown.mu.Lock()
	throttled := now.Before(sourceCooldown.until[host])
	if !throttled {
		delete(sourceCooldown.until, host)
	}
	sourceCooldown.mu.Unlock()
	if throttled {
		return nil, ErrRateLimited
	}

	resp, err := c.http.Do(req) //nolint:gosec // HTTPS без прокси и redirect, DialContext разрешает только проверенные IP.
	if err != nil {
		return nil, fmt.Errorf("source request: %w", err)
	}
	header := resp.Header.Get("Retry-After")
	if resp.StatusCode != http.StatusTooManyRequests &&
		(resp.StatusCode != http.StatusServiceUnavailable || header == "") {
		return resp, nil
	}

	_ = resp.Body.Close()
	retryAt := retryAfter(time.Now(), header)
	sourceCooldown.mu.Lock()
	if retryAt.After(sourceCooldown.until[host]) {
		sourceCooldown.until[host] = retryAt
	}
	sourceCooldown.mu.Unlock()

	return nil, ErrRateLimited
}

func retryAfter(now time.Time, value string) time.Time {
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		maxSeconds := uint64(math.MaxInt64 / int64(time.Second))

		return now.Add(time.Duration(min(seconds, maxSeconds)) * time.Second)
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return date
	}

	return now.Add(3 * time.Second)
}

func dialPublicSource(ctx context.Context, network, endpoint string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("source address: %w", err)
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve source: %w", err)
	}
	if len(addresses) == 0 {
		return nil, errors.New("source has no addresses")
	}
	for _, address := range addresses {
		if !publicSourceAddress(address) {
			return nil, errors.New("source resolved to a non-public address")
		}
	}
	dialer := net.Dialer{
		Timeout: 4 * time.Second,
	}
	for _, address := range addresses {
		// Подключаемся к проверенному адресу. Имя TLS берётся из исходного URL.
		connection, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(address.String(), port))
		if dialErr == nil {
			return connection, nil
		}
		err = dialErr
	}

	return nil, fmt.Errorf("connect to source: %w", err)
}

func publicSourceAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() {
		return false
	}
	if address.Is6() && !globalIPv6Network.Contains(address) {
		return false
	}
	for _, reserved := range reservedSourceNetworks {
		if reserved.Contains(address) {
			return false
		}
	}

	return true
}

// ReadBody отклоняет ответ целиком при превышении лимита после распаковки.
func ReadBody(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read source body: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("source body exceeds %d bytes", limit)
	}

	return data, nil
}

// WaitRateLimit ждёт текущего интервала с учётом отмены всего задания.
func WaitRateLimit(ctx context.Context, ticker *time.Ticker) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ticker.C:
		return ctx.Err()
	}
}
