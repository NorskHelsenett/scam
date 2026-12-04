package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestValidateEndpointURL(t *testing.T) {
	cases := []struct {
		raw string
		ok  bool
	}{
		// unset: feature disabled
		{"", true},
		{"https://spam.example.test", true},
		// in-cluster plain http is allowed
		{"http://spam.scam.svc.cluster.local:8080", true},
		{"https://ror.example.test/api/", true},
		// no scheme, wrong scheme, no host, typo, unparseable, relative
		{"spam.example.test", false},
		{"ftp://spam.example.test", false},
		{"https://", false},
		{"http//spam.example.test", false},
		{"https://spam example.test", false},
		{"/api/scam", false},
	}
	for _, tc := range cases {
		err := validateEndpointURL(tc.raw)
		if (err == nil) != tc.ok {
			t.Errorf("validateEndpointURL(%q) err = %v, want ok=%v", tc.raw, err, tc.ok)
		}
	}
}

func TestRorClusterURL(t *testing.T) {
	cases := []struct{ endpoint, id, want string }{
		{"https://ror.example.test", "t-sb-001", "https://ror.example.test/v1/clusters/t-sb-001"},
		{"https://ror.example.test/", "t-sb-001", "https://ror.example.test/v1/clusters/t-sb-001"},
		{"https://ror.example.test", "a/b", "https://ror.example.test/v1/clusters/a%2Fb"},
		{"https://ror.example.test", "x?y#z", "https://ror.example.test/v1/clusters/x%3Fy%23z"},
		{"https://ror.example.test", "../admin", "https://ror.example.test/v1/clusters/..%2Fadmin"},
	}
	for _, tc := range cases {
		if got := rorClusterURL(tc.endpoint, tc.id); got != tc.want {
			t.Errorf("rorClusterURL(%q, %q) = %q, want %q", tc.endpoint, tc.id, got, tc.want)
		}
	}
}

func TestTruncateRuneBoundary(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("no truncation expected, got %q", got)
	}
	if got := truncate("abcdef", 3); got != "abc…" {
		t.Errorf("ascii: got %q", got)
	}
	// "æøå" is 6 bytes (2 each). Cutting at 3 bytes would split "ø".
	got := truncate("æøå", 3)
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8: %q", got)
	}
	if got != "æ…" {
		t.Errorf("got %q, want %q", got, "æ…")
	}
	// 4-byte rune at the cut point.
	s := "a" + strings.Repeat("😀", 3)
	for n := 1; n < len(s); n++ {
		if out := truncate(s, n); !utf8.ValidString(out) {
			t.Errorf("truncate(%q, %d) = %q: invalid UTF-8", s, n, out)
		}
	}
}
