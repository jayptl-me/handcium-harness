//go:build !unix

package main

import "testing"

func ignoreMockTermination() {
	// The process receives an immediate Kill on these platforms.
}

func startMockChild() {
	// HTTP-profile certification tests intentionally have no child.
}

func assertMockChildTerminated(t *testing.T, path string) {}
