//go:build unix

package main

import "syscall"

// Match the public client's regular-file reader: a substituted FIFO must not
// block the precheck between its metadata check and open.
const profileNonblock = syscall.O_NONBLOCK
