package httpclient

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
)

// ErrSSRFBlocked is returned when Config.SSRFGuard is enabled and an outbound
// request (or redirect) targets a disallowed scheme or a non-public IP address
// (loopback, private RFC 1918/4193, link-local / cloud IMDS, CGNAT, etc.).
var ErrSSRFBlocked = errors.New("httpclient: request blocked by SSRF guard")

// blockedSpecialPrefixes lists non-global / special-purpose IP ranges (beyond
// netip.Addr's IsLoopback/IsPrivate/IsLinkLocal*/IsMulticast/IsUnspecified)
// that must never be reached by an SSRF-guarded outbound client.
var blockedSpecialPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network" (routes to loopback on Linux)
	netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 Shared Address Space / CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // RFC 5737 TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // RFC 2544 Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // RFC 5737 TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // RFC 5737 TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 Reserved + 255.255.255.255 broadcast
	netip.MustParsePrefix("64:ff9b::/96"),    // RFC 6052 NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"),  // RFC 8215 NAT64 local-use prefix
	netip.MustParsePrefix("100::/64"),        // RFC 6666 Discard-Only
	netip.MustParsePrefix("2001::/23"),       // RFC 6890 IETF Protocol Assignments (incl. Teredo)
	netip.MustParsePrefix("2001:db8::/32"),   // RFC 3849 Documentation
	netip.MustParsePrefix("2002::/16"),       // RFC 3056 6to4 (can embed private IPv4)
}

func parseAllowedPrefixes(cidrs []string) ([]netip.Prefix, error) {
	if len(cidrs) == 0 {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			// Also accept bare IP literals as single-host prefixes (/32 or /128).
			addr, addrErr := netip.ParseAddr(s)
			if addrErr != nil {
				return nil, fmt.Errorf("httpclient: invalid ssrf_allowed_cidrs entry %q: %w", raw, err)
			}
			addr = addr.Unmap()
			p = netip.PrefixFrom(addr, addr.BitLen())
		} else {
			addr := p.Addr()
			if addr.Is4In6() {
				unmapped := addr.Unmap()
				bits := p.Bits() - 96
				if bits < 0 {
					bits = 0
				}
				p = netip.PrefixFrom(unmapped, bits)
			}
			p = p.Masked()
		}
		prefixes = append(prefixes, p)
	}
	return prefixes, nil
}

// isBlockedAddr reports whether addr must be rejected by the SSRF guard.
// IPv4-mapped IPv6 addresses (e.g. ::ffff:127.0.0.1) are unmapped first so they
// cannot bypass IPv4 rules. Explicitly allowlisted prefixes take precedence.
func isBlockedAddr(addr netip.Addr, allowed []netip.Prefix) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()

	for _, p := range allowed {
		if p.Contains(addr) {
			return false
		}
	}

	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}

	for _, p := range blockedSpecialPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// ssrfControl returns a net.Dialer.Control hook that inspects the resolved
// destination IP immediately before connect(2). Checking inside Control avoids
// DNS-rebinding TOCTOU windows because the OS connects to the exact IP checked.
func ssrfControl(allowed []netip.Prefix) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("%w: invalid dial address %q", ErrSSRFBlocked, address)
		}
		if isBlockedAddr(ap.Addr(), allowed) {
			return fmt.Errorf("%w: destination IP %s is not allowed", ErrSSRFBlocked, ap.Addr().Unmap())
		}
		return nil
	}
}

func validateSSRFScheme(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("%w: nil URL", ErrSSRFBlocked)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrSSRFBlocked, u.Scheme)
	}
}
