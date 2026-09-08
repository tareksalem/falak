package certs

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"net"
	"testing"
	"time"

	"github.com/tareksalem/falak/node/auth/clusterkeys"
)

func testRootKey(t *testing.T, cluster string) *clusterkeys.ClusterRootKey {
	t.Helper()
	rk, err := clusterkeys.DeriveClusterRootKey([]byte("mysupersecretkey1234567890123456"), cluster)
	if err != nil {
		t.Fatalf("derive root key: %v", err)
	}
	return rk
}

// TestClusterTLSCA_Deterministic proves the x509 CA is byte-identical across
// independent derivations — the property that lets ca.pem be derived on every
// node with zero distribution.
func TestClusterTLSCA_Deterministic(t *testing.T) {
	const cluster = "test/dc1/prod"
	c1, k1, err := ClusterTLSCA(cluster, testRootKey(t, cluster))
	if err != nil {
		t.Fatalf("CA 1: %v", err)
	}
	c2, k2, err := ClusterTLSCA(cluster, testRootKey(t, cluster))
	if err != nil {
		t.Fatalf("CA 2: %v", err)
	}
	if !bytes.Equal(c1, c2) {
		t.Fatal("CA cert PEM must be byte-identical across derivations (zero-distribution property)")
	}
	if !bytes.Equal(k1, k2) {
		t.Fatal("CA key PEM must be byte-identical across derivations")
	}

	// It is a valid, self-signed x509 CA.
	blk, _ := pem.Decode(c1)
	caCert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	if !caCert.IsCA {
		t.Error("CA cert must have IsCA=true")
	}
	if caCert.PublicKeyAlgorithm != x509.Ed25519 {
		t.Errorf("CA key alg = %v, want Ed25519", caCert.PublicKeyAlgorithm)
	}

	// A CA derived for a different cluster differs.
	cOther, _, err := ClusterTLSCA("test/dc1/staging", testRootKey(t, "test/dc1/staging"))
	if err != nil {
		t.Fatalf("other CA: %v", err)
	}
	if bytes.Equal(c1, cOther) {
		t.Fatal("CA must differ per cluster path")
	}
}

// TestIssueServerLeaf_ChainsToCA proves a minted server leaf verifies against
// the cluster CA for its SANs, carries serverAuth, and uses a fresh ephemeral
// key each issuance.
func TestIssueServerLeaf_ChainsToCA(t *testing.T) {
	const cluster = "test/dc1/prod"
	caCertPEM, caKeyPEM, err := ClusterTLSCA(cluster, testRootKey(t, cluster))
	if err != nil {
		t.Fatalf("CA: %v", err)
	}

	dns := []string{"localhost", "node1"}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	leafPEM, leafKeyPEM, err := IssueServerLeaf(caCertPEM, caKeyPEM, dns, ips, time.Hour)
	if err != nil {
		t.Fatalf("issue leaf: %v", err)
	}

	// The leaf must verify against the CA for a SAN name.
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caCertPEM) {
		t.Fatal("append CA to pool")
	}
	lb, _ := pem.Decode(leafPEM)
	leaf, err := x509.ParseCertificate(lb.Bytes)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:     roots,
		DNSName:   "localhost",
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("leaf must chain to CA for a SAN: %v", err)
	}
	// A name NOT in the SANs must fail (SAN discipline).
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "evil.example.com"}); err == nil {
		t.Fatal("leaf must NOT verify for a name absent from its SANs")
	}

	// Ephemeral: a second issuance yields a different key.
	_, leafKeyPEM2, err := IssueServerLeaf(caCertPEM, caKeyPEM, dns, ips, time.Hour)
	if err != nil {
		t.Fatalf("issue leaf 2: %v", err)
	}
	if bytes.Equal(leafKeyPEM, leafKeyPEM2) {
		t.Fatal("server leaf key must be a fresh ephemeral key each issuance")
	}
}
