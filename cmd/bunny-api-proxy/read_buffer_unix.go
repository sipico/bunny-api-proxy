//go:build unix

package main

import (
	"errors"
	"syscall"
)

// setReadBuffer sets the read buffer of a listener. Its connections get the same,
// from their start: setting it for each of them is too late, because the client
// has then been told already how much it may send.
func setReadBuffer(listener syscall.Conn, size int) error {
	raw, err := listener.SyscallConn()
	if err != nil {
		return err
	}
	var failed error
	err = raw.Control(func(fd uintptr) {
		failed = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, size)
	})
	return errors.Join(err, failed)
}
