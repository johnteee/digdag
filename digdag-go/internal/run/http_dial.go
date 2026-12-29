package run

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Only peers are dialed. CONNECT names a checked destination IP, never a
// hostname for the proxy to resolve. TLS still authenticates both identities.
type httpRoute struct {
	peers        []netip.Addr
	port         string
	connect      string // empty for direct connections
	proxyTLSName string // empty for direct or plaintext loopback proxies
}

// Pin both answers across same-origin redirects, not across retries.
func resolveHTTPRoute(ctx context.Context, origin config.HTTPOrigin, opts *config.HTTPSettings, lookup func(context.Context, string, string) ([]netip.Addr, error)) (httpRoute, bool, error) {
	ips, retry, err := resolveHTTP(ctx, origin, lookup)
	if err != nil {
		return httpRoute{}, retry, err
	}
	if opts.Proxy == "" {
		return httpRoute{peers: ips, port: origin.Port}, false, nil
	}
	proxy := opts.ProxyEndpoint()
	peers, retry, err := resolveHTTP(ctx, proxy, lookup)
	if err != nil {
		if retry {
			return httpRoute{}, true, errors.New("http> proxy DNS lookup failed")
		}
		if opts.ProxyPublic {
			return httpRoute{}, false, errors.New("http> proxy DNS returned a non-public address")
		}
		return httpRoute{}, false, errors.New("http> proxy DNS returned a non-private address")
	}
	route := httpRoute{peers: peers, port: proxy.Port, connect: net.JoinHostPort(ips[0].Unmap().String(), origin.Port)}
	if opts.ProxyTLS {
		route.proxyTLSName = proxy.Host
	}
	return route, false, nil
}

func resolveHTTP(ctx context.Context, origin config.HTTPOrigin, lookup func(context.Context, string, string) ([]netip.Addr, error)) ([]netip.Addr, bool, error) {
	if origin.IP.IsValid() {
		return []netip.Addr{origin.IP}, false, nil
	}
	if origin.Host == "localhost" {
		return []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1}), netip.IPv6Loopback()}, false, nil
	}
	ips, err := lookup(ctx, "ip", origin.Host+".")
	if err != nil || len(ips) == 0 {
		return nil, true, errors.New("http> DNS lookup failed")
	}
	for _, ip := range ips {
		if err := origin.CheckDNS(ip); err != nil {
			return nil, false, err
		}
	}
	return ips, false, nil
}

func publicPlaintext(origin config.HTTPOrigin) bool {
	return origin.Scheme == "http" && !origin.IP.IsLoopback() && origin.Host != "localhost"
}

// The implicit http.* credentials apply to every task, even a public GET.
func (req *httpRequest) checkPlaintext(origin config.HTTPOrigin) error {
	if !publicPlaintext(origin) {
		return nil
	}
	if req.secrets.used || req.Authorization != "" {
		return errors.New("http> use HTTPS for remote secrets or authorization")
	}
	for _, h := range req.Headers {
		if strings.EqualFold(h[0], "Cookie") {
			return errors.New("http> use HTTPS for remote cookies")
		}
	}
	return nil
}

// On cancellation break the socket immediately, without trying to write
// close_notify through one or both TLS layers to an unresponsive peer.
func interruptHTTP(ctx context.Context, conn net.Conn) func() bool {
	return context.AfterFunc(ctx, func() {
		for c := conn; ; {
			secure, ok := c.(*tls.Conn)
			if !ok {
				c.Close()
				return
			}
			c = secure.NetConn()
		}
	})
}

// Only the checked IP and port go into CONNECT. The origin request, including
// its credentials, is written only after the end-to-end TLS handshake.
func connectHTTP(ctx context.Context, conn net.Conn, target string, retry bool) (bool, error) {
	stop := interruptHTTP(ctx, conn)
	defer stop()
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return retry, errors.New("http> proxy CONNECT write failed")
	}
	// Never read, store or echo a proxy error body. The caller closes the
	// socket on failure; on success the tunnel starts at the header boundary.
	limit := &io.LimitedReader{R: conn, N: 16 << 10}
	reader := bufio.NewReader(limit)
	resp, err := http.ReadResponse(reader, &http.Request{Method: "CONNECT"})
	if err != nil {
		var socket *net.OpError
		if limit.N > 0 && (errors.As(err, &socket) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return retry, errors.New("http> proxy CONNECT read failed")
		}
		return false, errors.New("http> invalid proxy CONNECT response")
	}
	if resp.ProtoMajor != 1 || resp.ProtoMinor > 1 {
		return false, errors.New("http> invalid proxy CONNECT response")
	}
	if resp.StatusCode != http.StatusOK {
		_, poll := httpFailureKind(resp.StatusCode, retry)
		return resp.StatusCode >= 400 && resp.StatusCode < 600 && poll, fmt.Errorf("http> proxy CONNECT failed: %d", resp.StatusCode)
	}
	if reader.Buffered() != 0 {
		return false, errors.New("http> unexpected data before origin TLS handshake")
	}
	return false, nil
}

// No origin request has been sent on failure. Keep remote socket and certificate
// details out of history. The caller redacts legacy loopback diagnostics.
func dialHTTP(ctx context.Context, origin config.HTTPOrigin, route httpRoute, retry bool) (net.Conn, bool, error) {
	for i, ip := range route.peers {
		var d net.Dialer
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(route.peers) {
			d.Timeout = time.Until(deadline) / time.Duration(len(route.peers)-i)
		}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.Unmap().String(), route.port))
		if err != nil {
			if origin.LoopbackHTTP() {
				return nil, retry, err
			}
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if route.connect != "" {
			if route.proxyTLSName != "" {
				var poll bool
				conn, poll, err = httpTLS(ctx, conn, route.proxyTLSName, "http> proxy", retry)
				if err != nil {
					return nil, poll, err
				}
			}
			if poll, err := connectHTTP(ctx, conn, route.connect, retry); err != nil {
				conn.Close()
				return nil, poll, err
			}
		} else if origin.Scheme == "http" {
			return conn, false, nil
		}
		return httpTLS(ctx, conn, origin.Host, "http>", retry)
	}
	if route.connect != "" {
		return nil, retry, errors.New("http> proxy connection failed")
	}
	return nil, retry, errors.New("http> connection failed")
}

func httpTLS(ctx context.Context, conn net.Conn, host, label string, retry bool) (net.Conn, bool, error) {
	secure := tls.Client(conn, &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	})
	if err := secure.HandshakeContext(ctx); err != nil {
		conn.Close()
		var verification *tls.CertificateVerificationError
		if errors.As(err, &verification) {
			return nil, false, errors.New(label + " TLS certificate verification failed")
		}
		return nil, retry, errors.New(label + " TLS handshake failed")
	}
	return secure, false, nil
}
