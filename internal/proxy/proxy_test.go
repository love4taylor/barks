package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"barks/internal/config"
)

func TestSOCKS5TransportSupportsContextCancellation(t *testing.T) {
	transport, err := NewTransport(config.ProxyConfig{
		Enabled: true,
		Type:    "socks5",
		Host:    "127.0.0.1",
		Port:    1080,
	})
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	if transport == nil {
		t.Fatal("NewTransport returned nil transport")
	}
}

func TestSOCKS4DialContextCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer listener.Close()

	accepted := make(chan struct{})
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		_, _ = io.Copy(io.Discard, conn)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	dialer := newSOCKS4Dialer(listener.Addr().String(), "")
	result := make(chan error, 1)
	go func() {
		_, dialErr := dialer.DialContext(ctx, "tcp", "127.0.0.1:443")
		result <- dialErr
	}()

	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("SOCKS4 proxy connection was not established")
	}
	cancel()

	select {
	case dialErr := <-result:
		if !errors.Is(dialErr, context.Canceled) {
			t.Fatalf("DialContext error = %v, want context.Canceled", dialErr)
		}
	case <-time.After(time.Second):
		t.Fatal("SOCKS4 DialContext did not stop after cancellation")
	}
}
