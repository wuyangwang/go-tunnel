// Package clientcfg builds the mutual-TLS config used by the CLI and GUI
// clients. It is a thin wrapper over token-derived TLS: no certificate files.
package clientcfg

import (
	"crypto/tls"

	"gotunnel/internal/tlsutil"
)

// LoadTLSConfig derives the client's TLS config from the shared token.
func LoadTLSConfig(token, serverName string) (*tls.Config, error) {
	return tlsutil.TokenClientConfig(token, serverName)
}
