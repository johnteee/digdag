package run

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestHTTPPrivateDNSAnswersBeforeDial(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	in := config.Inputs{Properties: []string{
		"config.http.allowed_private_origins=https://API.example:443,https://10.0.0.9:8443,https://[fd00::9]",
		"config.http_call.allowed_origins=https://api.example",
		"config.http_call.allowed_private_origins=https://api.example:8443,https://10.0.0.9,https://[fd00::9]",
	}}
	s, err := in.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	target := func(raw string, call bool) config.HTTPOrigin {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		o, err := httpAddress(u, s.HTTP, call)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	request := target("https://api.example/data", false)
	call := target("https://api.example/subtasks", true)
	privateCall := target("https://api.example:8443/subtasks", true)
	private := []netip.Addr{
		netip.MustParseAddr("10.0.0.9"), netip.MustParseAddr("172.31.0.1"),
		netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("fc00::1"),
		netip.MustParseAddr("fd00::9"), netip.MustParseAddr("::ffff:10.0.0.9"),
	}
	public := []netip.Addr{netip.MustParseAddr("1.1.1.1")}
	var answer []netip.Addr
	lookup := func(_ context.Context, network, name string) ([]netip.Addr, error) {
		if network != "ip" || name != "api.example." {
			t.Fatalf("unexpected lookup %s %q", network, name)
		}
		return answer, nil
	}
	for _, tc := range []struct {
		origin config.HTTPOrigin
		ips    []netip.Addr
	}{
		{request, private}, {call, public}, {privateCall, private},
		{target("https://10.0.0.9/subtasks", true), private[:1]},
		{target("https://[fd00:0::9]/subtasks", true), private[4:5]},
		{target("https://10.0.0.9:8443/path", false), private[:1]},
		{target("https://[fd00:0::9]/path", false), private[4:5]},
	} {
		answer = tc.ips
		ips, retry, err := resolveHTTP(t.Context(), tc.origin, lookup)
		if err != nil || retry || !slices.Equal(ips, answer) {
			t.Fatalf("allowed destination %v: %v, %v", tc.origin, ips, err)
		}
	}
	reject := func(o config.HTTPOrigin, ips []netip.Addr) {
		t.Helper()
		answer = ips
		if got, retry, err := resolveHTTP(t.Context(), o, lookup); err == nil || retry || len(got) != 0 {
			t.Fatalf("expected rejection before dial for %v: %v %t %v", ips, got, retry, err)
		}
	}
	reject(call, private)
	reject(request, public)
	reject(privateCall, public)
	for _, bad := range []string{
		"1.1.1.1", "2606:4700::1", "172.32.0.1", "100.64.0.1", "169.254.169.254", "127.0.0.1",
		"::1", "fe80::1", "fd00::1%en0", "::ffff:127.0.0.1", "::ffff:1.1.1.1", "64:ff9b::a00:1",
	} {
		mixed := []netip.Addr{private[0], netip.MustParseAddr(bad)}
		reject(request, mixed)
		reject(privateCall, mixed)
	}
}

func TestHTTPNamedProxyRoute(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	s, err := (config.Inputs{Properties: []string{
		"config.http.proxy.enabled=true", "config.http.proxy.host=Proxy.Example",
		"config.http.proxy.port=8443", "config.http.proxy.tls=true",
		"config.http.allowed_origins=https://api.example",
	}}).Load("run")
	if err != nil {
		t.Fatal(err)
	}
	checkNamedProxyRoute(t, s.HTTP)

	s, err = (config.Inputs{Properties: []string{
		"config.http.allowed_private_proxies=https://Proxy.Example:8443",
		"config.http.allowed_origins=https://api.example",
	}}).Load("run")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &config.Object{}
	proxy.Set("host", "PROXY.example")
	proxy.Set("port", "08443")
	proxy.Set("tls", true)
	selected, err := s.HTTP.WithTaskProxy(proxy, false)
	if err != nil {
		t.Fatal(err)
	}
	checkNamedProxyRoute(t, selected)
}

func checkNamedProxyRoute(t *testing.T, settings *config.HTTPSettings) {
	t.Helper()
	u, _ := url.Parse("https://api.example/data")
	origin, err := httpAddress(u, settings, false)
	if err != nil {
		t.Fatal(err)
	}
	private := []netip.Addr{netip.MustParseAddr("::ffff:10.0.0.1"), netip.MustParseAddr("fd00::2")}
	public := netip.MustParseAddr("2606:4700::1")
	answer := private
	var failure error
	var queries []string
	lookup := func(_ context.Context, network, name string) ([]netip.Addr, error) {
		queries = append(queries, network+" "+name)
		if name == "api.example." {
			return []netip.Addr{public}, nil
		}
		return answer, failure
	}
	route, retry, err := resolveHTTPRoute(t.Context(), origin, settings, lookup)
	if err != nil || retry || !slices.Equal(queries, []string{"ip api.example.", "ip proxy.example."}) ||
		!slices.Equal(route.peers, private) || route.port != "8443" || route.proxyTLSName != "proxy.example" || route.connect != "[2606:4700::1]:443" {
		t.Fatalf("wrong TCP, TLS or CONNECT destination: %+v %v %v", route, queries, err)
	}

	// A later poll must recheck the entire answer, not reuse the previous route.
	reject := func(poll bool) {
		t.Helper()
		got, retry, err := resolveHTTPRoute(t.Context(), origin, settings, lookup)
		if err == nil || retry != poll || len(got.peers) != 0 || !strings.Contains(err.Error(), "proxy DNS") || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatalf("unsafe route or diagnostic for %v: %+v %t %v", answer, got, retry, err)
		}
	}
	for _, bad := range []string{"1.1.1.1", "127.0.0.1", "::1", "169.254.169.254", "100.64.0.1", "::ffff:127.0.0.1", "fd00::1%en0", "fe80::1", "::"} {
		answer = []netip.Addr{private[0], netip.MustParseAddr(bad)}
		reject(false)
	}
	answer = nil
	reject(true)
	answer, failure = private, errors.New("PRIVATE resolver failure")
	reject(true)
}

func TestHTTPPublicProxyRoute(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	s, err := (config.Inputs{Properties: []string{
		"config.http.proxy.enabled=true", "config.http.proxy.public=true", "config.http.proxy.tls=true",
		"config.http.proxy.host=Proxy.Example", "config.http.proxy.port=8443", "config.http_call.proxy.enabled=true",
		"config.http_call.allowed_origins=https://api.example,https://localhost", "config.http_call.allowed_private_origins=https://internal.example",
	}}).Load("run")
	if err != nil {
		t.Fatal(err)
	}
	checkPublicProxyRoute(t, s.HTTP, true)
	s, err = (config.Inputs{Properties: []string{
		"config.http.allowed_public_proxies=https://proxy.example:8443",
		"config.http.allowed_origins=https://api.example,https://localhost", "config.http.allowed_private_origins=https://internal.example",
	}}).Load("run")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &config.Object{}
	proxy.Set("host", "PROXY.example")
	proxy.Set("port", int64(8443))
	proxy.Set("tls", true)
	selected, err := s.HTTP.WithTaskProxy(proxy, false)
	if err != nil {
		t.Fatal(err)
	}
	checkPublicProxyRoute(t, selected, false)
}

func checkPublicProxyRoute(t *testing.T, settings *config.HTTPSettings, call bool) {
	t.Helper()
	for _, raw := range []string{"https://internal.example/run", "https://localhost/run", "http://127.0.0.1/run"} {
		u, _ := url.Parse(raw)
		if _, err := httpAddress(u, settings, call); err == nil {
			t.Fatalf("non-public destination through a public proxy: %s", raw)
		}
	}
	u, _ := url.Parse("https://api.example/run")
	origin, err := httpAddress(u, settings, call)
	if err != nil {
		t.Fatal(err)
	}
	dest := []netip.Addr{netip.MustParseAddr("::ffff:1.1.1.1")}
	peers := []netip.Addr{netip.MustParseAddr("2606:4700::1"), netip.MustParseAddr("8.8.8.8")}
	answers := map[string][]netip.Addr{"api.example.": dest, "proxy.example.": peers}
	lookup := func(_ context.Context, network, name string) ([]netip.Addr, error) {
		return answers[name], nil
	}
	route, retry, err := resolveHTTPRoute(t.Context(), origin, settings, lookup)
	if err != nil || retry || !slices.Equal(route.peers, peers) || route.port != "8443" ||
		route.proxyTLSName != "proxy.example" || route.connect != "1.1.1.1:443" {
		t.Fatalf("unexpected public route: %+v %v", route, err)
	}
	for _, name := range []string{"api.example.", "proxy.example."} {
		valid := answers[name]
		for _, bad := range []string{"10.0.0.1", "fd00::1", "127.0.0.1", "::ffff:192.168.1.1", "169.254.169.254", "2001:db8::1", "2606:4700::1%lo0"} {
			answers[name] = []netip.Addr{valid[0], netip.MustParseAddr(bad)}
			got, retry, err := resolveHTTPRoute(t.Context(), origin, settings, lookup)
			if err == nil || retry || len(got.peers) != 0 || !strings.Contains(err.Error(), "non-public") || strings.Contains(err.Error(), "proxy DNS") != (name == "proxy.example.") {
				t.Fatalf("mixed %s with %s: %+v %t %v", name, bad, got, retry, err)
			}
		}
		answers[name] = valid
	}
}

func TestHTTPDNSAnswersBeforeDial(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "config.http.allowed_origins=https://api.example:443")
	s, err := (config.Inputs{}).Load("run")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://API.example/request?q=one")
	o, err := httpAddress(u, s.HTTP, false)
	if err != nil {
		t.Fatal(err)
	}
	// All values here are resolver answers only. Never connect to an address.
	good := []netip.Addr{netip.MustParseAddr("2606:4700:4700::1111"), netip.MustParseAddr("1.1.1.1")}
	answer := good
	var failure error
	lookup := func(ctx context.Context, network, name string) ([]netip.Addr, error) {
		if network != "ip" || name != "api.example." || ctx != t.Context() {
			t.Fatalf("unexpected lookup: %s %q", network, name)
		}
		return answer, failure
	}
	ips, _, err := resolveHTTP(t.Context(), o, lookup)
	if err != nil || !slices.Equal(ips, good) {
		t.Fatalf("public dual-stack answer: %v, %v", ips, err)
	}
	for _, bad := range []string{
		"0.1.2.3", "10.0.0.1", "127.0.0.1", "100.64.0.1", "169.254.169.254", "172.31.0.1", "192.168.1.1",
		"192.0.0.8", "192.0.2.1", "192.88.99.1", "198.18.0.1", "198.51.100.2", "203.0.113.1", "224.1.2.3", "250.1.2.3",
		"::", "::1", "::ffff:10.0.0.1", "::ffff:127.0.0.1", "64:ff9b::7f00:1", "fc00::1", "fe80::1%en0", "ff02::1",
		"2001::1", "2001:db8::1", "2002:7f00:1::1", "3fff::1", "2606:4700::1%lo0",
	} {
		answer = []netip.Addr{good[0], netip.MustParseAddr(bad)}
		if ips, retry, err := resolveHTTP(t.Context(), o, lookup); err == nil || retry || len(ips) != 0 {
			t.Errorf("mixed answer containing %s must block the whole request: %v %t %v", bad, ips, retry, err)
		}
	}
	failure = errors.New("PRIVATE DNS diagnostic")
	if ips, retry, err := resolveHTTP(t.Context(), o, lookup); err == nil || !retry || strings.Contains(err.Error(), "PRIVATE") || len(ips) != 0 {
		t.Fatalf("unexpected lookup failure: %v %t %v", ips, retry, err)
	}
}
