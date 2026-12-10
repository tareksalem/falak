package main

import "testing"

func TestIsLoopbackBind(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:9090", true},
		{"[::1]:9090", true},
		{"localhost:9090", true},
		{":9090", false},        // bare port = all interfaces
		{"0.0.0.0:9090", false}, // explicit wildcard
		{"[::]:9090", false},    // IPv6 wildcard
		{"192.168.1.10:9090", false},
		{"10.0.0.5:9090", false},
		{"/run/falak.sock", false}, // unparseable -> fail safe to non-loopback
	}
	for _, tc := range tests {
		if got := isLoopbackBind(tc.addr); got != tc.want {
			t.Errorf("isLoopbackBind(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}
