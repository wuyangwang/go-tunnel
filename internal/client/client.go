// Package client implements the GoTunnel client (PC side).
//
// The client dials out to the VPS, sets up mutual TLS + auth, then a
// yamux session. It opens a control stream to receive the list of phone
// connections waiting for approval and forwards approved streams to the
// local Charles proxy (or directly when Charles is unavailable).
package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"gotunnel/internal/logutil"
	"gotunnel/internal/protocol"
	"gotunnel/internal/proxy"
	"gotunnel/internal/tunnel"
)

const (
	dialFailedMsg = "local proxy dial failed"
	// maxReconnects limits retries after a connection fails, so a bad
	// server address or an offline VPS does not keep the client busy forever.
	maxReconnects = 3
)

// State is the connection state reported through Options.OnState.
type State int

const (
	StateDisconnected State = iota
	StateConnecting
	StateConnected
	StateAuthError
)

func (s State) String() string {
	switch s {
	case StateConnecting:
		return "connecting"
	case StateConnected:
		return "connected"
	case StateAuthError:
		return "auth-error"
	default:
		return "disconnected"
	}
}

// AppInfo describes one phone IP known to the server.
type AppInfo struct {
	IP      string
	Pending int
	Waiting int // seconds
	BoundTo string
}

// Command is sent by the GUI to approve or release a phone IP.
type Command struct {
	Kind string // CommandApprove or CommandRelease
	ID   string // phone IP
}

const (
	CommandApprove = "approve"
	CommandRelease = "release"
)

// Options configures the client.
type Options struct {
	ServerAddr string
	LocalAddr  string
	TLSConfig  *tls.Config
	Token      string
	// Name labels this client in the server's app list and logs.
	Name string
	// ReconnectDelay between reconnect attempts. Default 1s.
	ReconnectDelay time.Duration
	// DialTimeout for dialing server, local proxy and direct targets. Default 5s.
	DialTimeout time.Duration
	// ManualApprove disables automatic approval of pending apps. The GUI
	// sets this and sends Commands from its app list. CLI clients leave
	// it false and approve pending apps automatically.
	ManualApprove bool
	// Commands receives approve/release actions from the UI.
	Commands <-chan Command
	// OnState reports connection transitions. May be nil.
	OnState func(State)
	// OnApps reports the server's app list. May be nil.
	OnApps func([]AppInfo)
	// Logger; nil uses slog.Default().
	Logger *slog.Logger
}

type controlWriter struct {
	w  io.Writer
	mu sync.Mutex
}

func (c *controlWriter) write(msg protocol.ControlMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return protocol.WriteControl(c.w, msg)
}

// Run connects, then retries at most maxReconnects times before giving up.
// It also returns when ctx is cancelled.
func Run(ctx context.Context, opts Options) error {
	if opts.ReconnectDelay <= 0 {
		opts.ReconnectDelay = time.Second
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 5 * time.Second
	}
	if opts.Name != "" {
		if err := protocol.ValidateName(opts.Name); err != nil {
			return err
		}
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	warns := logutil.New(30 * time.Second)

	reconnects := 0
	for {
		setState(opts, StateConnecting)
		err := runOnce(ctx, opts, log, warns)
		if ctx.Err() != nil {
			setState(opts, StateDisconnected)
			return nil
		}
		var authErr *AuthError
		if errors.As(err, &authErr) {
			setState(opts, StateAuthError)
			return err
		}
		setState(opts, StateDisconnected)
		if reconnects >= maxReconnects {
			if err == nil {
				err = errors.New("connection closed")
			}
			return fmt.Errorf("gave up after %d reconnect attempts: %w", maxReconnects, err)
		}
		reconnects++
		log.Warn("connection lost, reconnecting", "err", err, "delay", opts.ReconnectDelay,
			"attempt", reconnects, "max", maxReconnects)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(opts.ReconnectDelay):
		}
	}
}

func setState(opts Options, s State) {
	if opts.OnState != nil {
		opts.OnState(s)
	}
}

// runOnce establishes one TLS + yamux session and serves streams until
// the session dies or ctx is cancelled.
func runOnce(ctx context.Context, opts Options, log *slog.Logger, warns *logutil.RateLimiter) error {
	dialer := net.Dialer{Timeout: opts.DialTimeout}
	raw, err := dialer.DialContext(ctx, "tcp", opts.ServerAddr)
	if err != nil {
		return err
	}

	tconn := tls.Client(raw, opts.TLSConfig)
	if err := tconn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return err
	}
	if err := tconn.SetDeadline(time.Now().Add(opts.DialTimeout)); err != nil {
		tconn.Close()
		return err
	}

	req := protocol.AuthRequest{Version: protocol.Version, Token: opts.Token, Name: opts.Name}
	if err := protocol.WriteAuth(tconn, req); err != nil {
		tconn.Close()
		return err
	}
	ok, msg, err := protocol.ReadAuthResult(tconn)
	if err != nil {
		tconn.Close()
		return err
	}
	if !ok {
		tconn.Close()
		return &AuthError{Message: msg}
	}
	if err := tconn.SetDeadline(time.Time{}); err != nil {
		tconn.Close()
		return err
	}

	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(tconn, cfg)
	if err != nil {
		tconn.Close()
		return err
	}
	defer sess.Close()

	control, err := sess.Open()
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}
	if err := protocol.WriteControlHeader(control); err != nil {
		control.Close()
		return err
	}
	cw := &controlWriter{w: control}
	done := make(chan struct{})
	defer close(done)
	defer control.Close()

	go func() {
		select {
		case <-ctx.Done():
			_ = sess.Close()
		case <-done:
		}
	}()
	go readControl(control, cw, opts, done)
	go sendCommands(cw, opts, ctx, done)

	name := opts.Name
	if name == "" {
		name = "client"
	}
	log.Info("connected to server", "server", opts.ServerAddr, "local", opts.LocalAddr, "name", name)
	setState(opts, StateConnected)

	for {
		stream, err := sess.Accept()
		if err != nil {
			return err
		}
		go serveStream(stream, opts, log, warns)
	}
}

func readControl(control net.Conn, cw *controlWriter, opts Options, done <-chan struct{}) {
	r := bufio.NewReader(control)
	claimed := make(map[string]bool)
	for {
		msg, err := protocol.ReadControl(r)
		if err != nil {
			return
		}
		if msg.Type != "state" {
			continue
		}
		apps := make([]AppInfo, 0, len(msg.Apps))
		for _, a := range msg.Apps {
			apps = append(apps, AppInfo{IP: a.IP, Pending: a.Pending, Waiting: a.Waiting, BoundTo: a.BoundTo})
			if a.Pending == 0 || a.BoundTo != "" {
				delete(claimed, a.IP)
			}
		}
		if opts.OnApps != nil {
			opts.OnApps(apps)
		}
		if opts.ManualApprove {
			continue
		}
		for _, a := range apps {
			if a.Pending == 0 || a.BoundTo != "" || claimed[a.IP] {
				continue
			}
			claimed[a.IP] = true
			if err := cw.write(protocol.ControlMessage{Type: CommandApprove, ID: a.IP}); err != nil {
				return
			}
		}
	}
}

func sendCommands(cw *controlWriter, opts Options, ctx context.Context, done <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case cmd := <-opts.Commands:
			if cmd.ID == "" || (cmd.Kind != CommandApprove && cmd.Kind != CommandRelease) {
				continue
			}
			if err := cw.write(protocol.ControlMessage{Type: cmd.Kind, ID: cmd.ID}); err != nil {
				return
			}
		}
	}
}

// serveStream prefers the local proxy and falls back to direct proxying.
func serveStream(stream net.Conn, opts Options, log *slog.Logger, warns *logutil.RateLimiter) {
	defer stream.Close()
	local, err := net.DialTimeout("tcp", opts.LocalAddr, opts.DialTimeout)
	if err == nil {
		if warns.Reset(dialFailedMsg) {
			log.Info("local proxy available again", "local", opts.LocalAddr)
		}
		defer local.Close()
		tunnel.Bidirectional(stream, local)
		return
	}
	warns.Record(log, dialFailedMsg, "local", opts.LocalAddr, "err", err)
	proxy.ServeDirect(stream, proxy.Options{
		DialTimeout: opts.DialTimeout,
		Logger:      log,
		Warns:       warns,
	})
}

// AuthError is returned when the server rejects authentication.
type AuthError struct{ Message string }

func (e *AuthError) Error() string { return "authentication rejected: " + e.Message }
