package backend

import (
	"net/url"
	"strings"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/netproxy"
)

// The proxy address is replaced where it stands as a whole address, in the
// forms transport errors and URLs write it, and nowhere else.
func TestReviewProxyRedactionForms(t *testing.T) {
	target, _ := url.Parse("https://relay.example.com/v1")
	for _, tc := range []struct {
		name, proxy, in string
		hidden          []string
		kept            []string
	}{
		{"ipv4 dial", "http://10.0.0.1:7890", "proxyconnect tcp: dial tcp 10.0.0.1:7890: connect: connection refused", []string{"10.0.0.1"}, nil},
		{"ipv4 socks arrow", "socks5://10.9.8.7:7890", "socks connect tcp 10.9.8.7:7890->relay.example.com:443: host unreachable", []string{"10.9.8.7"}, []string{"relay.example.com:443"}},
		{"ipv4 other port", "http://10.0.0.1:7890", "dial tcp 10.0.0.1:8000: refused", []string{"10.0.0.1"}, nil},
		{"ipv4 longer port kept", "http://10.0.0.1:789", "dial tcp 10.0.0.15:7890 and 10.0.0.1:7890x", nil, []string{"10.0.0.15:7890"}},
		{"neighbour addresses kept", "http://10.0.0.1:7890", "dial tcp 10.0.0.15:8000 via gpu.10.0.0.1.example", nil, []string{"10.0.0.15:8000", "gpu.10.0.0.1.example"}},
		{"ipv6", "http://[fe80::1]:7890", "proxyconnect tcp: dial tcp [fe80::1]:7890: connect: refused", []string{"fe80::1"}, nil},
		{"ipv6 neighbour kept", "http://[fe80::1]:7890", "dial tcp [fe80::1a]:443: refused", nil, []string{"[fe80::1a]:443"}},
		{"hostname case", "http://Proxy.Corp.Example:7890", "dial tcp: lookup proxy.corp.example: no such host", []string{"proxy.corp.example"}, nil},
		{"userinfo", "http://usr1:pw-secret-1@10.0.0.1:7890", "Get http://usr1:pw-secret-1@10.0.0.1:7890/x failed", []string{"10.0.0.1", "pw-secret-1", "usr1"}, nil},
		{"two adjacent", "http://10.0.0.1:7890", "10.0.0.1:7890,10.0.0.1:7890 10.0.0.1", []string{"10.0.0.1"}, nil},
		{"hostname then colon port", "http://proxy.corp.example:7890", "dial tcp proxy.corp.example:3128: refused", []string{"proxy.corp.example"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := netproxy.Set(tc.proxy); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = netproxy.Set("direct") })
			got := newDiagnosticRedactorFor(nil, "").withProxy(target).line(tc.in)
			for _, h := range tc.hidden {
				if strings.Contains(strings.ToLower(got), strings.ToLower(h)) {
					t.Errorf("%q still names %q: %q", tc.in, h, got)
				}
			}
			for _, k := range tc.kept {
				if !strings.Contains(got, k) {
					t.Errorf("%q lost %q: %q", tc.in, k, got)
				}
			}
		})
	}
}
