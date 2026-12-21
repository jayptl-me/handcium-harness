// Command handcium-harness-gui serves the three harness screens and their
// JSON API on a loopback-only ephemeral port (Unit 9).
//
// Usage (from the handcium-harness folder):
//
//	go run ./cmd/handcium-harness-gui [-profile DIR] [-design DIR] [-listen 127.0.0.1:0]
//
// It prints the actual URL (with the ephemeral port) on stdout, then
// serves until interrupted. The browser profile, driver choice and model
// catalog live under -profile (default: the OS user config dir's
// handcium-harness/profile, or $HANDCIUM_HARNESS_PROFILE).
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
)

func main() {
	profile := flag.String("profile", defaultProfileDir(), "browser profile directory (kept across runs)")
	design := flag.String("design", "design", "directory holding the screens-*.html pages")
	listen := flag.String("listen", "127.0.0.1:0", "loopback listen address (0 port = ephemeral, printed below)")
	flag.Parse()

	srv := NewServer(Config{ProfileDir: *profile, DesignDir: *design})
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("handcium-harness-gui: listen %s: %v", *listen, err)
	}
	addr := ln.Addr().String()
	fmt.Printf("handcium-harness GUI: http://%s/\n", addr)
	fmt.Printf("  sign in:  http://%s/screens/screens-login-flow.html\n", addr)
	fmt.Printf("  status:   http://%s/screens/screens-background-status.html\n", addr)
	fmt.Printf("  models:   http://%s/screens/screens-model-picker.html\n", addr)
	fmt.Printf("  profile:  %s\n", *profile)
	log.Fatal(http.Serve(ln, srv.Handler()))
}
