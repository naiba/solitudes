package egress

import (
	"context"
	"errors"
	"net"
	"net/url"
	"testing"
	"time"
)

// A proxy can accept TCP and never acknowledge the protocol handshake.
func TestProxyNegotiationDeadline(t *testing.T) {
	for _, scheme := range []string{"https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan error, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				c, err := openProxyTunnel(ctx, &url.URL{Scheme: scheme, Host: listener.Addr().String()}, "example.org:443")
				if c != nil {
					c.Close()
				}
				done <- err
			}()
			c, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			select {
			case err := <-done:
				var timeout net.Error
				if !errors.As(err, &timeout) || !timeout.Timeout() {
					t.Errorf("expected negotiation timeout: %v", err)
				}
			case <-time.After(18 * time.Second):
				t.Fatal("no independent negotiation deadline")
			}
		})
	}
}
