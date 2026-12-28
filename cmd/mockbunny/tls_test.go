package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startTLS starts mockbunny with TLS and returns its port, and the file with
// its certificate, which is also valid for certIPs.
func startTLS(t *testing.T, certIPs string) (port, certFile string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ = net.SplitHostPort(l.Addr().String())
	_ = l.Close()

	mock := createServer()
	t.Cleanup(mock.Close)
	certFile = filepath.Join(t.TempDir(), "cert.pem")
	server := createHTTPServer(port, mock.Handler())
	ended := make(chan error, 1)
	go func() { ended <- listenAndServe(server, certFile, certIPs) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-ended; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("listenAndServe: %v", err)
		}
	})
	for range 100 {
		if conn, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
			_ = conn.Close()
			return port, certFile
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("mockbunny does not answer")
	return "", ""
}

// get sends a request as the proxy does: Go's normal transport, which knows
// the certificates in certFile. It returns the version and status of the answer.
func get(t *testing.T, url, certFile string) (string, error) {
	t.Helper()
	roots := x509.NewCertPool()
	if certFile != "" {
		certificate, err := os.ReadFile(certFile)
		if err != nil || !roots.AppendCertsFromPEM(certificate) {
			t.Fatalf("no certificate in the file: %v", err)
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	return resp.Proto + " " + resp.Status, nil
}

func TestTLS(t *testing.T) {
	port, certFile := startTLS(t, "")
	for _, host := range []string{"127.0.0.1", "localhost"} {
		answer, err := get(t, "https://"+host+":"+port+"/admin/state", certFile)
		if err != nil {
			t.Fatal(err)
		}
		if answer != "HTTP/2.0 200 OK" {
			t.Errorf("%s: got %q, want 200 with HTTP/2", host, answer)
		}
	}

	var unknown x509.UnknownAuthorityError
	if _, err := get(t, "https://127.0.0.1:"+port, ""); !errors.As(err, &unknown) {
		t.Errorf("client that does not know the certificate: %v", err)
	}
	// Each start has its own certificate.
	_, otherFile := startTLS(t, "")
	if _, err := get(t, "https://127.0.0.1:"+port, otherFile); err == nil {
		t.Error("the certificate of another mockbunny is accepted")
	}

	content, err := os.ReadFile(certFile)
	if err != nil || strings.Contains(string(content), "PRIVATE KEY") {
		t.Errorf("the file must have no key: %v", err)
	}
}

func TestTLS_HealthCheck(t *testing.T) {
	port, certFile := startTLS(t, "")
	t.Setenv("PORT", port)
	t.Setenv("TLS_CERT_FILE", certFile)
	if code := runHealthCheck(); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	t.Setenv("TLS_CERT_FILE", filepath.Join(t.TempDir(), "missing.pem"))
	if code := runHealthCheck(); code != 1 {
		t.Errorf("without the certificate: exit code %d, want 1", code)
	}
}

func TestTLS_CertificateNotWritten(t *testing.T) {
	err := listenAndServe(&http.Server{}, filepath.Join(t.TempDir(), "missing", "cert.pem"), "")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("got %v, want an error for the missing directory", err)
	}
}

// Another machine reaches mockbunny at an address that is not localhost.
func TestTLS_OtherAddresses(t *testing.T) {
	url := func(port string) string { return "https://127.0.0.2:" + port + "/admin/state" }

	port, certFile := startTLS(t, "192.0.2.1, 127.0.0.2")
	if answer, err := get(t, url(port), certFile); err != nil || answer != "HTTP/2.0 200 OK" {
		t.Errorf("address in the list: got %q and %v, want 200 with HTTP/2", answer, err)
	}
	if _, err := get(t, "https://127.0.0.1:"+port+"/admin/state", certFile); err != nil {
		t.Errorf("this machine itself: %v", err)
	}

	port, certFile = startTLS(t, "192.0.2.1")
	var wrongHost x509.HostnameError
	if _, err := get(t, url(port), certFile); !errors.As(err, &wrongHost) {
		t.Errorf("address not in the list: got %v, want an error for the address", err)
	}
}

func TestTLS_WrongAddress(t *testing.T) {
	err := listenAndServe(&http.Server{}, filepath.Join(t.TempDir(), "cert.pem"), "127.0.0.2,mockbunny")
	if err == nil || !strings.Contains(err.Error(), `"mockbunny" is not an IP address`) {
		t.Errorf("got %v, want an error that names the wrong address", err)
	}
}
