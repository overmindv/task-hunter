package source

import (
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestSourceAddressPolicy(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"0.0.0.1", "127.0.0.1", "10.0.0.1", "100.64.0.1", "169.254.1.1", "::1", "fc00::1", "198.18.0.1", "2001:db8::1", "64:ff9b::1", "2002::1", "::ffff:192.168.0.1", "fe80::1"} {
		if publicSourceAddress(netip.MustParseAddr(address)) {
			t.Errorf("local address %s was allowed", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !publicSourceAddress(netip.MustParseAddr(address)) {
			t.Errorf("public address %s was rejected", address)
		}
	}
}

func TestReadSourceBodyRejectsTruncation(t *testing.T) {
	t.Parallel()
	if body, err := ReadBody(strings.NewReader("abcd"), 4); err != nil || string(body) != "abcd" {
		t.Fatalf("read at limit = %q, %v", body, err)
	}
	if _, err := ReadBody(strings.NewReader("abcde"), 4); err == nil {
		t.Fatal("an oversized response must be rejected")
	}
}

type sourceTransportFunc func(*http.Request) (*http.Response, error)

func (f sourceTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSourceCooldownBlocksSubsequentRequests(t *testing.T) {
	t.Parallel()
	const hostname = "example.com"
	t.Cleanup(func() {
		sourceCooldown.mu.Lock()
		delete(sourceCooldown.until, hostname)
		sourceCooldown.mu.Unlock()
	})
	client := NewHTTPClient(0)
	calls := 0
	client.http.Transport = sourceTransportFunc(func(req *http.Request) (*http.Response, error) {
		calls++

		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Request:    req,
			Body:       io.NopCloser(strings.NewReader("")),
			Header:     http.Header{"Retry-After": {"15"}},
		}, nil
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+hostname, nil)
	if err != nil {
		t.Fatal(err)
	}
	otherClient := NewHTTPClient(0)
	otherClient.http.Transport = client.http.Transport
	for _, current := range []*HTTPClient{client, otherClient} {
		res, err := current.Do(request)
		if res != nil || !errors.Is(err, ErrRateLimited) {
			t.Fatalf("got %v, %v", res, err)
		}
	}
	if calls != 1 {
		t.Fatalf("requests sent during cooldown: %d", calls)
	}
}

func TestSourceRetryAfterDate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	retry := now.Add(time.Minute)
	if actual := retryAfter(now, retry.Format(http.TimeFormat)); !actual.Equal(retry) {
		t.Fatalf("Retry-After date = %s, want %s", actual, retry)
	}
}
