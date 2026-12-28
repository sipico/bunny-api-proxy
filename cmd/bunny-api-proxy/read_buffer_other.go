//go:build !unix

package main

import "syscall"

// setReadBuffer does nothing: the proxy still works, but the system may keep more
// of each request.
func setReadBuffer(syscall.Conn, int) error { return nil }
