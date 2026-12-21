package sysutil

import "testing"

func TestTruncateRunes(t *testing.T) {
	tests := []struct {
		name string
		s    string
		n    int
		want string
	}{
		{name: "ascii shorter than n", s: "hello", n: 10, want: "hello"},
		{name: "ascii exact length", s: "hello", n: 5, want: "hello"},
		{name: "ascii truncated", s: "hello world", n: 5, want: "hello"},
		{name: "multibyte utf8 CJK", s: "こんにちは世界", n: 5, want: "こんにちは"},
		{name: "multibyte utf8 emoji", s: "a🚀b🎉c", n: 3, want: "a🚀b"},
		{name: "zero length", s: "hello", n: 0, want: ""},
		{name: "negative length", s: "hello", n: -5, want: ""},
		{name: "empty string positive n", s: "", n: 5, want: ""},
		{name: "empty string negative n", s: "", n: -1, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := TruncateRunes(tc.s, tc.n); got != tc.want {
				t.Fatalf("TruncateRunes(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
			}
		})
	}
}
