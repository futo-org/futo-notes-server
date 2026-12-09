// Package clientip finds the address of the client behind a request, trusting
// X-Forwarded-For only as far as it was written by proxies the operator names
// (TRUSTED_PROXIES). Both servers use it for the address a session records
// and the per-address rate limits.
package clientip

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// Proxies are the addresses whose X-Forwarded-For entries are believed. The
// zero value trusts nothing: every request's client is its direct peer.
type Proxies struct {
	prefixes []netip.Prefix
}

// ParseProxies reads TRUSTED_PROXIES: IP addresses and CIDR ranges separated
// by commas or spaces. "" trusts nothing.
func ParseProxies(value string) (Proxies, error) {
	var p Proxies
	for _, field := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		prefix, err := netip.ParsePrefix(field)
		if err != nil {
			addr, addrErr := netip.ParseAddr(field)
			if addrErr != nil {
				return Proxies{}, fmt.Errorf("TRUSTED_PROXIES: %q is neither an IP address nor a CIDR range", field)
			}
			addr = addr.Unmap()
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		// Peers are compared as IPv4 once unmapped, so an IPv4-mapped range
		// is its IPv4 range.
		if prefix.Addr().Is4In6() {
			if prefix.Bits() < 96 {
				return Proxies{}, fmt.Errorf("TRUSTED_PROXIES: %q mixes IPv4-mapped and other IPv6 addresses", field)
			}
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		p.prefixes = append(p.prefixes, prefix.Masked())
	}
	return p, nil
}

// trusts reports whether addr is one of the proxies.
func (p Proxies) trusts(addr netip.Addr) bool {
	for _, prefix := range p.prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// ClientIP returns the address of r's client. While the direct peer is a
// trusted proxy, it walks X-Forwarded-For from the right, the end the
// nearest proxy appended, past every trusted address, and returns the first
// untrusted one: entries to its left were written by the client or a proxy
// nobody vouches for, so they could be anything. A malformed entry stops the
// walk at the last address it trusted.
func (p Proxies) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	client := peer.Unmap()
	if !p.trusts(client) {
		return client.String()
	}
	hops := forwardedHops(r.Header.Values("X-Forwarded-For"))
	for _, entry := range slices.Backward(hops) {
		hop, ok := parseHop(entry)
		if !ok {
			break
		}
		client = hop
		if !p.trusts(hop) {
			break
		}
	}
	return client.String()
}

// forwardedHops splits every X-Forwarded-For header, in order, into its
// entries.
func forwardedHops(headers []string) []string {
	var hops []string
	for _, header := range headers {
		for hop := range strings.SplitSeq(header, ",") {
			hops = append(hops, strings.TrimSpace(hop))
		}
	}
	return hops
}

// parseHop reads one X-Forwarded-For entry: an address, optionally with a
// port.
func parseHop(hop string) (netip.Addr, bool) {
	if addr, err := netip.ParseAddr(hop); err == nil {
		return addr.Unmap(), true
	}
	if addrPort, err := netip.ParseAddrPort(hop); err == nil {
		return addrPort.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

// Middleware replaces each request's RemoteAddr host with ClientIP, keeping
// the peer's port, so everything after it (the access log, the recorded
// session address, the rate limiters) sees the client.
func (p Proxies) Middleware(next http.Handler) http.Handler {
	if len(p.prefixes) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, port, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			port = "0"
		}
		r.RemoteAddr = net.JoinHostPort(p.ClientIP(r), port)
		next.ServeHTTP(w, r)
	})
}
