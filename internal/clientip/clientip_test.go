package clientip

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	proxies, err := ParseProxies("10.0.0.0/8, 192.0.2.1 2001:db8::/32")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		proxies   Proxies
		peer      string
		forwarded []string
		want      string
	}{
		{"no proxies trusts no header", Proxies{}, "10.1.2.3:5000", []string{"203.0.113.9"}, "10.1.2.3"},
		{"untrusted peer keeps its address", proxies, "198.51.100.7:5000", []string{"203.0.113.9"}, "198.51.100.7"},
		{"trusted peer without a header", proxies, "10.1.2.3:5000", nil, "10.1.2.3"},
		{"one proxy", proxies, "10.1.2.3:5000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"a spoofed left entry is ignored", proxies, "10.1.2.3:5000", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"},
		{"chained trusted proxies", proxies, "10.1.2.3:5000", []string{"1.1.1.1, 203.0.113.9, 192.0.2.1, 10.9.9.9"}, "203.0.113.9"},
		{"several headers read in order", proxies, "10.1.2.3:5000", []string{"1.1.1.1", "203.0.113.9, 10.9.9.9"}, "203.0.113.9"},
		{"all trusted gives the leftmost", proxies, "10.1.2.3:5000", []string{"10.4.4.4, 10.5.5.5"}, "10.4.4.4"},
		{"garbage stops at the last trusted hop", proxies, "10.1.2.3:5000", []string{"203.0.113.9, nonsense, 10.5.5.5"}, "10.5.5.5"},
		{"an entry with a port", proxies, "10.1.2.3:5000", []string{"203.0.113.9:4711"}, "203.0.113.9"},
		{"IPv6 behind a trusted IPv6 proxy", proxies, "[2001:db8::1]:5000", []string{"2001:db8:ffff::1, 2a00::5"}, "2a00::5"},
		{"a 4-in-6 peer matches its IPv4 range", proxies, "[::ffff:10.1.2.3]:5000", []string{"203.0.113.9"}, "203.0.113.9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = c.peer
			for _, value := range c.forwarded {
				r.Header.Add("X-Forwarded-For", value)
			}
			if got := c.proxies.ClientIP(r); got != c.want {
				t.Fatalf("ClientIP = %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseProxiesRejectsGarbage(t *testing.T) {
	for _, value := range []string{"10.0.0.0/33", "proxy.example", "10.0.0.1/8/8", "::ffff:10.0.0.0/64"} {
		if _, err := ParseProxies(value); err == nil {
			t.Errorf("ParseProxies(%q) succeeded", value)
		}
	}
	if p, err := ParseProxies(" , "); err != nil || len(p.prefixes) != 0 {
		t.Fatalf("ParseProxies(blank) = %v, %v", p, err)
	}
}

func TestIPv4MappedProxiesMatchIPv4Peers(t *testing.T) {
	proxies, err := ParseProxies("::ffff:10.0.0.0/104, ::ffff:192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, peer := range []string{"10.1.2.3:5000", "[::ffff:10.1.2.3]:5000", "192.0.2.1:5000"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		if got := proxies.ClientIP(r); got != "203.0.113.9" {
			t.Errorf("ClientIP from %s = %q, want the forwarded client", peer, got)
		}
	}
}

func TestMiddlewareRewritesRemoteAddr(t *testing.T) {
	proxies, err := ParseProxies("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	var seen string
	handler := proxies.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r.RemoteAddr }))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.1.2.3:5000"
	r.Header.Set("X-Forwarded-For", "2a00::5")
	handler.ServeHTTP(httptest.NewRecorder(), r)
	if seen != "[2a00::5]:5000" {
		t.Fatalf("RemoteAddr = %q", seen)
	}
}
