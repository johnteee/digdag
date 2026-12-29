package config

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
)

const (
	httpOriginsKey            = "config.http.allowed_origins"
	httpPrivateOriginsKey     = "config.http.allowed_private_origins"
	httpCallOriginsKey        = "config.http_call.allowed_origins"
	httpCallPrivateOriginsKey = "config.http_call.allowed_private_origins"
	httpProxyEnabled          = "config.http.proxy.enabled"
	httpProxyFromEnv          = "config.http.proxy.from_env"
	httpCallProxyEnabled      = "config.http_call.proxy.enabled"
	httpProxyHost             = "config.http.proxy.host"
	httpProxyPort             = "config.http.proxy.port"
	httpProxyTLS              = "config.http.proxy.tls"
	httpProxyPublic           = "config.http.proxy.public"
	httpAllowedProxies        = "config.http.allowed_proxies"
	httpAllowedPrivateProxies = "config.http.allowed_private_proxies"
	httpAllowedPublicProxies  = "config.http.allowed_public_proxies"
	httpAllowUserProxy        = "config.http.allow_user_proxy"
)

func localProxy(scheme, authority string) (netip.AddrPort, bool) {
	addr, err := netip.ParseAddrPort(authority)
	ip := addr.Addr()
	return addr, err == nil && (scheme == "http" || scheme == "https") && addr.Port() != 0 &&
		ip.IsLoopback() && !ip.Is4In6() && ip.Zone() == ""
}

// Parse the raw authority, without decoding escapes or discarding userinfo.
func remoteProxy(scheme, authority string, public bool) (HTTPOrigin, bool) {
	u := url.URL{Scheme: scheme, Host: authority}
	proxy, ok := parseRemoteTLSOrigin(&u, public)
	return proxy, ok && u.Port() != ""
}

// Snapshot Java's first nonblank HTTPS proxy at startup. Never try a lower
// priority value or a direct connection if the selected value is invalid.
func (h *HTTPSettings) setEnvProxy(p *inputProperties, mode string) error {
	for _, key := range [...]string{httpProxyEnabled, httpProxyHost, httpProxyPort, httpProxyTLS, httpProxyPublic} {
		if _, set := p.Get(key); set {
			return errors.New("config.http.proxy.from_env cannot be combined with " + key)
		}
	}
	for _, name := range [...]string{"https_proxy", "HTTPS_PROXY", "http_proxy", "HTTP_PROXY"} {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			continue
		}
		// Keep the entire authority for validation. Never strip credentials,
		// decode escapes or return parser errors containing the input.
		scheme, authority, _ := strings.Cut(raw, "://")
		authority = strings.TrimSuffix(authority, "/")
		if mode != "true" {
			public := mode == "public_tls"
			proxy, ok := remoteProxy(scheme, authority, public)
			if !ok {
				if public {
					return errors.New("config.http.proxy.from_env=public_tls requires an https:// public IP or fully qualified DNS name with an explicit port")
				}
				return errors.New("config.http.proxy.from_env=private_tls requires an https:// private IP or fully qualified DNS name with an explicit port")
			}
			h.Proxy = net.JoinHostPort(proxy.Host, proxy.Port)
			h.ProxyTLS = true
			h.ProxyPublic = public
			return nil
		}
		addr, ok := localProxy(scheme, authority)
		if !ok {
			return errors.New("config.http.proxy.from_env requires an http:// or https:// numeric loopback proxy with an explicit port")
		}
		h.Proxy = addr.String()
		h.ProxyTLS = scheme == "https"
		return nil
	}
	return errors.New("config.http.proxy.from_env requires a nonempty https_proxy, HTTPS_PROXY, http_proxy or HTTP_PROXY")
}

func (h *HTTPSettings) setProxy(p *inputProperties) error {
	if p.envPolicy[httpProxyHost] || p.envPolicy[httpProxyPort] || p.envPolicy[httpProxyTLS] {
		return errors.New("set config.http.proxy.* in a properties file or with -X, not DIGDAG_CONFIG")
	}
	host, _ := p.Get(httpProxyHost)
	host = strings.TrimSpace(host)
	ip, err := netip.ParseAddr(host)
	switch {
	case err != nil && dnsName(host) && !strings.EqualFold(host, "localhost"):
		host = strings.ToLower(host)
	case err != nil || ip.Is4In6() || ip.Zone() != "":
		return errors.New("config.http.proxy.host requires an IP address or fully qualified DNS name")
	case h.ProxyPublic && !PublicAddress(ip):
		return errors.New("config.http.proxy.host must be public with config.http.proxy.public=true")
	case !h.ProxyPublic && !ip.IsLoopback() && !ip.IsPrivate():
		return errors.New("config.http.proxy.host requires a numeric loopback, private IP or fully qualified DNS name")
	default:
		host = ip.String()
	}
	port, _ := p.Get(httpProxyPort)
	n, err := strconv.ParseUint(strings.TrimSpace(port), 10, 16)
	if err != nil || n == 0 {
		return errors.New("config.http.proxy.port requires a port from 1 to 65535")
	}
	if raw, ok := p.Get(httpProxyTLS); ok {
		h.ProxyTLS, err = propertyBool(httpProxyTLS, raw)
		if err != nil {
			return err
		}
	}
	if !ip.IsLoopback() && !h.ProxyTLS {
		return errors.New("a remote proxy requires config.http.proxy.tls=true")
	}
	h.Proxy = net.JoinHostPort(host, strconv.FormatUint(n, 10))
	return nil
}

func (h *HTTPSettings) setTaskProxies(p *inputProperties, key, value string) error {
	if p.envPolicy[key] || p.envPolicy[httpAllowUserProxy] {
		return errors.New("set task proxy policy in a properties file or with -X, not DIGDAG_CONFIG")
	}
	if strings.TrimSpace(value) == "" {
		return nil
	}
	if raw, set := p.Get(httpAllowUserProxy); set && !strings.EqualFold(strings.TrimSpace(raw), "true") {
		return errors.New(key + " conflicts with config.http.allow_user_proxy=false")
	}
	public := key == httpAllowedPublicProxies
	var other []string
	if h.Origins != nil {
		if public {
			other = h.Origins.PrivateTaskProxies
		} else {
			other = h.Origins.PublicTaskProxies
		}
	}
	var grants []string
	for entry := range strings.SplitSeq(value, ",") {
		scheme, authority, _ := strings.Cut(strings.TrimSpace(entry), "://")
		if key != httpAllowedProxies {
			proxy, ok := remoteProxy(scheme, authority, public)
			if !ok {
				return errors.New(key + " requires exact https:// IP addresses of the specified class or fully qualified DNS names with explicit ports")
			}
			if _, found := slices.BinarySearch(other, proxy.key()); found {
				return errors.New(httpAllowedPrivateProxies + " and " + httpAllowedPublicProxies + " must not overlap")
			}
			grants = append(grants, proxy.key())
			continue
		}
		addr, ok := localProxy(scheme, authority)
		if !ok {
			return errors.New("config.http.allowed_proxies requires exact http:// or https:// numeric loopback addresses with explicit ports")
		}
		grants = append(grants, scheme+"://"+addr.String())
	}
	slices.Sort(grants)
	if h.Origins == nil {
		h.Origins = &HTTPOrigins{}
	}
	switch key {
	case httpAllowedPublicProxies:
		h.Origins.PublicTaskProxies = slices.Compact(grants)
	case httpAllowedPrivateProxies:
		h.Origins.PrivateTaskProxies = slices.Compact(grants)
	default:
		h.Origins.TaskProxies = slices.Compact(grants)
	}
	return nil
}

func (o *HTTPOrigins) taskProxyKey() string {
	if o != nil {
		if len(o.TaskProxies) != 0 {
			return httpAllowedProxies
		}
		if len(o.PrivateTaskProxies) != 0 {
			return httpAllowedPrivateProxies
		}
		if len(o.PublicTaskProxies) != 0 {
			return httpAllowedPublicProxies
		}
	}
	return ""
}

// WithTaskProxy applies an enabled task selection to this request only.
// The worker's settings are shared by concurrent tasks and nested calls.
func (h *HTTPSettings) WithTaskProxy(proxy *Object, call bool) (*HTTPSettings, error) {
	return h.taskProxy(proxy, call, false)
}

// InspectTaskProxy checks literal fields offline. A representative matching
// route is only for checking the destination, never for dispatch.
func (h *HTTPSettings) InspectTaskProxy(proxy *Object, call bool) (*HTTPSettings, error) {
	return h.taskProxy(proxy, call, true)
}

func (h *HTTPSettings) taskProxy(proxy *Object, call, inspect bool) (*HTTPSettings, error) {
	if call || h == nil || h.Proxy != "" || h.Origins.taskProxyKey() == "" {
		return nil, errors.New("unsupported proxy.enabled: only http> with config.http.allowed_proxies, config.http.allowed_private_proxies or config.http.allowed_public_proxies may select a proxy")
	}
	for _, f := range proxy.Fields {
		switch f.Key {
		case "enabled", "host", "port", "tls":
		default:
			return nil, errors.New("unsupported proxy option: use only enabled, host, port and tls")
		}
	}
	dynamic := func(v any) bool {
		text, _ := v.(string)
		return inspect && strings.Contains(text, "${")
	}
	var scheme, host, port string
	if v := proxy.Get("tls"); !dynamic(v) {
		tls, err := Boolean(v)
		if err != nil {
			return nil, errors.New("invalid proxy.tls")
		}
		scheme = "http"
		if tls {
			scheme = "https"
		}
	}
	if v := proxy.Get("host"); !dynamic(v) {
		host, _ = v.(string)
		if ip, err := netip.ParseAddr(host); err == nil {
			host = ip.String()
		} else if dnsName(host) {
			host = strings.ToLower(host)
		} else {
			return nil, errors.New("proxy requires a numeric loopback or authorized remote IP address or fully qualified DNS name")
		}
	}
	if v := proxy.Get("port"); !dynamic(v) {
		var n int64
		switch v := v.(type) {
		case int64:
			n = v
		case string:
			p, err := strconv.ParseUint(strings.TrimSpace(v), 10, 16)
			if err == nil {
				n = int64(p)
			}
		}
		if n < 1 || n > 65535 {
			return nil, errors.New("proxy requires a port from 1 to 65535")
		}
		port = strconv.FormatInt(n, 10)
	}
	// A dynamic selection can only rule out a destination if every
	// possible route forbids it. Check the least restrictive class first.
	var exact string
	if scheme != "" && host != "" && port != "" {
		exact = scheme + "://" + net.JoinHostPort(host, port)
	}
	o := h.Origins
	for _, group := range [...]struct {
		grants []string
		public bool
	}{{o.TaskProxies, false}, {o.PrivateTaskProxies, false}, {o.PublicTaskProxies, true}} {
		grant := exact
		if exact != "" {
			if _, ok := slices.BinarySearch(group.grants, exact); !ok {
				continue
			}
		} else {
			grant = possibleTaskProxy(group.grants, scheme, host, port)
			if grant == "" {
				continue
			}
		}
		selected := *h
		scheme, selected.Proxy, _ = strings.Cut(grant, "://")
		selected.ProxyTLS, selected.ProxyPublic = scheme == "https", group.public
		return &selected, nil
	}
	return nil, errors.New("proxy host, port and tls must match an entry in config.http.allowed_proxies, config.http.allowed_private_proxies or config.http.allowed_public_proxies")
}

func possibleTaskProxy(grants []string, scheme, host, port string) string {
	for _, grant := range grants {
		s, addr, _ := strings.Cut(grant, "://")
		h, p, _ := net.SplitHostPort(addr)
		if (scheme == "" || s == scheme) && (host == "" || h == host) && (port == "" || p == port) {
			return grant
		}
	}
	return ""
}

// ProxyEndpoint returns the enabled proxy's identity, not a DNS snapshot.
// A DNS answer cannot change the administrator's choice of address class.
func (h *HTTPSettings) ProxyEndpoint() HTTPOrigin {
	host, port, _ := net.SplitHostPort(h.Proxy)
	ip, _ := netip.ParseAddr(host)
	return HTTPOrigin{Host: host, Port: port, IP: ip, private: !h.ProxyPublic}
}

// HTTPOrigins is deployment policy, never part of the workflow parameters.
// Calls and PrivateCalls grant code execution, independently of data access.
// Omit absent private grants to preserve older execution fingerprints.
type HTTPOrigins struct {
	Requests, Calls    []string
	PrivateRequests    []string `json:",omitempty"`
	PrivateCalls       []string `json:",omitempty"`
	TaskProxies        []string `json:",omitempty"` // independent of origin grants; bind pending work to both
	PrivateTaskProxies []string `json:",omitempty"`
	PublicTaskProxies  []string `json:",omitempty"`
}

func (g *HTTPOrigins) lists(call bool) (public, private []string) {
	if call {
		return g.Calls, g.PrivateCalls
	}
	return g.Requests, g.PrivateRequests
}

// HTTPOrigin identifies an authority, not the address selected by DNS.
type HTTPOrigin struct {
	Scheme, Host, Port string
	IP                 netip.Addr // valid only for a literal address
	private            bool       // the grant determines the required DNS answer class
}

func (o HTTPOrigin) key() string {
	return o.Scheme + "://" + net.JoinHostPort(o.Host, o.Port)
}

func (o HTTPOrigin) LoopbackHTTP() bool {
	return o.Scheme == "http" && o.IP.IsLoopback()
}

func (h *HTTPSettings) setOrigins(key, value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	// Within each operator the grant, never the DNS reply, selects the
	// address class. Properties can arrive in either order.
	call := key == httpCallOriginsKey || key == httpCallPrivateOriginsKey
	private := key == httpPrivateOriginsKey || key == httpCallPrivateOriginsKey
	var other []string
	if h.Origins != nil {
		publicList, privateList := h.Origins.lists(call)
		other = privateList
		if private {
			other = publicList
		}
	}
	var origins []string
	for entry := range strings.SplitSeq(value, ",") {
		raw := strings.TrimSpace(entry)
		u, err := url.Parse(raw)
		if err != nil || u.Path != "" || strings.ContainsAny(raw, "?#") {
			return errors.New("expected exact origins without paths, queries or fragments")
		}
		var o HTTPOrigin
		var ok bool
		if private {
			o, ok = parseRemoteTLSOrigin(u, false)
			if !ok {
				return errors.New("expected an exact HTTPS origin with a DNS name, RFC 1918 address or IPv6 ULA")
			}
		} else {
			o, ok = parseHTTPOrigin(u)
			if !ok || call && o.Scheme != "https" {
				return errors.New("invalid or non-public HTTP origin")
			}
		}
		if o.LoopbackHTTP() {
			continue // already allowed, even without settings
		}
		origin := o.key()
		if _, found := slices.BinarySearch(other, origin); found {
			if call {
				return errors.New(httpCallOriginsKey + " and " + httpCallPrivateOriginsKey + " must not overlap")
			}
			return errors.New(httpOriginsKey + " and " + httpPrivateOriginsKey + " must not overlap")
		}
		origins = append(origins, origin)
	}
	if len(origins) == 0 {
		return nil
	}
	slices.Sort(origins)
	origins = slices.Compact(origins)
	if h.Origins == nil {
		h.Origins = &HTTPOrigins{}
	}
	switch key {
	case httpCallOriginsKey:
		h.Origins.Calls = origins
	case httpCallPrivateOriginsKey:
		h.Origins.PrivateCalls = origins
	case httpPrivateOriginsKey:
		h.Origins.PrivateRequests = origins
	default:
		h.Origins.Requests = origins
	}
	return nil
}

var ErrProxyLoopback = errors.New("loopback destinations are not allowed through a remote proxy")

// Destination is shared by check --compat and the sender. It performs no I/O.
func (h *HTTPSettings) Destination(u *url.URL, call bool) (HTTPOrigin, error) {
	o, ok := parseOrigin(u)
	if h != nil && h.Proxy != "" {
		if call && !h.ProxyCalls {
			return HTTPOrigin{}, errors.New("http_call> is not supported with config.http.proxy.enabled or config.http.proxy.from_env unless config.http_call.proxy.enabled=true")
		}
		if u.Scheme != "https" {
			if call {
				return HTTPOrigin{}, errors.New("http_call> requires HTTPS with a CONNECT proxy")
			}
			return HTTPOrigin{}, errors.New("http> requires HTTPS with a CONNECT proxy")
		}
		// CONNECT to loopback would reach the proxy's host, not the worker.
		if ok && (o.Host == "localhost" || o.IP.IsLoopback()) && !h.ProxyEndpoint().IP.IsLoopback() {
			return HTTPOrigin{}, ErrProxyLoopback
		}
	}
	if ok && o.LoopbackHTTP() {
		return o, nil
	}
	if ok && h != nil && h.Origins != nil {
		// Literal addresses were checked when the exact grant was loaded.
		key := o.key()
		public, private := h.Origins.lists(call)
		if _, found := slices.BinarySearch(public, key); found {
			return o, nil
		}
		if !h.ProxyPublic {
			if _, found := slices.BinarySearch(private, key); found {
				o.private = true
				return o, nil
			}
		}
	}
	if h != nil && h.Proxy != "" {
		if h.ProxyPublic {
			return HTTPOrigin{}, errors.New("a public proxy requires an explicitly allowed public HTTPS origin, without credentials or fragment")
		}
		if call {
			return HTTPOrigin{}, errors.New("http_call> proxy requires an explicitly allowed HTTPS origin, without credentials or fragment")
		}
		return HTTPOrigin{}, errors.New("http> proxy requires an explicitly allowed HTTPS origin, without credentials or fragment")
	}
	if call {
		return HTTPOrigin{}, errors.New("http_call> requires HTTP on a numeric loopback address or an explicitly allowed HTTPS origin, without credentials or fragment")
	}
	return HTTPOrigin{}, errors.New("http> requires HTTP on a numeric loopback address or an explicitly allowed origin, without credentials or fragment")
}

// CheckDNS validates one answer against the grant, not against the union
// of address classes. Resolvers may represent IPv4 as mapped IPv6.
func (o HTTPOrigin) CheckDNS(ip netip.Addr) error {
	if o.private {
		if ip.Zone() != "" || !ip.Unmap().IsPrivate() {
			return errors.New("http> DNS returned a non-private address")
		}
	} else if !PublicAddress(ip) {
		return errors.New("http> DNS returned a non-public address")
	}
	return nil
}

func parseHTTPOrigin(u *url.URL) (HTTPOrigin, bool) {
	o, ok := parseOrigin(u)
	return o, ok && (!o.IP.IsValid() || o.IP.IsLoopback() || PublicAddress(o.IP))
}

func parseRemoteTLSOrigin(u *url.URL, public bool) (HTTPOrigin, bool) {
	o, ok := parseOrigin(u)
	if !ok || o.Scheme != "https" || o.Host == "localhost" || o.IP.Is4In6() {
		return HTTPOrigin{}, false
	}
	if !o.IP.IsValid() {
		return o, true // DNS answers are checked at dispatch.
	}
	if public {
		return o, PublicAddress(o.IP)
	}
	return o, o.IP.IsPrivate()
}

// Syntax and canonical authority are shared. The CLI and workflow operators
// have separate rules for which addresses they may contact.
func parseOrigin(u *url.URL) (HTTPOrigin, bool) {
	var o HTTPOrigin
	if u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return o, false
	}
	o.Scheme = u.Scheme
	switch o.Scheme {
	case "http":
		o.Port = "80"
	case "https":
		o.Port = "443"
	default:
		return o, false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return o, false
		}
		o.Port = strconv.FormatUint(n, 10)
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is6() != strings.HasPrefix(u.Host, "[") || ip.Zone() != "" {
			return o, false
		}
		o.Host, o.IP = ip.String(), ip
	} else {
		if strings.HasPrefix(u.Host, "[") || !dnsName(host) {
			return o, false
		}
		o.Host = strings.ToLower(host)
	}
	return o, true
}

// Accept ASCII DNS names (including A-labels), not search names, address
// shorthand or a trailing dot. Lookup will explicitly request an absolute name.
func dnsName(host string) bool {
	if len(host) > 253 {
		return false
	}
	var last string
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
		last = label
	}
	return strings.EqualFold(host, "localhost") || last != host && last[0] > '9' && !strings.EqualFold(last, "localhost") && !strings.EqualFold(last, "local")
}

// IsGlobalUnicast includes private, shared, documentation and reserved space.
// Restrict IPv6 to allocated global unicast space and exclude transition ranges.
var specialHTTPNetworks = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3ffe::/16"), netip.MustParsePrefix("3fff::/20"),
}

func PublicAddress(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && ip.As16()[0]&0xe0 != 0x20 {
		return false
	}
	for _, prefix := range specialHTTPNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
