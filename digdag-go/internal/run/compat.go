package run

import (
	"net/url"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// CheckOptions checks literal restrictions only. In particular it never
// constructs a request, resolves a secret, or looks up an executable.
func CheckOptions(op string, all *config.Object, settings *config.HTTPSettings, issue func(string)) {
	if mounts, err := all.Nested("_secrets"); err != nil {
		issue("invalid _secrets mapping")
	} else if ns := mountNamespace[op]; ns != "" && mounts != nil && mounts.Has(ns) {
		issue("unsupported _secrets mount for " + ns)
	}
	switch op {
	case "sh", "py", "rb", "embulk":
		if spec, ok := all.Get("docker").(*config.Object); ok {
			for _, key := range []string{"pull_always", "selinux"} {
				if text, _ := spec.Get(key).(string); strings.Contains(text, "${") {
					spec = spec.Without(key)
				}
			}
			if spec != all.Get("docker") {
				all = config.Merge(all)
				all.Set("docker", spec)
			}
			if _, err := readDocker(all); err != nil {
				issue("invalid docker settings")
			}
		}
		if op == "sh" && all.Has("shell") {
			if _, err := shellArgs(all, ""); err != nil {
				issue("invalid shell arguments")
			}
		}
	case "http", "http_call":
		proxied := settings != nil && settings.Proxy != ""
		if proxy, ok := all.Get("proxy").(*config.Object); ok {
			if on, _ := config.Boolean(proxy.Get("enabled")); on {
				if selected, err := settings.InspectTaskProxy(proxy, op == "http_call"); err != nil {
					issue(err.Error())
				} else {
					settings, proxied = selected, true
				}
			}
		}
		if proxied && op == "http_call" && !settings.ProxyCalls {
			issue("not supported with config.http.proxy.enabled or config.http.proxy.from_env unless config.http_call.proxy.enabled=true")
			return
		}
		raw, _ := all.Get("_command").(string)
		if proxied && len(raw) >= 5 && strings.EqualFold(raw[:5], "http:") {
			issue("requires HTTPS with a CONNECT proxy")
			return
		}
		if raw == "" {
			return
		}
		if strings.Contains(raw, "${") {
			// Even with a templated path we can check a literal origin.
			scheme, rest, ok := strings.Cut(raw, "://")
			if !ok || strings.Contains(scheme, "${") {
				return
			}
			if i := strings.IndexAny(rest, "/?#"); i >= 0 {
				rest = rest[:i]
			}
			if strings.Contains(rest, "${") && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")) {
				return
			}
			raw = scheme + "://" + rest
		}
		u, err := url.Parse(raw)
		var dest config.HTTPOrigin
		if err == nil {
			dest, err = httpAddress(u, settings, op == "http_call")
		}
		if err == config.ErrProxyLoopback {
			issue(err.Error())
			return
		}
		if err != nil {
			prefix := "config." + op + "."
			if proxied && settings.ProxyPublic {
				issue("URL requires a public HTTPS origin in " + prefix + "allowed_origins, without credentials or fragment")
				return
			}
			grants := prefix + "allowed_origins or " + prefix + "allowed_private_origins (HTTPS only)"
			if proxied {
				issue("URL requires an HTTPS origin in " + grants + ", without credentials or fragment")
			} else {
				issue("URL requires HTTP on numeric loopback or an origin in " + grants + ", without credentials or fragment")
			}
		} else if publicPlaintext(dest) {
			// Implicit credentials and evaluated expressions are checked at dispatch.
			headers, _ := all.Get("headers").([]any)
			for _, entry := range headers {
				if h, ok := entry.(*config.Object); ok && len(h.Fields) == 1 {
					f := h.Fields[0]
					if text, ok := f.Value.(string); ok && text != "" && (strings.EqualFold(f.Key, "Cookie") || strings.EqualFold(f.Key, "Authorization")) {
						issue("use HTTPS for remote credentials")
						break
					}
				}
			}
		}
	}
}
