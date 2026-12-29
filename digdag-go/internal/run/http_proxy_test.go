package run

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestHTTPProxyTLSCancel(t *testing.T) {
	client, proxy := net.Pipe()
	defer client.Close()
	defer proxy.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := httpTLS(ctx, client, "127.0.0.1", "http> proxy", false)
		result <- err
	}()
	proxy.SetReadDeadline(time.Now().Add(3 * time.Second))
	var first [1]byte
	if _, err := io.ReadFull(proxy, first[:]); err != nil || first[0] != 0x16 {
		t.Fatalf("expected a TLS handshake before CONNECT: %x %v", first, err)
	}
	cancel()
	select {
	case err := <-result:
		if err == nil || err.Error() != "http> proxy TLS handshake failed" {
			t.Fatalf("unexpected canceled handshake result: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not interrupt the blocked ClientHello")
	}
}

func TestHTTPProxyResponses(t *testing.T) {
	const target = "[fd00::9]:8443"
	const request = "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"
	for _, tc := range []struct {
		name, response, want string
		retry, poll          bool
	}{
		{"denied", "HTTP/1.1 403 PRIVATE\r\nContent-Length: 99\r\n\r\nPRIVATE", "403", true, false},
		{"auth", "HTTP/1.1 407 PRIVATE\r\n\r\n", "407", true, false},
		{"server", "HTTP/1.1 500 PRIVATE\r\n\r\n", "500", true, true},
		{"no retry", "HTTP/1.1 500 PRIVATE\r\n\r\n", "500", false, false},
		{"timeout", "HTTP/1.1 408 PRIVATE\r\n\r\n", "408", false, true},
		{"busy", "HTTP/1.1 429 PRIVATE\r\n\r\n", "429", false, true},
		{"redirect", "HTTP/1.1 302 Found\r\nLocation: http://PRIVATE\r\n\r\n", "302", true, false},
		{"malformed", "PRIVATE\r\n\r\n", "invalid", true, false},
		{"early data", "HTTP/1.1 200 OK\r\n\r\nPRIVATE", "unexpected data", true, false},
		{"oversize", "HTTP/1.1 200 OK\r\nX: " + strings.Repeat("x", 16384) + "\r\n\r\n", "invalid", true, false},
		{"cancel", "", "CONNECT", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, proxy := net.Pipe()
			defer client.Close()
			defer proxy.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan bool, 1)
			go func() {
				poll, err := connectHTTP(ctx, client, target, tc.retry)
				result <- poll == tc.poll && err != nil && strings.Contains(err.Error(), tc.want) && !strings.Contains(err.Error(), "PRIVATE")
			}()
			proxy.SetDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, len(request))
			if _, err := io.ReadFull(proxy, buf); err != nil || string(buf) != request {
				t.Fatalf("wrong CONNECT: %q, %v", buf, err)
			}
			if tc.response == "" {
				cancel()
			} else {
				go io.WriteString(proxy, tc.response)
			}
			select {
			case ok := <-result:
				if !ok {
					t.Fatal("wrong retry decision or unsafe proxy diagnostic")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("CONNECT blocked waiting for the proxy body or ignored cancellation")
			}
		})
	}
}
