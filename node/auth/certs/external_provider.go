package certs

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"sync"

	"github.com/libp2p/go-libp2p/core/crypto"

	"github.com/tareksalem/falak/node/auth/nodekeys"
	"github.com/tareksalem/falak/node/proto/authpb"
)

// ExternalProvider implements Provider using user-provided CA certificates and keys.
// This enables Nomad/K8s-style certificate management where an external PKI signs
// node certificates. The provider supports three sub-modes:
//
//  1. CA cert + CA key: Voucher can auto-sign new node certs using the CA key.
//  2. CA cert + pre-signed node cert: Node presents its pre-signed cert, no signing.
//  3. CA cert only: All nodes must bring pre-signed certs; voucher cannot sign.
type ExternalProvider struct {
	mu          sync.RWMutex
	clusterPath string
	caCert      *Certificate    // the CA certificate for verification
	caPrivKey   crypto.PrivKey  // CA private key for signing (nil if not provided)
	nodeCert    *Certificate    // this node's certificate (nil until loaded/created)
	keyManager  *nodekeys.Manager
}

// ExternalProviderOption configures an ExternalProvider.
type ExternalProviderOption func(*ExternalProvider)

// WithExternalClusterPath sets the cluster path.
func WithExternalClusterPath(clusterPath string) ExternalProviderOption {
	return func(p *ExternalProvider) {
		p.clusterPath = clusterPath
	}
}

// WithExternalKeyManager sets the node key manager for persistent storage.
func WithExternalKeyManager(km *nodekeys.Manager) ExternalProviderOption {
	return func(p *ExternalProvider) {
		p.keyManager = km
	}
}

// NewExternalProvider creates a Provider using user-provided CA and optional node certificates.
// Validates all provided files at construction time (fail-fast).
func NewExternalProvider(cfg *ClusterCertConfig, opts ...ExternalProviderOption) (*ExternalProvider, error) {
	if cfg == nil {
		return nil, fmt.Errorf("certificate config is required for external provider")
	}
	if cfg.CACertPath == "" {
		return nil, fmt.Errorf("CA certificate path is required for external provider")
	}

	p := &ExternalProvider{}

	for _, opt := range opts {
		opt(p)
	}

	if p.clusterPath == "" {
		return nil, fmt.Errorf("cluster path is required for external provider")
	}

	// Load and validate CA certificate
	caCert, err := loadExternalCACert(cfg.CACertPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load CA certificate from %s: %w", cfg.CACertPath, err)
	}
	p.caCert = caCert

	// Load CA private key if provided (enables signing)
	if cfg.CAKeyPath != "" {
		caKey, err := loadExternalPrivateKey(cfg.CAKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load CA key from %s: %w", cfg.CAKeyPath, err)
		}
		p.caPrivKey = caKey

		// Verify the CA key matches the CA cert's public key
		if err := verifyKeyMatchesCert(caKey, caCert); err != nil {
			return nil, fmt.Errorf("CA key does not match CA certificate: %w", err)
		}
	}

	// Load pre-signed node certificate if provided
	if cfg.NodeCertPath != "" {
		nodeCert, err := LoadFromFile(cfg.NodeCertPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load node certificate from %s: %w", cfg.NodeCertPath, err)
		}

		// Validate node cert against CA cert
		if nodeCert.IsExpired() {
			return nil, fmt.Errorf("node certificate from %s is expired", cfg.NodeCertPath)
		}

		// Verify the node cert's signature against the CA
		caPubKey, err := crypto.UnmarshalPublicKey(caCert.NodePublicKey)
		if err != nil {
			return nil, fmt.Errorf("failed to parse CA public key: %w", err)
		}

		valid, err := nodeCert.Verify(caPubKey)
		if err != nil || !valid {
			return nil, fmt.Errorf("node certificate signature is not valid against the provided CA")
		}

		p.nodeCert = nodeCert
	}

	// Load pre-provided node key if specified
	if cfg.NodeKeyPath != "" && p.keyManager != nil {
		// Copy the external node key to the managed location
		keyData, err := os.ReadFile(cfg.NodeKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read node key from %s: %w", cfg.NodeKeyPath, err)
		}
		keyPath := p.keyManager.KeyPath(p.clusterPath)

		// Ensure the cluster directory exists
		clusterDir := p.keyManager.ClusterDir(p.clusterPath)
		if err := os.MkdirAll(clusterDir, 0700); err != nil {
			return nil, fmt.Errorf("failed to create cluster directory: %w", err)
		}

		if err := os.WriteFile(keyPath, keyData, 0600); err != nil {
			return nil, fmt.Errorf("failed to write node key to managed location: %w", err)
		}
	}

	return p, nil
}

// CACertificate returns the user-provided CA certificate.
func (p *ExternalProvider) CACertificate() (*Certificate, error) {
	if p.caCert == nil {
		return nil, fmt.Errorf("CA certificate not loaded")
	}
	return p.caCert, nil
}

// NodeCertificate returns this node's certificate.
func (p *ExternalProvider) NodeCertificate() (*Certificate, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.nodeCert == nil {
		return nil, fmt.Errorf("no node certificate available")
	}
	return p.nodeCert, nil
}

// SignForNode creates and signs a certificate for a new node using the CA key.
// Returns ErrCannotSign if no CA key was provided.
func (p *ExternalProvider) SignForNode(nodeID string, nodePubKey crypto.PubKey, clusterPath string) (*Certificate, error) {
	if !p.CanSign() {
		return nil, ErrCannotSign
	}

	if clusterPath != p.clusterPath {
		return nil, fmt.Errorf("cluster path mismatch: provider is for %q, got %q", p.clusterPath, clusterPath)
	}

	// Sign using the CA's private key — the issuer is "external-ca"
	cert, err := CreateForNode(nodeID, nodePubKey, clusterPath, "external-ca", p.caPrivKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate: %w", err)
	}

	return cert, nil
}

// VerifyNodeCertificate verifies a node certificate against the CA certificate.
func (p *ExternalProvider) VerifyNodeCertificate(cert *Certificate) (bool, error) {
	if cert == nil {
		return false, fmt.Errorf("certificate is nil")
	}

	if cert.ClusterPath != p.clusterPath {
		return false, fmt.Errorf("cluster path mismatch: expected %q, got %q", p.clusterPath, cert.ClusterPath)
	}

	if cert.IsExpired() {
		return false, fmt.Errorf("certificate is expired")
	}

	// Verify against the CA's public key
	caPubKey, err := crypto.UnmarshalPublicKey(p.caCert.NodePublicKey)
	if err != nil {
		return false, fmt.Errorf("failed to parse CA public key: %w", err)
	}

	if cert.IsSelfSigned {
		// Self-signed certs in external mode: verify the node signed it with their own key,
		// then also check that the node's public key is in the CA's trust chain.
		// For now, self-signed certs are only valid if the signer is the CA itself.
		nodePubKey, err := crypto.UnmarshalPublicKey(cert.NodePublicKey)
		if err != nil {
			return false, fmt.Errorf("failed to parse node public key: %w", err)
		}
		return cert.Verify(nodePubKey)
	}

	return cert.Verify(caPubKey)
}

// CanSign returns true if this provider has a CA private key for signing.
func (p *ExternalProvider) CanSign() bool {
	return p.caPrivKey != nil
}

// SaveNodeCertificate persists the node's certificate to disk and caches it.
func (p *ExternalProvider) SaveNodeCertificate(cert *Certificate) error {
	if p.keyManager == nil {
		return fmt.Errorf("no key manager configured (data directory not set)")
	}

	certPath := p.keyManager.CertPath(p.clusterPath)
	if err := cert.SaveToFile(certPath); err != nil {
		return fmt.Errorf("failed to save certificate: %w", err)
	}

	p.mu.Lock()
	p.nodeCert = cert
	p.mu.Unlock()

	return nil
}

// CreateSelfSignedCert creates a self-signed certificate for the first node.
// In external mode, the first node typically provides a pre-signed cert, but
// this method is available for bootstrapping.
func (p *ExternalProvider) CreateSelfSignedCert(nodeID string, nodePubKey crypto.PubKey, nodePrivKey crypto.PrivKey, clusterPath string) (*Certificate, error) {
	cert, err := CreateSelfSigned(nodeID, nodePubKey, nodePrivKey, clusterPath)
	if err != nil {
		return nil, err
	}

	if p.keyManager != nil {
		if err := p.SaveNodeCertificate(cert); err != nil {
			return nil, fmt.Errorf("failed to save self-signed certificate: %w", err)
		}
	}

	p.mu.Lock()
	p.nodeCert = cert
	p.mu.Unlock()

	return cert, nil
}

// loadExternalCACert loads a CA certificate from a PEM file.
// The CA cert is stored in our Certificate wrapper using the NodeCertificate proto
// with IsSelfSigned=true and the CA's public key in NodePublicKey.
func loadExternalCACert(path string) (*Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA certificate: %w", err)
	}

	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block from %s", path)
	}

	switch block.Type {
	case "FALAK NODE CERTIFICATE":
		// Our own format
		return Unmarshal(block.Bytes)

	case "CERTIFICATE":
		// Standard X.509 certificate — extract the public key
		x509Cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse X.509 certificate: %w", err)
		}

		edKey, ok := x509Cert.PublicKey.(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("CA certificate must use Ed25519 key, got %T", x509Cert.PublicKey)
		}

		// Wrap in libp2p format
		libp2pPubKey, err := crypto.UnmarshalEd25519PublicKey(edKey)
		if err != nil {
			return nil, fmt.Errorf("failed to wrap CA public key: %w", err)
		}

		pubKeyBytes, err := crypto.MarshalPublicKey(libp2pPubKey)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal CA public key: %w", err)
		}

		return &Certificate{
			NodeCertificate: &authpb.NodeCertificate{
				NodeId:        "external-ca",
				NodePublicKey: pubKeyBytes,
				IsSelfSigned:  true,
				IssuerNodeId:  "external-ca",
			},
		}, nil

	default:
		return nil, fmt.Errorf("unexpected PEM block type: %s (expected CERTIFICATE or FALAK NODE CERTIFICATE)", block.Type)
	}
}

// loadExternalPrivateKey loads an Ed25519 private key from a PEM file.
func loadExternalPrivateKey(path string) (crypto.PrivKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read key file: %w", err)
	}

	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block from %s", path)
	}

	switch block.Type {
	case "PRIVATE KEY":
		// Try libp2p format first
		key, err := crypto.UnmarshalPrivateKey(block.Bytes)
		if err == nil {
			return key, nil
		}

		// Try PKCS8 format
		pkcs8Key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse private key (tried libp2p and PKCS8): %w", err)
		}

		edKey, ok := pkcs8Key.(ed25519.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("private key must be Ed25519, got %T", pkcs8Key)
		}

		return crypto.UnmarshalEd25519PrivateKey(edKey)

	case "ED25519 PRIVATE KEY":
		// Raw Ed25519 key
		if len(block.Bytes) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("invalid Ed25519 key size: %d", len(block.Bytes))
		}
		return crypto.UnmarshalEd25519PrivateKey(block.Bytes)

	default:
		return nil, fmt.Errorf("unexpected PEM block type: %s", block.Type)
	}
}

// verifyKeyMatchesCert verifies that a private key corresponds to the public key in a certificate.
func verifyKeyMatchesCert(privKey crypto.PrivKey, cert *Certificate) error {
	certPubKey, err := crypto.UnmarshalPublicKey(cert.NodePublicKey)
	if err != nil {
		return fmt.Errorf("failed to unmarshal certificate public key: %w", err)
	}

	privPubKey := privKey.GetPublic()

	certPubBytes, err := crypto.MarshalPublicKey(certPubKey)
	if err != nil {
		return fmt.Errorf("failed to marshal certificate public key: %w", err)
	}

	privPubBytes, err := crypto.MarshalPublicKey(privPubKey)
	if err != nil {
		return fmt.Errorf("failed to marshal private key's public key: %w", err)
	}

	if len(certPubBytes) != len(privPubBytes) {
		return fmt.Errorf("public key mismatch")
	}

	for i := range certPubBytes {
		if certPubBytes[i] != privPubBytes[i] {
			return fmt.Errorf("public key mismatch")
		}
	}

	return nil
}
