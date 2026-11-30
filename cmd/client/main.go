// gotunnel-client: GoTunnel PC client (Windows).
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gotunnel/internal/client"
	"gotunnel/internal/clientcfg"
	"gotunnel/internal/daemon"
	"gotunnel/internal/protocol"
	"gotunnel/internal/tlsutil"
	"gotunnel/internal/version"
)

const certDir = "certs"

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

func certFlagsSet() bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "cert" || f.Name == "key" || f.Name == "ca" {
			set = true
		}
	})
	return set
}

func randomName() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "client-cli"
	}
	return "client-" + hex.EncodeToString(b)
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	var (
		serverAddr     = flag.String("server", "", "VPS address host:port (required)")
		port           = flag.Int("port", protocol.DefaultClientPort, "local proxy port to forward to (Charles)")
		local          = flag.String("local", "", "local proxy address to forward to (overrides -port; default 127.0.0.1:<port>)")
		cert           = flag.String("cert", certDir+"/"+tlsutil.ClientCertFile, "client certificate PEM")
		key            = flag.String("key", certDir+"/"+tlsutil.ClientKeyFile, "client private key PEM")
		ca             = flag.String("ca", certDir+"/"+tlsutil.CAFile, "CA PEM used to verify the server certificate")
		token          = flag.String("token", os.Getenv("GOTUNNEL_TOKEN"), "shared token matching the server (env GOTUNNEL_TOKEN); when no certificate files are given it also derives mutual-TLS certificates in memory")
		serverName     = flag.String("server-name", "", "expected server name for TLS hostname verification (default: verify chain only)")
		reconnectDelay = flag.Duration("reconnect-delay", time.Second, "delay between reconnect attempts")
		dialTimeout    = flag.Duration("dial-timeout", 5*time.Second, "dial timeout for server and local proxy")
		showVersion    = flag.Bool("version", false, "print version and exit")
	)
	if len(os.Args) > 1 && daemon.IsCommand(os.Args[1]) {
		runDaemon("gotunnel-client", os.Args[1], os.Args[2:])
		return
	}
	flag.Parse()

	if *showVersion {
		fmt.Printf("gotunnel-client %s\n", version.Version)
		return
	}
	log.Info("gotunnel-client starting", "version", version.Version)

	if *serverAddr == "" {
		fmt.Fprintln(os.Stderr, "gotunnel-client: -server is required (e.g. -server YOUR_VPS_IP:4567)")
		flag.Usage()
		os.Exit(2)
	}

	localAddr := *local
	if localAddr == "" {
		localAddr = fmt.Sprintf("127.0.0.1:%d", *port)
	}

	tlsConfig, source, err := clientcfg.LoadTLSConfig(clientcfg.Options{
		Cert:          *cert,
		Key:           *key,
		CA:            *ca,
		ServerName:    *serverName,
		Token:         *token,
		ExplicitCerts: certFlagsSet(),
	})
	if err != nil {
		log.Error("load TLS config", "err", err)
		os.Exit(1)
	}
	if source != "certificate files" {
		log.Info("using TLS config", "source", source)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err = client.Run(ctx, client.Options{
		ServerAddr:     *serverAddr,
		LocalAddr:      localAddr,
		TLSConfig:      tlsConfig,
		Token:          *token,
		Name:           randomName(),
		ReconnectDelay: *reconnectDelay,
		DialTimeout:    *dialTimeout,
		Logger:         log,
	})
	if err != nil {
		log.Error("client exited", "err", err)
		os.Exit(1)
	}
}
