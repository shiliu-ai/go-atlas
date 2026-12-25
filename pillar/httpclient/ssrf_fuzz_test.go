package httpclient

import (
	"errors"
	"net/netip"
	"testing"
)

func FuzzSSRFAddressCheck(f *testing.F) {
	f.Add([]byte{127, 0, 0, 1}, "127.0.0.1:80")
	f.Add([]byte{169, 254, 169, 254}, "[::ffff:169.254.169.254]:80")
	f.Add([]byte{10, 0, 0, 1}, "10.0.0.1:443")
	f.Add([]byte{100, 64, 0, 1}, "100.64.0.1:8080")
	f.Add([]byte{8, 8, 8, 8}, "8.8.8.8:443")
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, "[::1]:80")
	f.Add([]byte{}, "not-an-addr-port")

	ctrl := ssrfControl(nil)

	f.Fuzz(func(t *testing.T, ipBytes []byte, dialAddr string) {
		// Control hook must never panic on arbitrary strings, and must fail
		// closed with ErrSSRFBlocked on any invalid host:port.
		if _, err := netip.ParseAddrPort(dialAddr); err != nil {
			if cErr := ctrl("tcp", dialAddr, nil); !errors.Is(cErr, ErrSSRFBlocked) {
				t.Fatalf("ssrfControl(%q) = %v, want ErrSSRFBlocked", dialAddr, cErr)
			}
		} else {
			_ = ctrl("tcp", dialAddr, nil)
		}

		// Invariant: IPv4 and its IPv4-mapped IPv6 form (::ffff:a.b.c.d) must
		// always yield the exact same SSRF block decision.
		if addr, ok := netip.AddrFromSlice(ipBytes); ok {
			if addr.Is4() {
				mapped := netip.AddrFrom16(addr.As16())
				if isBlockedAddr(addr, nil) != isBlockedAddr(mapped, nil) {
					t.Fatalf("IPv4 %s and mapped %s disagreed on SSRF verdict", addr, mapped)
				}
			}
			// Loopback, private, link-local, unspecified, and multicast must
			// always be blocked when no allowlist is set.
			u := addr.Unmap()
			if u.IsLoopback() || u.IsPrivate() || u.IsLinkLocalUnicast() || u.IsUnspecified() || u.IsMulticast() {
				if !isBlockedAddr(addr, nil) {
					t.Fatalf("non-public IP %s was not blocked", addr)
				}
			}
		}
	})
}
