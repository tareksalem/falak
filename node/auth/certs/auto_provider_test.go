package certs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tareksalem/falak/node/auth/clusterkeys"
	"github.com/tareksalem/falak/node/auth/nodekeys"
)

const (
	testPSK         = "test-psk-must-be-at-least-32-chars"
	testClusterPath = "prod/dc1"
)

func mustRootKey(t *testing.T, psk string, clusterPath string) *clusterkeys.ClusterRootKey {
	t.Helper()
	key, err := clusterkeys.DeriveClusterRootKey([]byte(psk), clusterPath)
	if err != nil {
		t.Fatalf("DeriveClusterRootKey: %v", err)
	}
	return key
}

func TestCreateClusterCACert_DeterministicBytes(t *testing.T) {
	key1 := mustRootKey(t, testPSK, testClusterPath)
	key2 := mustRootKey(t, testPSK, testClusterPath)

	cert1, err := CreateClusterCACert(testClusterPath, key1)
	if err != nil {
		t.Fatalf("CreateClusterCACert: %v", err)
	}
	cert2, err := CreateClusterCACert(testClusterPath, key2)
	if err != nil {
		t.Fatalf("CreateClusterCACert: %v", err)
	}

	b1, err := cert1.Marshal()
	if err != nil {
		t.Fatalf("marshal cert1: %v", err)
	}
	b2, err := cert2.Marshal()
	if err != nil {
		t.Fatalf("marshal cert2: %v", err)
	}

	if !bytes.Equal(b1, b2) {
		t.Fatalf("CA cert bytes differ across derivations")
	}
}

func TestCreateClusterCACert_DifferentClusterPathsDiffer(t *testing.T) {
	keyA := mustRootKey(t, testPSK, "prod/dc1")
	keyB := mustRootKey(t, testPSK, "prod/dc2")

	certA, err := CreateClusterCACert("prod/dc1", keyA)
	if err != nil {
		t.Fatalf("createA: %v", err)
	}
	certB, err := CreateClusterCACert("prod/dc2", keyB)
	if err != nil {
		t.Fatalf("createB: %v", err)
	}

	ba, _ := certA.Marshal()
	bb, _ := certB.Marshal()

	if bytes.Equal(ba, bb) {
		t.Fatalf("CA certs for different cluster paths should differ")
	}
}

func TestCreateClusterCACert_NeverExpires(t *testing.T) {
	key := mustRootKey(t, testPSK, testClusterPath)
	cert, err := CreateClusterCACert(testClusterPath, key)
	if err != nil {
		t.Fatalf("CreateClusterCACert: %v", err)
	}

	if cert.ExpiresAt != nil {
		t.Fatalf("ExpiresAt should be nil for CA cert, got %v", cert.ExpiresAt)
	}
	if cert.IsExpired() {
		t.Fatalf("CA cert should not be expired")
	}
}

func TestCreateClusterCACert_SelfVerifies(t *testing.T) {
	key := mustRootKey(t, testPSK, testClusterPath)
	cert, err := CreateClusterCACert(testClusterPath, key)
	if err != nil {
		t.Fatalf("CreateClusterCACert: %v", err)
	}

	if !cert.IsSelfSigned {
		t.Fatalf("CA cert should be self-signed")
	}
	if cert.NodeId != ClusterCANodeID {
		t.Fatalf("expected NodeId=%q, got %q", ClusterCANodeID, cert.NodeId)
	}
	if cert.IssuerNodeId != ClusterCANodeID {
		t.Fatalf("expected IssuerNodeId=%q, got %q", ClusterCANodeID, cert.IssuerNodeId)
	}

	ok := cert.VerifyWithClusterRoot(key)
	if !ok {
		t.Fatalf("CA cert should verify against its own root key")
	}
}

func TestAutoProvider_CACertificateReturnsCert(t *testing.T) {
	key := mustRootKey(t, testPSK, testClusterPath)

	p, err := NewAutoProvider(
		WithAutoClusterPath(testClusterPath),
		WithAutoRootKey(key),
	)
	if err != nil {
		t.Fatalf("NewAutoProvider: %v", err)
	}

	cert, err := p.CACertificate()
	if err != nil {
		t.Fatalf("CACertificate: %v", err)
	}
	if cert == nil {
		t.Fatalf("CACertificate returned nil")
	}
	if !cert.IsSelfSigned || cert.NodeId != ClusterCANodeID {
		t.Fatalf("unexpected CA cert: %+v", cert.NodeCertificate)
	}
}

func TestAutoProvider_PersistsCACertToDisk(t *testing.T) {
	dataDir := t.TempDir()
	km := nodekeys.NewManager(dataDir)
	key := mustRootKey(t, testPSK, testClusterPath)

	p, err := NewAutoProvider(
		WithAutoClusterPath(testClusterPath),
		WithAutoRootKey(key),
		WithAutoKeyManager(km),
	)
	if err != nil {
		t.Fatalf("NewAutoProvider: %v", err)
	}

	caPath := km.CACertPath(testClusterPath)
	if _, err := os.Stat(caPath); err != nil {
		t.Fatalf("ca.pem not written: %v", err)
	}

	loaded, err := LoadCAFromFile(caPath)
	if err != nil {
		t.Fatalf("LoadCAFromFile: %v", err)
	}

	inMem, err := p.CACertificate()
	if err != nil {
		t.Fatalf("CACertificate: %v", err)
	}

	inMemBytes, _ := inMem.Marshal()
	diskBytes, _ := loaded.Marshal()
	if !bytes.Equal(inMemBytes, diskBytes) {
		t.Fatalf("on-disk ca.pem differs from in-memory cert")
	}

	// Directory permission check (0700 for private, but file is 0600)
	info, err := os.Stat(caPath)
	if err != nil {
		t.Fatalf("stat ca.pem: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected ca.pem perms 0600, got %o", perm)
	}

	// Parent cluster dir should exist
	clusterDir := filepath.Dir(caPath)
	if _, err := os.Stat(clusterDir); err != nil {
		t.Fatalf("cluster dir missing: %v", err)
	}
}

func TestAutoProvider_OverwritesCACertOnEveryStart(t *testing.T) {
	dataDir := t.TempDir()
	km := nodekeys.NewManager(dataDir)
	key := mustRootKey(t, testPSK, testClusterPath)

	// First start — writes the file.
	if _, err := NewAutoProvider(
		WithAutoClusterPath(testClusterPath),
		WithAutoRootKey(key),
		WithAutoKeyManager(km),
	); err != nil {
		t.Fatalf("first NewAutoProvider: %v", err)
	}

	// Corrupt the file on disk.
	caPath := km.CACertPath(testClusterPath)
	if err := os.WriteFile(caPath, []byte("garbage"), 0o600); err != nil {
		t.Fatalf("write garbage: %v", err)
	}

	// Second start — must overwrite with a valid CA cert.
	p2, err := NewAutoProvider(
		WithAutoClusterPath(testClusterPath),
		WithAutoRootKey(key),
		WithAutoKeyManager(km),
	)
	if err != nil {
		t.Fatalf("second NewAutoProvider: %v", err)
	}

	loaded, err := LoadCAFromFile(caPath)
	if err != nil {
		t.Fatalf("LoadCAFromFile after overwrite: %v", err)
	}

	inMem, _ := p2.CACertificate()
	inMemBytes, _ := inMem.Marshal()
	diskBytes, _ := loaded.Marshal()
	if !bytes.Equal(inMemBytes, diskBytes) {
		t.Fatalf("disk cert not overwritten deterministically")
	}
}
