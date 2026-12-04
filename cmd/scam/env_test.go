package main

import (
	"testing"
	"time"
)

func TestEnvFloat32(t *testing.T) {
	tests := []struct {
		raw  string
		want float32
	}{
		{"", 20},
		{"  ", 20},
		{"35.5", 35.5},
		{" 50 ", 50},
		{"0", 20},
		{"-1", 20},
		{"fast", 20},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			t.Setenv("SCAM_TEST_FLOAT", tt.raw)
			if got := envFloat32("SCAM_TEST_FLOAT", 20); got != tt.want {
				t.Errorf("envFloat32(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestEnvInt(t *testing.T) {
	tests := []struct {
		raw  string
		want int
	}{
		{"", 40},
		{"100", 100},
		{" 7 ", 7},
		{"0", 40},
		{"-3", 40},
		{"1.5", 40},
		{"many", 40},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			t.Setenv("SCAM_TEST_INT", tt.raw)
			if got := envInt("SCAM_TEST_INT", 40); got != tt.want {
				t.Errorf("envInt(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestResolveRorRefreshInterval(t *testing.T) {
	tests := []struct {
		raw  string
		want time.Duration
	}{
		{"", defaultRorRefreshInterval},
		{"off", 0},
		{"DISABLED", 0},
		{"0", 0},
		{"30m", 30 * time.Minute},
		{"2h", 2 * time.Hour},
		{"30s", defaultRorRefreshInterval}, // under the one-minute floor
		{"soon", defaultRorRefreshInterval},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			t.Setenv("ROR_REFRESH_INTERVAL", tt.raw)
			if got := resolveRorRefreshInterval(); got != tt.want {
				t.Errorf("resolveRorRefreshInterval(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}
