package server

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// The caller has already authorized the host and port. Resolve an absolute
// name once per connection and check the entire answer before the first dial.
func serviceIPs(ctx context.Context, host string, lookup func(context.Context, string, string) ([]netip.Addr, error)) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() == "" && (ip.IsLoopback() || config.ServiceAddress(ip)) {
			return []netip.Addr{ip}, nil
		}
		return nil, errors.New("invalid service address")
	}
	if host == "localhost" {
		// History can use either family. The workers pin localhost to IPv4.
		return []netip.Addr{netip.IPv6Loopback(), netip.AddrFrom4([4]byte{127, 0, 0, 1})}, nil
	}
	ips, err := lookup(ctx, "ip", host+".")
	if err != nil || len(ips) == 0 {
		return nil, errors.New("service DNS lookup failed")
	}
	for _, ip := range ips {
		if !config.ServiceAddress(ip) {
			return nil, errors.New("service DNS returned a forbidden address")
		}
	}
	return ips, nil
}

// Keep the configured name for TLS, even when dialing a numeric peer.
func dialService(ctx context.Context, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := serviceIPs(ctx, host, net.DefaultResolver.LookupNetIP)
	if err != nil {
		return nil, err
	}
	return dialIPs(ctx, ips, port)
}

func dialIPs(ctx context.Context, ips []netip.Addr, port string) (net.Conn, error) {
	for i, ip := range ips {
		var d net.Dialer
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(ips) {
			d.Timeout = time.Until(deadline) / time.Duration(len(ips)-i)
		}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("service connection failed")
}
