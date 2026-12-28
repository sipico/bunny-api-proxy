//go:build unix

package main

import (
	"log/slog"
	"net"
	"net/http"
	"syscall"
	"testing"
)

// TestConnections_ReadBuffer: the connections of the server have the small buffer.
func TestConnections_ReadBuffer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	limited := limitConnections(&http.Server{ReadHeaderTimeout: extraReadTimeout}, listener, 10, slog.New(slog.DiscardHandler))
	defer limited.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	accepted, err := limited.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	conn, ok := accepted.(*connection)
	if !ok {
		t.Fatalf("a %T", accepted)
	}
	tcp, ok := conn.Conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("a %T", conn.Conn)
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var size int
	var failed error
	if err := raw.Control(func(fd uintptr) {
		size, failed = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	}); err != nil || failed != nil {
		t.Fatal(err, failed)
	}
	if size > 2*readBuffer { // Linux counts double, for what it needs itself
		t.Errorf("read buffer of %d bytes, want %d", size, readBuffer)
	}

	_ = listener.Close()
	if err := setReadBuffer(listener.(*net.TCPListener), readBuffer); err == nil {
		t.Error("no error for a closed listener")
	}
}
