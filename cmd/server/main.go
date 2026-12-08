// gotunnel-server: GoTunnel VPS server.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"gotunnel/internal/daemon"
	"gotunnel/internal/protocol"
	"gotunnel/internal/server"
	"gotunnel/internal/tlsutil"
	"gotunnel/internal/version"
)

func runDaemon(name, cmd string, args []string) {
	m, err := daemon.New(name)
	if err == nil {
		err = m.Handle(cmd, args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, name+":", err)
		os.Exit(1)
	}
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	var (
		listen      = flag.String("listen", "", "listen address (overrides -port)")
		port        = flag.Int("port", protocol.DefaultServerPort, "listen port")
		token       = flag.String("token", os.Getenv("GOTUNNEL_TOKEN"), "shared token (env GOTUNNEL_TOKEN); required to derive TLS and authenticate clients")
		maxStreams  = flag.Int("max-streams", server.DefaultMaxStreams, "max concurrent proxied connections per client session")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	if len(os.Args) > 1 && daemon.IsCommand(os.Args[1]) {
		runDaemon("gotunnel-server", os.Args[1], os.Args[2:])
		return
	}
	flag.Parse()

	if *showVersion {
		fmt.Printf("gotunnel-server %s\n", version.Version)
		return
	}
	log.Info("gotunnel-server starting", "version", version.Version)

	if *token == "" {
		log.Error("a token is required", "hint", "pass -token or set GOTUNNEL_TOKEN")
		os.Exit(1)
	}
	tlsConfig, err := tlsutil.TokenServerConfig(*token)
	if err != nil {
		log.Error("load TLS config", "err", err)
		os.Exit(1)
	}

	listenAddr := *listen
	if listenAddr == "" {
		listenAddr = fmt.Sprintf("0.0.0.0:%d", *port)
	}

	srv := server.New(server.Options{
		ListenAddr: listenAddr,
		TLSConfig:  tlsConfig,
		Token:      *token,
		MaxStreams: *maxStreams,
		Logger:     log,
	})
	if err := srv.Listen(); err != nil {
		log.Error("listen failed", "addr", listenAddr, "err", err)
		os.Exit(1)
	}
	log.Info("gotunnel-server listening", "addr", srv.Addr().String(), "max_streams", *maxStreams)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx) }()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
		_ = srv.Close()
		<-errCh
	case err := <-errCh:
		if err != nil {
			log.Error("serve failed", "err", err)
			os.Exit(1)
		}
	}
}
