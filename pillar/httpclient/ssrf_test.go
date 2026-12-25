package httpclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiliu-ai/go-atlas/atlas"
)

func TestIsBlockedAddr(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.1",
		"169.254.169.254", // AWS/GCP/Azure IMDS
		"fe80::1",
		"fc00::1",
		"fd12:3456:789a::1",
		"0.0.0.0",
		"0.1.2.3", // RFC 1122 "this network"
		"::",
		"100.64.0.1", // CGNAT RFC 6598
		"100.127.255.254",
		"192.0.0.1",
		"192.0.2.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"ff02::1",
		"64:ff9b::10.0.0.1",
		"64:ff9b:1::127.0.0.1",
		"100::1",
		"2001:0::1",
		"2001:db8::1",
		"2002:7f00:0001::1",
		// IPv4-mapped IPv6 bypass attempts must be unmapped and blocked.
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.1",
		"::ffff:100.64.0.1",
	}
	for _, s := range blocked {
		addr := netip.MustParseAddr(s)
		if !isBlockedAddr(addr, nil) {
			t.Errorf("isBlockedAddr(%s) = false, want true", s)
		}
	}

	public := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
		"::ffff:8.8.8.8",
	}
	for _, s := range public {
		addr := netip.MustParseAddr(s)
		if isBlockedAddr(addr, nil) {
			t.Errorf("isBlockedAddr(%s) = true, want false", s)
		}
	}

	if !isBlockedAddr(netip.Addr{}, nil) {
		t.Error("invalid zero netip.Addr must be blocked")
	}
}

func TestSSRFGuard_BlocksLoopbackWithoutRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient(Config{
		Timeout:    2 * time.Second,
		MaxRetries: 3,
		RetryWait:  time.Millisecond,
		SSRFGuard:  true,
	}, nil)

	// Managed transport must disable ambient HTTP_PROXY when SSRFGuard is on.
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", c.http.Transport)
	}
	if tr.Proxy != nil {
		t.Error("expected Transport.Proxy to be nil when SSRFGuard is enabled")
	}

	_, err := c.Get(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("expected ErrSSRFBlocked when dialing loopback server, got nil")
	}
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected errors.Is(err, ErrSSRFBlocked), got: %v", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("server was hit %d times, want 0 (blocked before connect)", got)
	}
}

func TestSSRFGuard_AllowedCIDRs(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c := NewClient(Config{
		Timeout:          2 * time.Second,
		SSRFGuard:        true,
		SSRFAllowedCIDRs: []string{"127.0.0.0/8", "::1"},
	}, nil)

	resp, err := c.Get(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("expected allowlisted loopback request to succeed, got: %v", err)
	}
	if resp.String() != "ok" || hits.Load() != 1 {
		t.Fatalf("unexpected response %q (hits=%d)", resp.String(), hits.Load())
	}
}

func TestSSRFGuard_RejectsDisallowedSchemes(t *testing.T) {
	c := NewClient(Config{
		Timeout:   time.Second,
		SSRFGuard: true,
	}, nil)

	for _, rawURL := range []string{"file:///etc/passwd", "ftp://example.com/a", "gopher://127.0.0.1:70/"} {
		_, err := c.Get(context.Background(), rawURL)
		if !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("Get(%q): expected ErrSSRFBlocked, got %v", rawURL, err)
		}
	}
}

func TestSSRFGuard_BlocksRedirectToDisallowedSchemeOrBlockedIP(t *testing.T) {
	// Target server on loopback (explicitly NOT allowlisted if we allow only
	// a non-loopback IP, or test scheme redirect from an allowlisted server).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-file":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/to-imds":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	// Allow loopback so the first hop reaches our test server, while IMDS and
	// non-http schemes remain blocked on redirect.
	c := NewClient(Config{
		Timeout:          2 * time.Second,
		SSRFGuard:        true,
		SSRFAllowedCIDRs: []string{"127.0.0.1/32", "::1/128"},
	}, nil)

	if _, err := c.Get(context.Background(), srv.URL+"/to-file"); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("redirect to file://: expected ErrSSRFBlocked, got %v", err)
	}
	if _, err := c.Get(context.Background(), srv.URL+"/to-imds"); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("redirect to IMDS IP: expected ErrSSRFBlocked, got %v", err)
	}
}

func TestSSRFGuard_InvalidCIDRFailsClosedAndInPillarInit(t *testing.T) {
	// Direct NewClient fails closed on Do().
	c := NewClient(Config{
		SSRFGuard:        true,
		SSRFAllowedCIDRs: []string{"not-a-cidr"},
	}, nil)
	if _, err := c.Get(context.Background(), "https://example.com"); err == nil {
		t.Fatal("expected error from invalid ssrf_allowed_cidrs, got nil")
	}

	// Pillar Init fails fast at startup.
	_, err := atlas.NewE("ssrf-test",
		atlas.WithConfigPaths(t.TempDir()),
		Pillar(WithSSRFGuard(), WithSSRFAllowedCIDRs("not-a-cidr")),
	)
	if err == nil {
		t.Fatal("expected atlas.NewE to fail on invalid ssrf_allowed_cidrs")
	}
}

func TestPillar_WithSSRFGuardOption(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	a, err := atlas.NewE("ssrf-pillar",
		atlas.WithConfigPaths(t.TempDir()),
		Pillar(WithSSRFGuard()),
	)
	if err != nil {
		t.Fatalf("atlas.NewE: %v", err)
	}

	_, err = Of(a).Get(context.Background(), srv.URL)
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked from Pillar(WithSSRFGuard()), got %v", err)
	}
}
