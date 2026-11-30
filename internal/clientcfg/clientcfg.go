// Package clientcfg builds the mutual-TLS config shared by the CLI and GUI
// clients, so both use the same certificate selection rules.
package clientcfg

import (
	"crypto/tls"
	"errors"
	"os"

	"gotunnel/internal/tlsutil"
)

const CertDir = "certs"

// Options describes where client certificates come from.
type Options struct {
	Cert, Key, CA string
	ServerName    string
	Token         string
	// ExplicitCerts is true when the user set -cert/-key/-ca.
	ExplicitCerts bool
}

// LoadTLSConfig returns the TLS config and a short source label for logs.
func LoadTLSConfig(opts Options) (*tls.Config, string, error) {
	switch {
	case opts.ExplicitCerts:
		cfg, err := tlsutil.LoadClientConfig(opts.Cert, opts.Key, opts.CA, opts.ServerName)
		return cfg, "certificate files", err
	case hasEmbedded():
		certPEM, keyPEM, caPEM, _ := tlsutil.EmbeddedClientCerts()
		cfg, err := tlsutil.ClientConfigFromPEM(certPEM, keyPEM, caPEM, opts.ServerName)
		return cfg, "build-time embedded certificates", err
	case certsOnDisk():
		cfg, err := tlsutil.LoadClientConfig(opts.Cert, opts.Key, opts.CA, opts.ServerName)
		return cfg, "certificate files", err
	case opts.Token != "":
		cfg, err := tlsutil.TokenClientConfig(opts.Token, opts.ServerName)
		return cfg, "token-derived TLS", err
	default:
		return nil, "", errors.New("no certificate files and no token: supply -token or certificate files")
	}
}

func hasEmbedded() bool {
	_, _, _, ok := tlsutil.EmbeddedClientCerts()
	return ok
}

func certsOnDisk() bool {
	return fileExists(CertDir+"/"+tlsutil.ClientCertFile) &&
		fileExists(CertDir+"/"+tlsutil.ClientKeyFile) &&
		fileExists(CertDir+"/"+tlsutil.CAFile)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
