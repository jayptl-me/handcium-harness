package sysutil

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// RandHex returns 2*n lowercase hex characters from crypto/rand.
// Non-positive n returns "". If crypto/rand fails, it falls back to
// time.Now().UnixNano() formatted in base 10.
func RandHex(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// RandID returns prefix concatenated with RandHex(n).
func RandID(prefix string, n int) string {
	return prefix + RandHex(n)
}
