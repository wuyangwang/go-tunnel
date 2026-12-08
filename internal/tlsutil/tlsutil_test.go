package tlsutil

import (
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"
)

func TestTokenRequired(t *testing.T) {
	if _, err := TokenServerConfig(""); err == nil {
		t.Fatal("expected server config to require a token")
	}
	if _, err := TokenClientConfig("", ""); err == nil {
		t.Fatal("expected client config to require a token")
	}
}

func TestTokenDerivedTLS(t *testing.T) {
	const token = "s3cret-token-for-test"
	sCfg, err := TokenServerConfig(token)
	if err != nil {
		t.Fatal(err)
	}
	cCfg, err := TokenClientConfig(token, "")
	if err != nil {
		t.Fatal(err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", sCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4)
				if _, err := io.ReadFull(c, buf); err == nil { // server handshake happens here
					_, _ = c.Write(buf)
				}
			}(c)
		}
	}()

	// Correct token: mutual TLS handshake + echo works.
	conn, err := tls.Dial("tcp", ln.Addr().String(), cCfg)
	if err != nil {
		t.Fatalf("dial with correct token: %v", err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if string(buf) != "ping" {
		t.Fatalf("echo got %q", buf)
	}

	// Wrong token: the two sides derive different CAs, so the handshake fails.
	badCfg, err := TokenClientConfig("wrong-token", "")
	if err != nil {
		t.Fatal(err)
	}
	bad, err := tls.Dial("tcp", ln.Addr().String(), badCfg)
	if err != nil {
		return // handshake rejected
	}
	defer bad.Close()
	_ = bad.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := bad.Write([]byte("ping")); err != nil {
		return
	}
	if _, err := io.ReadFull(bad, buf); err == nil {
		t.Fatal("expected failure with wrong token")
	}
}
