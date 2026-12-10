package main

import "net"

// isLoopbackBind reports whether the API listen address binds ONLY the loopback
// interface (safe default: unreachable from the network). An empty host, or any
// wildcard (0.0.0.0, ::, or a bare ":9090"), binds all interfaces and is NOT
// loopback. A named host is resolved; it counts as loopback only if every
// resolved address is a loopback IP.
//
// This is the M2 "safe default": the daemon binds 127.0.0.1 unless the operator
// explicitly asks for a routable address, so a stranger who can reach the box
// cannot reach a plaintext, unauthenticated API by default.
func isLoopbackBind(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// Unparseable (e.g. a unix socket path or a bare host) — treat as
		// non-loopback so we fail safe toward warning, not toward silence.
		return false
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	// A hostname: loopback only if it resolves exclusively to loopback IPs.
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if !ip.IsLoopback() {
			return false
		}
	}
	return true
}
