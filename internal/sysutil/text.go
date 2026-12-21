package sysutil

// TruncateRunes returns at most the first n Unicode code points of s.
// Negative values of n are clamped to 0.
func TruncateRunes(s string, n int) string {
	if n < 0 {
		n = 0
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
