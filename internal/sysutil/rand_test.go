package sysutil

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestRandHexLengthAndEncoding(t *testing.T) {
	for _, n := range []int{1, 3, 4, 5, 8, 16} {
		got := RandHex(n)
		if len(got) != 2*n {
			t.Fatalf("RandHex(%d) length = %d, want %d (value %q)", n, len(got), 2*n, got)
		}
		if _, err := hex.DecodeString(got); err != nil {
			t.Fatalf("RandHex(%d) = %q is not valid hex: %v", n, got, err)
		}
	}
}

func TestRandHexNonPositive(t *testing.T) {
	for _, n := range []int{0, -1, -10} {
		if got := RandHex(n); got != "" {
			t.Fatalf("RandHex(%d) = %q, want empty string", n, got)
		}
	}
}

func TestRandIDFormatting(t *testing.T) {
	got := RandID("sess_", 8)
	if !strings.HasPrefix(got, "sess_") {
		t.Fatalf("RandID(%q, 8) = %q, missing prefix", "sess_", got)
	}
	suffix := strings.TrimPrefix(got, "sess_")
	if len(suffix) != 16 {
		t.Fatalf("RandID(%q, 8) suffix length = %d, want 16", "sess_", len(suffix))
	}
	if _, err := hex.DecodeString(suffix); err != nil {
		t.Fatalf("RandID(%q, 8) suffix %q is not valid hex: %v", "sess_", suffix, err)
	}
	if got := RandID("pfx_", 0); got != "pfx_" {
		t.Fatalf("RandID(%q, 0) = %q, want %q", "pfx_", got, "pfx_")
	}
	if got := RandID("pfx_", -2); got != "pfx_" {
		t.Fatalf("RandID(%q, -2) = %q, want %q", "pfx_", got, "pfx_")
	}
}

func TestRandHexUniqueness(t *testing.T) {
	seen := make(map[string]struct{}, 64)
	for range 64 {
		v := RandHex(8)
		if _, dup := seen[v]; dup {
			t.Fatalf("duplicate RandHex(8) value %q", v)
		}
		seen[v] = struct{}{}
	}
}
