package main

import "testing"

func TestListenAddr(t *testing.T) {
	for _, tc := range []struct{ host, port, want string }{
		{"", "", ":3000"},
		{"", "8080", ":8080"},
		{"127.0.0.1", "8082", "127.0.0.1:8082"},
		{"::1", "8082", "[::1]:8082"},
	} {
		t.Setenv("HOST", tc.host)
		t.Setenv("PORT", tc.port)
		if got := listenAddr(); got != tc.want {
			t.Errorf("HOST=%q PORT=%q: listens on %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}
}
