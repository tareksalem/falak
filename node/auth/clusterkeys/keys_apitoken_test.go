package clusterkeys

import (
	"bytes"
	"testing"
)

// TestDeriveAPITokenKey_Deterministic verifies the API-token signing key is a
// pure function of (PSK, clusterPath): every node with the same PSK derives the
// identical key, which is what lets any node verify any token offline.
func TestDeriveAPITokenKey_Deterministic(t *testing.T) {
	psk := []byte("mysupersecretkey1234567890123456")
	const cluster = "test/dc1/prod"

	a, err := DeriveAPITokenKey(psk, cluster)
	if err != nil {
		t.Fatalf("derive a: %v", err)
	}
	b, err := DeriveAPITokenKey(psk, cluster)
	if err != nil {
		t.Fatalf("derive b: %v", err)
	}
	if !bytes.Equal(a.PrivateKey, b.PrivateKey) || !bytes.Equal(a.PublicKey, b.PublicKey) {
		t.Fatal("same (PSK, cluster) must derive byte-identical API token keys")
	}

	// Sign/verify round-trips with the derived key.
	msg := []byte("flk canonical token bytes")
	sig := a.Sign(msg)
	if !b.Verify(msg, sig) {
		t.Fatal("a-signed token must verify under an independently-derived key b")
	}
	if a.Verify(msg, append([]byte{}, append(sig[:len(sig)-1], sig[len(sig)-1]^0xff)...)) {
		t.Fatal("a tampered signature must not verify")
	}
}

// TestDeriveAPITokenKey_DomainSeparated proves the token key is cryptographically
// independent of the cluster root key (different HKDF info) and differs per
// cluster path — a token signature can never be confused with a cert signature,
// and a token from one cluster can't verify in another.
func TestDeriveAPITokenKey_DomainSeparated(t *testing.T) {
	psk := []byte("mysupersecretkey1234567890123456")

	tok, err := DeriveAPITokenKey(psk, "test/dc1/prod")
	if err != nil {
		t.Fatalf("derive token key: %v", err)
	}
	root, err := DeriveClusterRootKey(psk, "test/dc1/prod")
	if err != nil {
		t.Fatalf("derive root key: %v", err)
	}
	if bytes.Equal(tok.PrivateKey, root.PrivateKey) {
		t.Fatal("API token key MUST differ from the cluster root key (domain separation)")
	}

	other, err := DeriveAPITokenKey(psk, "test/dc1/staging")
	if err != nil {
		t.Fatalf("derive other-cluster key: %v", err)
	}
	if bytes.Equal(tok.PrivateKey, other.PrivateKey) {
		t.Fatal("API token key MUST differ per cluster path")
	}

	// Empty inputs are rejected.
	if _, err := DeriveAPITokenKey(nil, "c"); err == nil {
		t.Error("empty PSK must be rejected")
	}
	if _, err := DeriveAPITokenKey(psk, ""); err == nil {
		t.Error("empty cluster path must be rejected")
	}
}
