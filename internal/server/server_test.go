package server_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gotunnel/internal/client"
	"gotunnel/internal/server"
	"gotunnel/internal/tlsutil"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// startEcho starts a trivial local "Charles": echoes everything back.
func startEcho(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return ln
}

func TestEndToEnd(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)

	echo := startEcho(t)
	defer echo.Close()

	srv := server.New(server.Options{
		ListenAddr: "127.0.0.1:0",
		TLSConfig:  sTLS,
		Logger:     discardLogger(),
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	clientDone := make(chan error, 1)
	go func() {
		clientDone <- client.Run(ctx, client.Options{
			ServerAddr: srv.Addr().String(),
			LocalAddr:  echo.Addr().String(),
			TLSConfig:  cTLS,
			Logger:     discardLogger(),
		})
	}()

	serverAddr := srv.Addr().String()

	// Wait until the client session is up and forwarding works.
	payload := []byte("GET http://example.com/ HTTP/1.1\r\n\r\n")
	var lastErr error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if err := roundTrip(serverAddr, payload); err == nil {
			lastErr = nil
			break
		} else {
			lastErr = err
			time.Sleep(20 * time.Millisecond)
		}
	}
	if lastErr != nil {
		t.Fatalf("round trip never succeeded: %v", lastErr)
	}

	// Multiple concurrent requests through the same tunnel.
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			data := []byte(fmt.Sprintf("stream-%d-payload", i))
			if err := roundTrip(serverAddr, data); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent round trip failed: %v", err)
	}

	// HTTP CONNECT-style passthrough is raw TCP; verify byte passthrough.
	conn, err := net.Dial("tcp", serverAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := []byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	if _, err := conn.Write(req); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(req))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(req) {
		t.Fatalf("CONNECT passthrough mismatch: %q", got)
	}
}

func roundTrip(serverAddr string, payload []byte) error {
	conn, err := net.DialTimeout("tcp", serverAddr, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write(payload); err != nil {
		return err
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		return err
	}
	// Plain HTTP requests get an X-Gotunnel-App header injected by the
	// server, so compare the payload prefix rather than the whole echo.
	want := strings.TrimSuffix(string(payload), "\r\n\r\n")
	if !strings.Contains(string(got), want) {
		return fmt.Errorf("got %q want %q", got, want)
	}
	return nil
}

func TestProxyFallbackWithoutClient(t *testing.T) {
	sTLS, _ := testTokenTLS(t)

	// A local target standing in for the public internet.
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		c, e := target.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		_, _ = r.ReadString('\n')
		for {
			l, _ := r.ReadString('\n')
			if l == "\r\n" || l == "\n" {
				break
			}
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nfrom-server-fallback")
	}()

	srv := server.New(server.Options{
		ListenAddr: "127.0.0.1:0",
		TLSConfig:  sTLS,
		Token:      "s3cret",
		Logger:     discardLogger(),
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:s3cret"))
	conn, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := "GET http://" + target.Addr().String() + "/ HTTP/1.1\r\n" +
		"Host: " + target.Addr().String() + "\r\n" +
		"Proxy-Authorization: " + auth + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, "200") {
		t.Fatalf("expected direct fallback 200, got %q", line)
	}
}

func TestMaxStreamsPerSession(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)

	echo := startEcho(t)
	defer echo.Close()

	srv := server.New(server.Options{
		ListenAddr: "127.0.0.1:0",
		TLSConfig:  sTLS,
		MaxStreams: 1,
		Logger:     discardLogger(),
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	serverAddr := srv.Addr().String()
	clientDone := make(chan error, 1)
	go func() {
		clientDone <- client.Run(ctx, client.Options{
			ServerAddr: serverAddr,
			LocalAddr:  echo.Addr().String(),
			TLSConfig:  cTLS,
			Logger:     discardLogger(),
		})
	}()

	// Wait for the authorized client session (no proxy traffic needed).
	for deadline := time.Now().Add(5 * time.Second); !srv.HasSession(); {
		if time.Now().After(deadline) {
			t.Fatal("client session never became ready")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// phone1 holds the only stream slot open.
	p1 := []byte("one")
	phone1, err := net.Dial("tcp", serverAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer phone1.Close()
	_ = phone1.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := phone1.Write(p1); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(p1))
	if _, err := io.ReadFull(phone1, got); err != nil {
		t.Fatal(err)
	}

	// With the single stream slot taken, a second proxy connection is dropped.
	phone2, err := net.Dial("tcp", serverAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer phone2.Close()
	_ = phone2.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := phone2.Write([]byte("two")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	if n, err := phone2.Read(buf); n != 0 || err == nil {
		t.Fatalf("expected dropped connection, got n=%d err=%v", n, err)
	}
}

func TestProxyDroppedWithoutClientSession(t *testing.T) {
	sTLS, _ := testTokenTLS(t)
	srv := server.New(server.Options{ListenAddr: "127.0.0.1:0", TLSConfig: sTLS, Logger: discardLogger()})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	conn, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	// No client session: server must close the connection.
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("expected connection to be closed when no client session")
	}
}

func TestTokenRequired(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)

	echo := startEcho(t)
	defer echo.Close()

	srv := server.New(server.Options{
		ListenAddr: "127.0.0.1:0",
		TLSConfig:  sTLS,
		Token:      "s3cret",
		Logger:     discardLogger(),
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	// Client without the token must be rejected and stop (no reconnect loop).
	err := client.Run(ctx, client.Options{
		ServerAddr: srv.Addr().String(),
		LocalAddr:  echo.Addr().String(),
		TLSConfig:  cTLS,
		Logger:     discardLogger(),
	})
	var authErr *client.AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("expected AuthError, got %v", err)
	}
}

func testTokenTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	const token = "s3cret"
	sTLS, err := tlsutil.TokenServerConfig(token)
	if err != nil {
		t.Fatal(err)
	}
	cTLS, err := tlsutil.TokenClientConfig(token, "")
	if err != nil {
		t.Fatal(err)
	}
	return sTLS, cTLS
}

func waitForNames(t *testing.T, srv *server.Server, names ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got := append([]string(nil), srv.ClientNames()...)
		want := append([]string(nil), names...)
		sort.Strings(got)
		sort.Strings(want)
		if len(got) == len(want) {
			match := true
			for i, name := range want {
				if got[i] != name {
					match = false
					break
				}
			}
			if match {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("client names = %v, want %v", srv.ClientNames(), names)
}

func TestMultipleClientsCoexist(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)
	echo := startEcho(t)
	defer echo.Close()

	srv := server.New(server.Options{ListenAddr: "127.0.0.1:0", TLSConfig: sTLS, Logger: discardLogger()})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	ctxA, stopA := context.WithCancel(ctx)
	go func() {
		_ = client.Run(ctxA, client.Options{
			ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
			TLSConfig: cTLS, Name: "pc-a", Logger: discardLogger(),
		})
	}()
	go func() {
		_ = client.Run(ctx, client.Options{
			ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
			TLSConfig: cTLS, Name: "pc-b", Logger: discardLogger(),
		})
	}()
	waitForNames(t, srv, "pc-a", "pc-b")

	// Disconnecting one client must not remove the other.
	stopA()
	waitForNames(t, srv, "pc-b")
}

func TestDuplicateClientNameRejected(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)
	echo := startEcho(t)
	defer echo.Close()

	srv := server.New(server.Options{ListenAddr: "127.0.0.1:0", TLSConfig: sTLS, Logger: discardLogger()})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	firstCtx, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	go func() {
		_ = client.Run(firstCtx, client.Options{
			ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
			TLSConfig: cTLS, Name: "same", Logger: discardLogger(),
		})
	}()
	waitForNames(t, srv, "same")

	err := client.Run(ctx, client.Options{
		ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
		TLSConfig: cTLS, Name: "same", Logger: discardLogger(),
	})
	var authErr *client.AuthError
	if !errors.As(err, &authErr) || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("expected duplicate-name rejection, got %v", err)
	}
	waitForNames(t, srv, "same")
}

func TestMaxClientsLimit(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)
	echo := startEcho(t)
	defer echo.Close()

	srv := server.New(server.Options{
		ListenAddr: "127.0.0.1:0", TLSConfig: sTLS, MaxClients: 1, Logger: discardLogger(),
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	firstCtx, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	go func() {
		_ = client.Run(firstCtx, client.Options{
			ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
			TLSConfig: cTLS, Name: "first", Logger: discardLogger(),
		})
	}()
	waitForNames(t, srv, "first")

	err := client.Run(ctx, client.Options{
		ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
		TLSConfig: cTLS, Name: "second", Logger: discardLogger(),
	})
	if err == nil || !strings.Contains(err.Error(), "too many clients") {
		t.Fatalf("expected max-clients rejection, got %v", err)
	}
}

func TestManualApprovalAndAppHeader(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)
	echo := startEcho(t)
	defer echo.Close()

	srv := server.New(server.Options{ListenAddr: "127.0.0.1:0", TLSConfig: sTLS, Logger: discardLogger()})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	commands := make(chan client.Command, 4)
	go func() {
		_ = client.Run(ctx, client.Options{
			ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
			TLSConfig: cTLS, Name: "manual-pc", ManualApprove: true,
			Commands: commands, Logger: discardLogger(),
		})
	}()
	waitForNames(t, srv, "manual-pc")

	conn, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req := "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}

	// Without approval the request stays queued: no response arrives.
	_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	one := make([]byte, 1)
	if n, err := conn.Read(one); n != 0 || err == nil {
		t.Fatalf("expected pending request, got n=%d err=%v", n, err)
	}

	commands <- client.Command{Kind: client.CommandApprove, ID: "127.0.0.1"}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	found := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "X-Gotunnel-App:") {
			found = true
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	if !found {
		t.Fatal("X-Gotunnel-App header was not injected")
	}
	apps := srv.AppSnapshot()
	if len(apps) != 1 || apps[0].BoundTo != "manual-pc" {
		t.Fatalf("unexpected app state: %+v", apps)
	}
}

type approvalLogCounter struct {
	mu sync.Mutex
	n  int
}

func (h *approvalLogCounter) Enabled(context.Context, slog.Level) bool { return true }

func (h *approvalLogCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "app waiting for approval" {
		h.mu.Lock()
		h.n++
		h.mu.Unlock()
	}
	return nil
}

func (h *approvalLogCounter) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *approvalLogCounter) WithGroup(string) slog.Handler      { return h }

func (h *approvalLogCounter) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func TestWaitingForApprovalLoggedOnce(t *testing.T) {
	sTLS, cTLS := testTokenTLS(t)
	echo := startEcho(t)
	defer echo.Close()

	counter := &approvalLogCounter{}
	srv := server.New(server.Options{
		ListenAddr: "127.0.0.1:0",
		TLSConfig:  sTLS,
		Logger:     slog.New(counter),
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	go func() {
		_ = client.Run(ctx, client.Options{
			ServerAddr: srv.Addr().String(), LocalAddr: echo.Addr().String(),
			TLSConfig: cTLS, Name: "manual-pc", ManualApprove: true, Logger: discardLogger(),
		})
	}()
	for deadline := time.Now().Add(5 * time.Second); !srv.HasSession(); {
		if time.Now().After(deadline) {
			t.Fatal("client session never became ready")
		}
		time.Sleep(20 * time.Millisecond)
	}

	const requests = 5
	for i := 0; i < requests; i++ {
		conn, err := net.Dial("tcp", srv.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		apps := srv.AppSnapshot()
		if len(apps) == 1 && apps[0].Pending == requests {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("app queue never filled: %+v", apps)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if got := counter.count(); got != 1 {
		t.Fatalf("logged %d waiting messages for %d requests, want 1", got, requests)
	}
}
