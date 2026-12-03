// Package dnsfix provides a Termux/Android-safe DNS resolver for the gateway.
//
// Standard Android lacks /etc/resolv.conf, so a natively compiled Go binary
// inside Termux must read $PREFIX/etc/resolv.conf instead. Cross-compiled
// binaries have no such luck, so this package also installs a pure-Go
// net.Resolver backed by whatever nameservers it can find, falling back to
// Cloudflare (1.1.1.1) and Google (8.8.8.8) public DNS when no resolv.conf
// exists at all.
package dnsfix

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// DefaultResolvConf is the standard Unix resolver configuration path.
const DefaultResolvConf = "/etc/resolv.conf"

// FallbackServers are used when no resolv.conf can be located.
var FallbackServers = []string{"1.1.1.1:53", "8.8.8.8:53"}

// ParseResolvConf reads nameserver directives from a resolv.conf file and
// returns them as host:port dial addresses. Comments, whitespace, and non-
// nameserver directives (such as "options" or "search") are ignored. IPv6
// addresses are bracketed so they are directly usable by net.Dial.
func ParseResolvConf(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("dnsfix: read %s: %w", path, err)
	}

	var servers []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr := normalizeServer(fields[1])
		if addr != "" {
			servers = append(servers, addr)
		}
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("dnsfix: no nameserver directives in %s", path)
	}
	return servers, nil
}

func normalizeServer(host string) string {
	if host == "" {
		return ""
	}
	// Bracket bare IPv6 literals so net.Dial accepts them.
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]:53"
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	if net.ParseIP(host) != nil {
		return net.JoinHostPort(host, "53")
	}
	return ""
}

// resolvCandidates returns resolv.conf paths in lookup order: an explicit
// path (when non-empty), /etc/resolv.conf, then $PREFIX/etc/resolv.conf.
func resolvCandidates(resolvPath string) []string {
	var paths []string
	if resolvPath != "" {
		paths = append(paths, resolvPath)
	}
	paths = append(paths, DefaultResolvConf)
	if prefix := os.Getenv("PREFIX"); prefix != "" {
		paths = append(paths, prefix+"/etc/resolv.conf")
	}
	return paths
}

// NewResolver builds a *net.Resolver that queries the nameservers from the
// first readable resolv.conf among the candidates, or the fallback public
// servers when none can be found. The returned resolver always uses the
// pure-Go DNS implementation so it works identically on Termux and in
// cross-compiled binaries.
func NewResolver(resolvPath string) *net.Resolver {
	var servers []string
	for _, path := range resolvCandidates(resolvPath) {
		parsed, err := ParseResolvConf(path)
		if err != nil {
			continue
		}
		servers = parsed
		break
	}
	if len(servers) == 0 {
		servers = FallbackServers
	}

	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	// Rotate across servers per connection so a dead primary does not stall
	// every lookup.
	var calls atomic.Uint64
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			idx := int(calls.Add(1)-1) % len(servers)
			return dialer.DialContext(ctx, network, servers[idx])
		},
	}
}

// InstallDefaultResolver replaces net.DefaultResolver with a resolver backed
// by the given resolv.conf path (or auto-detected candidates when empty), but
// only when the standard /etc/resolv.conf is missing. On ordinary Unix hosts
// the Go default resolver already works and is left untouched. It is safe to
// call from an init path or main; concurrent callers are serialized by
// assignment semantics and idempotent results.
func InstallDefaultResolver(resolvPath string) {
	if _, err := os.Stat(DefaultResolvConf); err == nil {
		return
	}
	net.DefaultResolver = NewResolver(resolvPath)
}

// ParsePort parses a TCP port number from a string, returning 0 when empty.
func ParsePort(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("dnsfix: invalid port %q", s)
	}
	return port, nil
}
