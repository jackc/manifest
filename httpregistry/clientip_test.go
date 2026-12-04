package httpregistry_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

func TestClientIP(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	for _, tc := range []struct {
		name      string
		trusted   []netip.Prefix
		remote    string
		forwarded []string
		want      string
	}{
		{"no proxies trusted", nil, "192.0.2.1:1234", []string{"203.0.113.9"}, "192.0.2.1"},
		{"untrusted peer", proxies, "192.0.2.1:1234", []string{"203.0.113.9"}, "192.0.2.1"},
		{"trusted peer", proxies, "10.0.0.1:1234", []string{"203.0.113.9"}, "203.0.113.9"},
		{"trusted IPv6 peer", proxies, "[::1]:1234", []string{"203.0.113.9"}, "203.0.113.9"},
		{"chain of proxies", proxies, "10.0.0.1:1234", []string{"198.51.100.7, 203.0.113.9, 10.0.0.2"}, "203.0.113.9"},
		{"spoofed entries left of the client are ignored", proxies, "10.0.0.1:1234", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"},
		{"several header lines", proxies, "10.0.0.1:1234", []string{"198.51.100.7", "203.0.113.9, 10.0.0.2"}, "203.0.113.9"},
		{"last line read first", proxies, "10.0.0.1:1234", []string{"198.51.100.7", "10.0.0.2"}, "198.51.100.7"},
		{"trusted peer without header", proxies, "10.0.0.1:1234", nil, "10.0.0.1"},
		{"every hop trusted", proxies, "10.0.0.1:1234", []string{"10.0.0.3, 10.0.0.2"}, "10.0.0.3"},
		{"garbage ends the search", proxies, "10.0.0.1:1234", []string{"203.0.113.9, unknown, 10.0.0.2"}, "10.0.0.2"},
		{"empty entry ends the search", proxies, "10.0.0.1:1234", []string{"203.0.113.9,"}, "10.0.0.1"},
		{"entry with port", proxies, "10.0.0.1:1234", []string{"203.0.113.9:5678"}, "203.0.113.9"},
		{"IPv6 entry", proxies, "10.0.0.1:1234", []string{"2001:db8::1"}, "2001:db8::1"},
		{"mapped IPv4 is unmapped", proxies, "[::ffff:10.0.0.1]:1234", []string{"::ffff:203.0.113.9"}, "203.0.113.9"},
		{"zone is dropped", nil, "[fe80::1%eth0]:1234", nil, "fe80::1"},
		{"peer without port", nil, "192.0.2.1", nil, "192.0.2.1"},
		{"peer not an address", proxies, "@", []string{"203.0.113.9"}, "invalid IP"},
		{"garbage left of the client", proxies, "10.0.0.1:1234", []string{"junk,, 203.0.113.9"}, "203.0.113.9"},
		{"IPv4-mapped trusted prefix", []netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")}, "10.0.0.1:1234", []string{"203.0.113.9"}, "203.0.113.9"},
		{"IPv4-mapped trusted prefix, mapped peer", []netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")}, "[::ffff:10.0.0.1]:1234", []string{"203.0.113.9"}, "203.0.113.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got, recorded netip.Addr
			r := httpregistry.New(compiler, httpregistry.Config{
				ClientIP: httpregistry.ClientIPConfig{TrustedProxies: tc.trusted},
				Log: &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, rec httpregistry.RequestRecord) {
					recorded = rec.ClientIP
				}},
			})
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				got = httpregistry.ClientIP(req.Context())
			})))
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tc.remote
			for _, v := range tc.forwarded {
				req.Header.Add("X-Forwarded-For", v)
			}
			serve(r.Handler(), req)
			require.Equal(t, tc.want, got.String())
			require.Equal(t, got, recorded)
		})
	}
}

func TestClientIPOutsideRegistry(t *testing.T) {
	require.False(t, httpregistry.ClientIP(context.Background()).IsValid())
}

func TestSlogLogsRemoteAddrWithoutClientIP(t *testing.T) {
	cfg, out := slogConfig(0)
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "@"
	serve(serveAll(cfg, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})), req)
	require.Equal(t, "@", out.one(t)["client.ip"])
}

func TestClientIPConfig(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.1.2.3/8")}
	r := httpregistry.New(compiler, httpregistry.Config{ClientIP: httpregistry.ClientIPConfig{TrustedProxies: proxies}})
	proxies[0] = netip.MustParsePrefix("192.0.2.0/24")
	inv := r.Inventory()
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, inv.ClientIP.TrustedProxies, "New keeps a masked copy")
	data, err := json.Marshal(inv)
	require.NoError(t, err)
	require.Contains(t, string(data), `"client_ip":{"trusted_proxies":["10.0.0.0/8"]}`)

	require.PanicsWithValue(t, "httpregistry: invalid trusted proxy prefix", func() {
		httpregistry.New(compiler, httpregistry.Config{ClientIP: httpregistry.ClientIPConfig{TrustedProxies: []netip.Prefix{{}}}})
	})

	mapped := httpregistry.New(compiler, httpregistry.Config{ClientIP: httpregistry.ClientIPConfig{TrustedProxies: []netip.Prefix{
		netip.MustParsePrefix("::ffff:10.1.0.0/104"), netip.MustParsePrefix("::ffff:192.0.2.1/128"), netip.MustParsePrefix("2001:db8::/32"),
	}}})
	require.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("2001:db8::/32"),
	}, mapped.Inventory().ClientIP.TrustedProxies, "IPv4-mapped prefixes become IPv4")
	for _, p := range []string{"::/0", "::/80", "::ffff:0.0.0.0/95"} {
		require.PanicsWithValue(t, "httpregistry: trusted proxy prefix "+netip.MustParsePrefix(p).Masked().String()+" covers IPv4-mapped addresses; list IPv4 proxies as IPv4 prefixes", func() {
			httpregistry.New(compiler, httpregistry.Config{ClientIP: httpregistry.ClientIPConfig{TrustedProxies: []netip.Prefix{netip.MustParsePrefix(p)}}})
		}, p)
	}
}
