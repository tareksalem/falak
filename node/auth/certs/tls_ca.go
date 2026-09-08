package certs

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"time"

	"github.com/tareksalem/falak/node/auth/clusterkeys"
)

// tlsCANotBefore / tlsCANotAfter fix the CA validity window so the derived x509
// CA is byte-deterministic across nodes (mirrors the protobuf CreateClusterCACert
// determinism). Ed25519 signatures are deterministic (RFC 8032), so with a fixed
// template every node holding the same root key produces identical CA bytes.
var (
	tlsCANotBefore = time.Unix(0, 0).UTC()
	tlsCANotAfter  = time.Unix(0, 0).UTC().AddDate(100, 0, 0)
)

// DefaultServerLeafValidity is the default lifetime of an API server leaf cert.
const DefaultServerLeafValidity = 30 * 24 * time.Hour

// ClusterTLSCA builds the deterministic x509 TLS certificate authority for a
// cluster. Its private key IS the Ed25519 cluster root key, so every node with
// the PSK derives byte-identical CA cert + key PEM — `ca.pem` needs zero
// distribution, exactly like the protobuf cluster CA. This is the trust anchor
// the API server's TLS leaf chains to and the CLI pins via RootCAs. The root
// key stays domain-separated from API-token signing (see clusterkeys).
func ClusterTLSCA(clusterPath string, rootKey *clusterkeys.ClusterRootKey) (certPEM, keyPEM []byte, err error) {
	if rootKey == nil {
		return nil, nil, fmt.Errorf("cluster root key is required")
	}
	if clusterPath == "" {
		return nil, nil, fmt.Errorf("cluster path is required")
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName:         "falak cluster TLS CA",
			Organization:       []string{"falak"},
			OrganizationalUnit: []string{clusterPath},
		},
		NotBefore:             tlsCANotBefore,
		NotAfter:              tlsCANotAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}

	// Self-signed: parent == template, public key == CA pub, signer == CA priv.
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, rootKey.PublicKey, rootKey.PrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create x509 CA: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(rootKey.PrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal CA key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	return certPEM, keyPEM, nil
}

// IssueServerLeaf mints an ephemeral x509 server certificate for the API
// listener, signed by the cluster TLS CA. The leaf carries a FRESH Ed25519 key
// (never persisted — regenerated each start), serverAuth EKU, and the supplied
// SANs (the fixed local set plus any operator-declared --api-tls-san). validity
// bounds the leaf's lifetime; the caller rotates on restart / near expiry.
//
// SANs are supplied explicitly, never auto-detected from every routable IP
// (multi-homed / NAT / floating-IP fragility). A remote operator dialing an
// address absent from the cert adds a SAN or uses --tls-skip-verify (dev only).
func IssueServerLeaf(caCertPEM, caKeyPEM []byte, dnsSANs []string, ipSANs []net.IP, validity time.Duration) (certPEM, keyPEM []byte, err error) {
	caCert, caKey, err := parseTLSCA(caCertPEM, caKeyPEM)
	if err != nil {
		return nil, nil, err
	}
	if validity <= 0 {
		validity = DefaultServerLeafValidity
	}

	leafPub, leafPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate leaf key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, fmt.Errorf("leaf serial: %w", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "falak api server", Organization: []string{"falak"}},
		NotBefore:    now.Add(-1 * time.Minute),
		NotAfter:     now.Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsSANs,
		IPAddresses:  ipSANs,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, leafPub, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create server leaf: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(leafPriv)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal leaf key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	return certPEM, keyPEM, nil
}

func parseTLSCA(caCertPEM, caKeyPEM []byte) (*x509.Certificate, ed25519.PrivateKey, error) {
	cb, _ := pem.Decode(caCertPEM)
	if cb == nil || cb.Type != "CERTIFICATE" {
		return nil, nil, fmt.Errorf("invalid CA cert PEM")
	}
	caCert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse CA cert: %w", err)
	}
	kb, _ := pem.Decode(caKeyPEM)
	if kb == nil {
		return nil, nil, fmt.Errorf("invalid CA key PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse CA key: %w", err)
	}
	edKey, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("CA key is not Ed25519")
	}
	return caCert, edKey, nil
}
