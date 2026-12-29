package config

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// ServiceAccess belongs to the executing process, not to workflow parameters.
// A shared protocol does not imply a shared trust boundary.
type ServiceAccess struct {
	PG, Database, PostgresParams, RedisParams, Mail, Notification Endpoints
	PGRootCert                                                    string
}

// Endpoints contains canonical host:port pairs, sorted for recovery and lookup.
type Endpoints []string

func (e *Endpoints) set(value string, smtp bool) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var entries Endpoints
	for entry := range strings.SplitSeq(value, ",") {
		raw := strings.TrimSpace(entry)
		host, port, err := net.SplitHostPort(raw)
		n, portErr := strconv.ParseUint(port, 10, 16)
		name := serviceHost(host)
		if err != nil || portErr != nil || n == 0 || name == "" || name == "localhost" && !smtp ||
			strings.HasPrefix(raw, "[") != strings.Contains(host, ":") {
			return errors.New("expected exact service host:port pairs")
		}
		entries = append(entries, net.JoinHostPort(name, strconv.FormatUint(n, 10)))
	}
	slices.Sort(entries)
	*e = slices.Compact(entries)
	return nil
}

// Allows checks the effective destination without DNS or credential access.
func (e Endpoints) Allows(host, port string) bool {
	if len(e) == 0 {
		return false
	}
	name := serviceHost(host)
	if name == "" {
		return false
	}
	_, ok := slices.BinarySearch(e, net.JoinHostPort(name, port))
	return ok
}

func serviceHost(host string) string {
	if ip, err := netip.ParseAddr(host); err == nil {
		if !ip.Is4In6() && ServiceAddress(ip) {
			return ip.String()
		}
	} else if dnsName(host) {
		return strings.ToLower(host)
	}
	return ""
}

// ServiceAddress admits public addresses, RFC 1918 and IPv6 unique local
// addresses. A DNS alias can never select a loopback or link-local receiver.
func ServiceAddress(ip netip.Addr) bool {
	return ip.Zone() == "" && (ip.Unmap().IsPrivate() || PublicAddress(ip))
}
