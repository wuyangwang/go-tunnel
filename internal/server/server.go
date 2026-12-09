// Package server implements the GoTunnel server (VPS side).
//
// A single TCP listener is shared: connections whose first byte is a
// TLS handshake record are treated as GoTunnel clients (mutual TLS +
// auth + yamux session); all other connections are treated as phone
// proxy connections. Phone connections are grouped by source IP and
// offered to every online client over a control stream; the first
// client that approves a group owns its traffic.
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"gotunnel/internal/logutil"
	"gotunnel/internal/protocol"
	"gotunnel/internal/proxy"
	"gotunnel/internal/tunnel"
)

// DefaultMaxStreams is the default per-session connection limit.
const DefaultMaxStreams = 256

const (
	defaultMaxClients       = 20
	defaultMaxApps          = 100
	defaultMaxPendingPerApp = 20
	defaultAppIdle          = 10 * time.Minute
	defaultStateInterval    = 2 * time.Second
)

// Options configures a Server.
type Options struct {
	// ListenAddr is the listen address, e.g. "0.0.0.0:4567".
	ListenAddr string
	// TLSConfig is a mutual-TLS server config (see internal/tlsutil).
	TLSConfig *tls.Config
	// Token, if non-empty, is an additional shared secret the client
	// must present after the TLS handshake.
	Token string
	// MaxStreams limits concurrent proxied connections per session.
	// Zero means DefaultMaxStreams.
	MaxStreams int
	// MaxClients caps simultaneously registered client sessions.
	// Zero means 20. Extra clients are rejected at auth time.
	MaxClients int
	// MaxApps caps distinct source IPs waiting for or bound to a client.
	MaxApps int
	// MaxPendingPerApp caps queued connections for one source IP.
	MaxPendingPerApp int
	// AppIdle clears an app group after this long without a connection.
	AppIdle time.Duration
	// StateInterval controls how often the pending list is broadcast.
	StateInterval time.Duration
	// Logger; nil uses slog.Default().
	Logger *slog.Logger
}

// Server accepts authorized GoTunnel clients and forwards phone proxy
// connections through the client that approved them.
type Server struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	ln       net.Listener
	sessions map[string]*session
	order    []string
	apps     map[string]*appEntry
	conns    sync.Map // net.Conn -> struct{}, all open connections
	closed   atomic.Bool
	warns    *logutil.RateLimiter
}

// session is one connected, authenticated GoTunnel client.
type session struct {
	name          string
	conn          net.Conn
	yamux         *yamux.Session
	streams       atomic.Int32
	control       *controlConn
	controlStream net.Conn
}

type controlConn struct {
	w  io.Writer
	mu sync.Mutex
}

func (c *controlConn) write(msg protocol.ControlMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return protocol.WriteControl(c.w, msg)
}

// appEntry groups all connections from one phone (source IP).
type appEntry struct {
	ip        string
	firstSeen time.Time
	lastSeen  time.Time
	pending   []net.Conn
	boundTo   string
}

// New creates a Server.
func New(opts Options) *Server {
	if opts.MaxStreams <= 0 {
		opts.MaxStreams = DefaultMaxStreams
	}
	if opts.MaxClients <= 0 {
		opts.MaxClients = defaultMaxClients
	}
	if opts.MaxApps <= 0 {
		opts.MaxApps = defaultMaxApps
	}
	if opts.MaxPendingPerApp <= 0 {
		opts.MaxPendingPerApp = defaultMaxPendingPerApp
	}
	if opts.AppIdle <= 0 {
		opts.AppIdle = defaultAppIdle
	}
	if opts.StateInterval <= 0 {
		opts.StateInterval = defaultStateInterval
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		opts:     opts,
		log:      log,
		sessions: make(map[string]*session),
		apps:     make(map[string]*appEntry),
		warns:    logutil.New(30 * time.Second),
	}
}

// Listen binds the listener. Use Addr to discover the bound address.
func (s *Server) Listen() error {
	ln, err := net.Listen("tcp", s.opts.ListenAddr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	return nil
}

// Addr returns the bound address, or nil before Listen.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return nil
	}
	return s.ln.Addr()
}

// Serve accepts connections until ctx is cancelled or Close is called.
func (s *Server) Serve(ctx context.Context) error {
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		return errors.New("server: Listen not called")
	}

	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	go s.maintain(ctx)

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || s.closed.Load() {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Temporary() {
				continue
			}
			return err
		}
		s.conns.Store(conn, struct{}{})
		if s.closed.Load() {
			s.conns.Delete(conn)
			_ = conn.Close()
			continue
		}
		go s.handleConn(ctx, conn)
	}
}

// maintain broadcasts the pending list and expires idle app groups.
func (s *Server) maintain(ctx context.Context) {
	ticker := time.NewTicker(s.opts.StateInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.closed.Load() {
				return
			}
			s.expireApps()
			s.pushState()
		}
	}
}

func (s *Server) expireApps() {
	now := time.Now()
	s.mu.Lock()
	var stale []*appEntry
	for key, app := range s.apps {
		if now.Sub(app.lastSeen) > s.opts.AppIdle {
			stale = append(stale, app)
			delete(s.apps, key)
		}
	}
	s.mu.Unlock()
	for _, app := range stale {
		for _, c := range app.pending {
			_ = c.Close()
		}
	}
}

// pushState sends the full app list to every session with a control stream.
func (s *Server) pushState() {
	msg := protocol.ControlMessage{Type: "state"}
	msg.Apps = s.AppSnapshot()
	for _, sess := range s.controlSessions() {
		control, stream := sess.control, sess.controlStream
		if control == nil {
			continue
		}
		if err := control.write(msg); err != nil {
			s.detachControl(sess)
			if stream != nil {
				_ = stream.Close()
			}
		}
	}
}

// HasSession reports whether at least one authorized client is active.
func (s *Server) HasSession() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions) > 0
}

// ClientNames returns the names of the currently registered clients.
func (s *Server) ClientNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.order...)
}

// AppSnapshot returns the current app groups for control messages and tests.
func (s *Server) AppSnapshot() []protocol.ControlApp {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]protocol.ControlApp, 0, len(s.apps))
	now := time.Now()
	for _, app := range s.apps {
		out = append(out, protocol.ControlApp{
			IP:      app.ip,
			Pending: len(app.pending),
			Waiting: int(now.Sub(app.firstSeen) / time.Second),
			BoundTo: app.boundTo,
		})
	}
	return out
}

// Close stops the listener, drops every session and connection.
func (s *Server) Close() error {
	s.closed.Store(true)
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.sessions = make(map[string]*session)
	s.order = nil
	apps := make([]*appEntry, 0, len(s.apps))
	for _, app := range s.apps {
		apps = append(apps, app)
	}
	s.apps = make(map[string]*appEntry)
	ln := s.ln
	s.ln = nil
	s.mu.Unlock()

	for _, sess := range sessions {
		_ = sess.yamux.Close()
		_ = sess.conn.Close()
	}
	for _, app := range apps {
		for _, c := range app.pending {
			_ = c.Close()
		}
	}
	s.conns.Range(func(key, _ any) bool {
		if c, ok := key.(net.Conn); ok {
			_ = c.Close()
		}
		s.conns.Delete(key)
		return true
	})

	if ln != nil {
		return ln.Close()
	}
	return nil
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer s.conns.Delete(conn)

	br := bufio.NewReader(conn)
	first, err := br.Peek(1)
	if err != nil {
		return
	}
	wrapped := &protocol.BufferedConn{Conn: conn, Reader: br}

	if first[0] == protocol.TLSRecordHandshake {
		defer conn.Close()
		s.handleTunnelClient(ctx, wrapped)
		return
	}
	// Proxy connections are closed by the path that eventually owns
	// them: direct proxying, a client tunnel, or queue cleanup.
	s.handleProxyConn(wrapped)
}

// handleTunnelClient runs mutual TLS + auth, then serves a yamux session.
func (s *Server) handleTunnelClient(ctx context.Context, conn net.Conn) {
	tconn := tls.Server(conn, s.opts.TLSConfig)
	if err := tconn.HandshakeContext(ctx); err != nil {
		s.warns.Record(s.log, "tunnel client TLS handshake failed", "remote", conn.RemoteAddr(), "err", err)
		return
	}
	defer tconn.Close()

	remote := tconn.RemoteAddr().String()

	req, err := protocol.ReadAuth(tconn)
	if err != nil {
		s.warns.Record(s.log, "auth read failed", "remote", remote, "err", err)
		_ = protocol.WriteAuthResult(tconn, false, "malformed auth request")
		return
	}
	if req.Version != protocol.Version {
		_ = protocol.WriteAuthResult(tconn, false, fmt.Sprintf("unsupported protocol version %d", req.Version))
		return
	}
	if s.opts.Token != "" && subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.opts.Token)) != 1 {
		s.warns.Record(s.log, "auth rejected", "remote", remote)
		_ = protocol.WriteAuthResult(tconn, false, "invalid token")
		return
	}
	name := req.Name
	if name == "" {
		name = randomName()
	}
	if err := s.register(name, &session{conn: tconn}, remote); err != nil {
		s.warns.Record(s.log, "client registration rejected", "remote", remote, "name", name, "err", err)
		_ = protocol.WriteAuthResult(tconn, false, err.Error())
		return
	}
	if err := protocol.WriteAuthResult(tconn, true, ""); err != nil {
		s.unregister(name)
		return
	}

	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	ysess, err := yamux.Server(tconn, cfg)
	if err != nil {
		s.warns.Record(s.log, "yamux server failed", "remote", remote, "name", name, "err", err)
		s.unregister(name)
		return
	}

	s.mu.Lock()
	sess := s.sessions[name]
	if sess == nil {
		// Unregistered between auth and yamux (server closing).
		s.mu.Unlock()
		_ = ysess.Close()
		return
	}
	sess.yamux = ysess
	s.mu.Unlock()

	s.log.Info("client connected", "name", name, "remote", remote)
	go s.acceptControls(sess)
	s.pushState()
	defer func() {
		s.unregister(name)
		_ = ysess.Close()
		s.log.Info("client disconnected", "name", name, "remote", remote)
	}()

	select {
	case <-ysess.CloseChan():
	case <-ctx.Done():
	}
}

func (s *Server) register(name string, sess *session, remote string) error {
	if err := protocol.ValidateName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.sessions[name]; exists {
		return fmt.Errorf("client name %q already in use", name)
	}
	if len(s.sessions) >= s.opts.MaxClients {
		return fmt.Errorf("too many clients (max %d)", s.opts.MaxClients)
	}
	if s.closed.Load() {
		return errors.New("server is closing")
	}
	sess.name = name
	s.sessions[name] = sess
	s.order = append(s.order, name)
	return nil
}

func (s *Server) unregister(name string) {
	s.mu.Lock()
	sess := s.sessions[name]
	delete(s.sessions, name)
	for i, n := range s.order {
		if n == name {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	var released []*appEntry
	for _, app := range s.apps {
		if app.boundTo == name {
			app.boundTo = ""
			released = append(released, app)
		}
	}
	s.mu.Unlock()
	if sess != nil {
		_ = sess.conn.Close()
	}
	if len(released) > 0 {
		go s.pushState()
	}
}

func randomName() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("client-%x", time.Now().UnixNano())
	}
	return "client-" + hex.EncodeToString(b)
}

// acceptControls handles client-opened control streams.
func (s *Server) acceptControls(sess *session) {
	for {
		stream, err := sess.yamux.Accept()
		if err != nil {
			return
		}
		go s.handleClientControl(sess, stream)
	}
}

func (s *Server) handleClientControl(sess *session, stream net.Conn) {
	defer stream.Close()
	r := bufio.NewReader(stream)
	if err := protocol.ReadControlHeader(r); err != nil {
		s.warns.Record(s.log, "control header rejected", "name", sess.name, "err", err)
		return
	}

	s.mu.Lock()
	if s.sessions[sess.name] != sess {
		s.mu.Unlock()
		return
	}
	sess.control = &controlConn{w: stream}
	sess.controlStream = stream
	control := sess.control
	s.mu.Unlock()

	if err := control.write(protocol.ControlMessage{Type: "state", Apps: s.AppSnapshot()}); err != nil {
		s.detachControl(sess)
		return
	}

	for {
		msg, err := protocol.ReadControl(r)
		if err != nil {
			return
		}
		switch msg.Type {
		case "approve":
			s.approve(sess, msg.ID)
		case "release":
			s.release(sess, msg.ID)
		}
	}
}

func (s *Server) detachControl(sess *session) {
	s.mu.Lock()
	if s.sessions[sess.name] == sess {
		sess.control = nil
		sess.controlStream = nil
	}
	s.mu.Unlock()
}

func (s *Server) controlSessions() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		if sess.control != nil {
			out = append(out, sess)
		}
	}
	return out
}

// approve binds an app group to the first client that claims it.
func (s *Server) approve(sess *session, id string) {
	s.mu.Lock()
	app := s.apps[id]
	if app == nil || app.boundTo != "" {
		s.mu.Unlock()
		return
	}
	if s.sessions[sess.name] != sess {
		s.mu.Unlock()
		return
	}
	app.boundTo = sess.name
	conns := app.pending
	app.pending = nil
	s.mu.Unlock()

	s.log.Info("app approved", "ip", id, "name", sess.name, "connections", len(conns))
	for _, c := range conns {
		go s.tunnelTo(c, sess)
	}
	go s.pushState()
}

func (s *Server) release(sess *session, id string) {
	s.mu.Lock()
	app := s.apps[id]
	if app == nil || app.boundTo != sess.name {
		s.mu.Unlock()
		return
	}
	app.boundTo = ""
	s.mu.Unlock()

	s.log.Info("app released", "ip", id, "name", sess.name)
	go s.pushState()
}

// handleProxyConn queues a phone connection by source IP, or forwards it
// through the client that owns that IP.
func (s *Server) handleProxyConn(conn net.Conn) {
	ip := clientIP(conn.RemoteAddr())
	now := time.Now()

	s.mu.Lock()
	app := s.apps[ip]
	if app == nil {
		if len(s.sessions) == 0 {
			s.mu.Unlock()
			defer conn.Close()
			s.serveDirect(conn)
			return
		}
		app = &appEntry{ip: ip, firstSeen: now}
		s.apps[ip] = app
	}
	app.lastSeen = now
	if app.boundTo != "" {
		if sess := s.sessions[app.boundTo]; sess != nil {
			s.mu.Unlock()
			s.tunnelTo(conn, sess)
			return
		}
		app.boundTo = ""
	}
	if len(s.sessions) == 0 {
		s.mu.Unlock()
		defer conn.Close()
		s.serveDirect(conn)
		return
	}
	if len(app.pending) >= s.opts.MaxPendingPerApp {
		s.mu.Unlock()
		s.warns.Record(s.log, "app pending queue full", "ip", ip, "max", s.opts.MaxPendingPerApp)
		_ = conn.Close()
		return
	}
	// One line per waiting episode, not one per phone request.
	firstPending := len(app.pending) == 0
	app.pending = append(app.pending, conn)
	s.mu.Unlock()

	if firstPending {
		s.log.Info("app waiting for approval", "ip", ip, "remote", conn.RemoteAddr())
	}
	go s.pushState()
}

func (s *Server) tunnelTo(conn net.Conn, sess *session) {
	defer conn.Close()
	if n := sess.streams.Add(1); int(n) > s.opts.MaxStreams {
		sess.streams.Add(-1)
		s.warns.Record(s.log, "proxy connection dropped: per-session stream limit reached",
			"ip", clientIP(conn.RemoteAddr()), "name", sess.name, "max", s.opts.MaxStreams)
		return
	}
	stream, err := sess.yamux.Open()
	if err != nil {
		sess.streams.Add(-1)
		s.warns.Record(s.log, "open stream failed", "name", sess.name, "err", err)
		s.serveDirect(conn)
		return
	}
	defer func() {
		sess.streams.Add(-1)
		_ = stream.Close()
	}()
	src := &prefixedConn{Conn: conn, Reader: withAppHeader(conn)}
	tunnel.Bidirectional(src, stream)
}

// prefixedConn replaces the read side of a phone connection with a
// replayed (and possibly rewritten) stream while keeping writes intact.
type prefixedConn struct {
	net.Conn
	Reader io.Reader
}

func (c *prefixedConn) Read(p []byte) (int, error) { return c.Reader.Read(p) }

// withAppHeader reads the HTTP request head from a phone connection and
// returns a reader that replays it with X-Gotunnel-App added. Non-HTTP
// traffic (e.g. CONNECT) is replayed untouched.
func withAppHeader(conn net.Conn) io.Reader {
	br := bufio.NewReaderSize(conn, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	head := make([]byte, 0, 1024)
	buf := make([]byte, 1024)
	for len(head) < 64*1024 {
		n, err := br.Read(buf)
		if n > 0 {
			head = append(head, buf[:n]...)
		}
		if err != nil || headerComplete(head) {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})

	first := string(head)
	if nl := bytes.IndexAny(head, "\r\n"); nl >= 0 {
		first = string(head[:nl])
	}
	if isPlainHTTP(first) {
		if i := bytes.Index(head, []byte("\r\n\r\n")); i >= 0 {
			insert := i + 2
			merged := make([]byte, 0, len(head)+64)
			merged = append(merged, head[:insert]...)
			merged = append(merged, []byte("X-Gotunnel-App: "+clientIP(conn.RemoteAddr())+"\r\n")...)
			head = append(merged, head[insert:]...)
		} else if i := bytes.Index(head, []byte("\n\n")); i >= 0 {
			insert := i + 1
			merged := make([]byte, 0, len(head)+64)
			merged = append(merged, head[:insert]...)
			merged = append(merged, []byte("X-Gotunnel-App: "+clientIP(conn.RemoteAddr())+"\n")...)
			head = append(merged, head[insert:]...)
		}
	}
	return io.MultiReader(bytes.NewReader(head), br)
}

func headerComplete(head []byte) bool {
	return bytes.Contains(head, []byte("\r\n\r\n")) || bytes.Contains(head, []byte("\n\n"))
}

func isPlainHTTP(firstLine string) bool {
	fields := strings.Fields(firstLine)
	if len(fields) != 3 || !strings.HasPrefix(fields[2], "HTTP/1.") {
		return false
	}
	method := fields[0]
	return method != "CONNECT" && len(method) <= 16
}

// serveDirect keeps proxy clients working when no GoTunnel client is
// connected. It deliberately does not authenticate phone requests.
func (s *Server) serveDirect(conn net.Conn) {
	s.warns.Record(s.log, "no client session, proxying directly from server (open proxy)",
		"remote", conn.RemoteAddr())
	proxy.ServeDirect(conn, proxy.Options{
		DialTimeout: 10 * time.Second,
		Logger:      s.log,
		Warns:       s.warns,
	})
}

func clientIP(addr net.Addr) string {
	if addr == nil {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}
