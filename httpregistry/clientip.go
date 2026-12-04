package httpregistry

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// ClientIPConfig decides which address the registry takes as the client's.
// The zero value trusts no proxy: the client is the connection's peer.
type ClientIPConfig struct {
	// TrustedProxies are the networks of proxies whose X-Forwarded-For the
	// registry believes. When the peer is in one, the registry reads
	// X-Forwarded-For from the right, skipping addresses in these networks,
	// and takes the first address outside them as the client. List every
	// proxy in front of the server, such as 127.0.0.1/32 and ::1/128 for a
	// Caddy on the same host, and nothing that clients can reach directly.
	TrustedProxies []netip.Prefix `json:"trusted_proxies"`
}

// resolveClientIP validates c and returns a copy with masked prefixes.
// Addresses are compared unmapped, so an IPv4-mapped prefix becomes the IPv4
// prefix it covers, and an IPv6 prefix that covers the mapped range and more
// is rejected, since it would not match the IPv4 peers it appears to.
func resolveClientIP(c ClientIPConfig) ClientIPConfig {
	proxies := make([]netip.Prefix, 0, len(c.TrustedProxies))
	for _, p := range c.TrustedProxies {
		if !p.IsValid() {
			panic("httpregistry: invalid trusted proxy prefix")
		}
		p = p.Masked()
		switch {
		case p.Addr().Is4In6() && p.Bits() >= 96:
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		case p.Addr().Is6() && p.Contains(mappedIPv4):
			panic(fmt.Sprintf("httpregistry: trusted proxy prefix %s covers IPv4-mapped addresses; list IPv4 proxies as IPv4 prefixes", p))
		}
		proxies = append(proxies, p)
	}
	return ClientIPConfig{TrustedProxies: proxies}
}

// ClientIP returns the client address the registry determined for the
// request, as Config.ClientIP describes. It is the zero Addr for a context
// the registry did not create, or when the peer address is not an IP
// address, such as on a Unix socket.
func ClientIP(ctx context.Context) netip.Addr {
	if st := stateOf(ctx); st != nil {
		return st.clientIP
	}
	return netip.Addr{}
}

// mappedIPv4 is the first IPv4-mapped IPv6 address, ::ffff:0.0.0.0.
var mappedIPv4 = netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff})

func (c ClientIPConfig) trusts(ip netip.Addr) bool {
	return slices.ContainsFunc(c.TrustedProxies, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// clientIP returns the peer, or, when the peer is a trusted proxy, the
// nearest address in X-Forwarded-For that is not. An address that does not
// parse ends the search, since no trusted proxy wrote it; so does running
// out of addresses. Either way the result is the last trusted address read.
func (c ClientIPConfig) clientIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	client, ok := parseIP(host)
	if !ok {
		return netip.Addr{}
	}
	if !c.trusts(client) {
		return client
	}
	forwarded := r.Header.Values("X-Forwarded-For")
	// Entries are read one at a time from the right, so the client-written
	// entries left of the answer are never parsed.
	for i := len(forwarded) - 1; i >= 0; i-- {
		line := forwarded[i]
		for {
			comma := strings.LastIndexByte(line, ',')
			ip, ok := parseIP(strings.TrimSpace(line[comma+1:]))
			if !ok {
				return client
			}
			client = ip
			if !c.trusts(ip) {
				return ip
			}
			if comma < 0 {
				break
			}
			line = line[:comma]
		}
	}
	return client
}

// parseIP parses an address, with or without a port, as an unzoned address
// with IPv4-mapped IPv6 addresses unmapped.
func parseIP(s string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(s)
	if err != nil {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			return netip.Addr{}, false
		}
		ip = ap.Addr()
	}
	return ip.Unmap().WithZone(""), true
}
