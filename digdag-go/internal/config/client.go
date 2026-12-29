package config

import (
	"errors"
	"net/url"
	"strings"

	"github.com/magiconair/properties"
)

// A property change can select a new API server but cannot also move an
// existing credential. A custom header may be a credential under any name.
type clientHeader struct{ endpoint, value string }
type clientHeaders map[string]clientHeader

func (h clientHeaders) collect(layer *properties.Properties) error {
	endpoint, set := layer.Get("client.http.endpoint")
	if !set {
		endpoint = defaultClientEndpoint
	}
	var seen map[string]bool
	for _, key := range layer.Keys() {
		name, ok := strings.CutPrefix(key, "client.http.headers.")
		if !ok {
			continue
		}
		value, _ := layer.Get(key)
		name, err := APIHeader(name, value, true)
		if err != nil {
			return err
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		if seen[name] {
			return errors.New("duplicate client header in one configuration source")
		}
		seen[name] = true
		h[name] = clientHeader{endpoint, value}
	}
	return nil
}

const defaultClientEndpoint = "http://127.0.0.1:65432"

func clientOrigin(raw string) (string, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err == nil && (u.EscapedPath() == "" || u.EscapedPath() == "/") && !strings.ContainsAny(raw, "?#") {
		o, ok := parseOrigin(u)
		if ok && (o.LoopbackHTTP() || o.Scheme == "https" && (!o.IP.IsValid() || o.IP.IsLoopback() || ServiceAddress(o.IP))) {
			return o.key(), nil
		}
	}
	return "", errors.New("expected an HTTPS endpoint or HTTP on numeric loopback, without credentials, path, query or fragment")
}

// ClientTarget resolves the final -e and -H winners before even a version
// request. Explicit command headers belong to this invocation's destination.
func (s Settings) ClientTarget() (string, map[string]string, error) {
	raw := s.Endpoint
	if raw == "" {
		raw = defaultClientEndpoint
	}
	base, err := clientOrigin(raw)
	if err != nil {
		return "", nil, err
	}
	headers := s.Headers
	if len(s.clientHeaders) != 0 {
		headers = make(map[string]string, len(s.clientHeaders)+len(s.Headers))
		for name, header := range s.clientHeaders {
			if _, overridden := s.Headers[name]; overridden {
				continue
			}
			if origin, err := clientOrigin(header.endpoint); err != nil || origin != base {
				return "", nil, errors.New("client header belongs to another endpoint; configure the endpoint and headers together")
			}
			headers[name] = header.value
		}
		for name, value := range s.Headers {
			headers[name] = value
		}
	}
	return base, headers, nil
}
