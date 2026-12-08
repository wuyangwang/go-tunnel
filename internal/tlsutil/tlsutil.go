// Package tlsutil builds the mutual-TLS material GoTunnel uses.
//
// Both sides derive a private CA and their own leaf certificate from the
// shared token, so no certificate files are read, written or embedded.
// Knowing the token is the only credential.
package tlsutil

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"time"
)

// TokenServerConfig builds a mutual-TLS server config whose CA, server and
// client credentials are derived deterministically from a shared token.
func TokenServerConfig(token string) (*tls.Config, error) {
	cfg, err := tokenConfig(token, "server", x509.ExtKeyUsageServerAuth)
	if err != nil {
		return nil, err
	}
	cfg.ClientCAs = cfg.RootCAs
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.RootCAs = nil
	return cfg, nil
}

// TokenClientConfig is the client counterpart of TokenServerConfig.
func TokenClientConfig(token, serverName string) (*tls.Config, error) {
	cfg, err := tokenConfig(token, "client", x509.ExtKeyUsageClientAuth)
	if err != nil {
		return nil, err
	}
	cfg.ServerName = serverName
	cfg.InsecureSkipVerify = true //nolint:gosec // chain verified in VerifyConnection
	roots := cfg.RootCAs
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("tlsutil: server sent no certificate")
		}
		_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
			Roots:     roots,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			DNSName:   serverName,
		})
		return err
	}
	return cfg, nil
}

// tokenConfig builds a tls.Config presenting role's derived cert, signed by
// the CA derived from token, and trusting that CA in RootCAs.
func tokenConfig(token, role string, extKeyUsage x509.ExtKeyUsage) (*tls.Config, error) {
	if token == "" {
		return nil, errors.New("tlsutil: token-derived TLS requires a non-empty token")
	}
	caKey := deriveKey(token, "ca")
	caCertDER, err := selfSignedCA(caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caCertDER)
	if err != nil {
		return nil, err
	}

	leafKey := deriveKey(token, role)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "GoTunnel " + role, Organization: []string{"GoTunnel"}},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{extKeyUsage},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return nil, err
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	return &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leaf.Raw},
			PrivateKey:  leafKey,
		}},
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}, nil
}

var (
	notBefore = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	notAfter  = time.Date(2199, 12, 31, 23, 59, 59, 0, time.UTC)
)

func deriveKey(secret, purpose string) ed25519.PrivateKey {
	h := sha256.New()
	h.Write([]byte("gotunnel/token-tls/v1/"))
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write([]byte(secret))
	return ed25519.NewKeyFromSeed(h.Sum(nil)[:ed25519.SeedSize])
}

func selfSignedCA(key ed25519.PrivateKey) ([]byte, error) {
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "GoTunnel Token CA", Organization: []string{"GoTunnel"}},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	return x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
}
