package certs

import (
	"fmt"
	"os"
	"sync"

	"github.com/libp2p/go-libp2p/core/crypto"

	"github.com/tareksalem/falak/node/auth/clusterkeys"
	"github.com/tareksalem/falak/node/auth/nodekeys"
)

// AutoProvider implements Provider using a PSK-derived cluster root key.
// It auto-generates node keys and signs certificates with the cluster root key.
// All nodes with the same PSK derive the same root key, enabling mutual verification.
//
// The provider also synthesises a deterministic self-signed cluster CA certificate
// from the root key, so CACertificate() returns a real cert just like external mode.
// The CA cert is persisted to disk (<cluster-dir>/ca.pem) for operator visibility;
// the file is overwritten on every start because the PSK is the source of truth.
type AutoProvider struct {
	mu          sync.RWMutex
	clusterPath string
	rootKey     *clusterkeys.ClusterRootKey
	keyManager  *nodekeys.Manager
	caCert      *Certificate // deterministic CA cert derived from rootKey
	nodeCert    *Certificate // cached after creation/load
}

// AutoProviderOption configures an AutoProvider.
type AutoProviderOption func(*AutoProvider)

// WithAutoClusterPath sets the cluster path.
func WithAutoClusterPath(clusterPath string) AutoProviderOption {
	return func(p *AutoProvider) {
		p.clusterPath = clusterPath
	}
}

// WithAutoRootKey sets the PSK-derived cluster root key.
func WithAutoRootKey(rootKey *clusterkeys.ClusterRootKey) AutoProviderOption {
	return func(p *AutoProvider) {
		p.rootKey = rootKey
	}
}

// WithAutoKeyManager sets the node key manager for persistent storage.
func WithAutoKeyManager(km *nodekeys.Manager) AutoProviderOption {
	return func(p *AutoProvider) {
		p.keyManager = km
	}
}

// NewAutoProvider creates a Provider that uses PSK-derived keys for certificate operations.
// The root key is derived from the PSK during cluster setup and passed here.
func NewAutoProvider(opts ...AutoProviderOption) (*AutoProvider, error) {
	p := &AutoProvider{}

	for _, opt := range opts {
		opt(p)
	}

	if p.rootKey == nil {
		return nil, fmt.Errorf("cluster root key is required for auto provider")
	}
	if p.clusterPath == "" {
		return nil, fmt.Errorf("cluster path is required for auto provider")
	}

	// Derive the deterministic cluster CA certificate from the root key.
	caCert, err := CreateClusterCACert(p.clusterPath, p.rootKey)
	if err != nil {
		return nil, fmt.Errorf("failed to derive cluster CA certificate: %w", err)
	}
	p.caCert = caCert

	// Persist the CA cert next to the node key/cert so operators can inspect it.
	// The PSK is the source of truth, so we overwrite whatever is already there.
	if p.keyManager != nil {
		clusterDir := p.keyManager.ClusterDir(p.clusterPath)
		if err := os.MkdirAll(clusterDir, 0700); err != nil {
			return nil, fmt.Errorf("failed to create cluster directory: %w", err)
		}
		if err := caCert.SaveCAToFile(p.keyManager.CACertPath(p.clusterPath)); err != nil {
			return nil, fmt.Errorf("failed to persist cluster CA certificate: %w", err)
		}

		// Try to load existing node certificate from disk
		if cert, err := LoadFromFile(p.keyManager.CertPath(p.clusterPath)); err == nil {
			p.nodeCert = cert
		}
	}

	return p, nil
}

// CACertificate returns the deterministic cluster CA certificate derived from
// the PSK root key. The same (PSK, clusterPath) produces byte-identical bytes
// on every node.
func (p *AutoProvider) CACertificate() (*Certificate, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.caCert == nil {
		return nil, fmt.Errorf("cluster CA certificate not initialised")
	}
	return p.caCert, nil
}

// NodeCertificate returns this node's certificate for the cluster.
func (p *AutoProvider) NodeCertificate() (*Certificate, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.nodeCert == nil {
		return nil, fmt.Errorf("no node certificate available (not yet created or loaded)")
	}
	return p.nodeCert, nil
}

// SignForNode creates and signs a certificate for a new node joining the cluster.
// In auto mode, the voucher's private key signs the cert (not the cluster root key),
// because the voucher is the one who authenticated the joining node via challenge-response.
// The voucherKey parameter is the voucher's identity key.
func (p *AutoProvider) SignForNode(nodeID string, nodePubKey crypto.PubKey, clusterPath string) (*Certificate, error) {
	if clusterPath != p.clusterPath {
		return nil, fmt.Errorf("cluster path mismatch: provider is for %q, got %q", p.clusterPath, clusterPath)
	}

	// In auto mode, we need the voucher's key to sign. But the Provider interface
	// doesn't pass the voucher key — it's the authenticator's private key.
	// This is handled by the authenticator calling CreateForNode directly with its key.
	// For auto mode, SignForNode uses the cluster root key as the signing authority.
	// This ensures all nodes can verify using the same PSK-derived root key.

	// Marshal the public key to get bytes for the raw ed25519 key
	pubKeyBytes, err := crypto.MarshalPublicKey(nodePubKey)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal node public key: %w", err)
	}

	// Create a libp2p-compatible private key from the cluster root key for signing
	rootPrivKey, err := crypto.UnmarshalEd25519PrivateKey(p.rootKey.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to wrap cluster root key: %w", err)
	}

	// Create the certificate
	cert, err := CreateForNode(nodeID, nodePubKey, clusterPath, "cluster-root", rootPrivKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate: %w", err)
	}

	// Also store the raw public key bytes for the node
	cert.NodePublicKey = pubKeyBytes

	return cert, nil
}

// VerifyNodeCertificate verifies a node certificate against the cluster root key.
func (p *AutoProvider) VerifyNodeCertificate(cert *Certificate) (bool, error) {
	if cert == nil {
		return false, fmt.Errorf("certificate is nil")
	}

	if cert.ClusterPath != p.clusterPath {
		return false, fmt.Errorf("cluster path mismatch: expected %q, got %q", p.clusterPath, cert.ClusterPath)
	}

	if cert.IsExpired() {
		return false, fmt.Errorf("certificate is expired")
	}

	if cert.IsSelfSigned {
		return cert.VerifyWithClusterRoot(p.rootKey), nil
	}

	// For non-self-signed certs in auto mode, verify using the cluster root key
	// since certs are signed by the cluster root (PSK-derived)
	rootPubKey, err := crypto.UnmarshalEd25519PublicKey(p.rootKey.PublicKey)
	if err != nil {
		return false, fmt.Errorf("failed to wrap cluster root public key: %w", err)
	}

	return cert.Verify(rootPubKey)
}

// CanSign returns true — auto mode always has signing capability via the cluster root key.
func (p *AutoProvider) CanSign() bool {
	return true
}

// SaveNodeCertificate persists the node's certificate to disk and caches it.
func (p *AutoProvider) SaveNodeCertificate(cert *Certificate) error {
	if p.keyManager == nil {
		return fmt.Errorf("no key manager configured (data directory not set)")
	}

	// Ensure cluster directory exists
	clusterDir := p.keyManager.ClusterDir(p.clusterPath)
	if err := os.MkdirAll(clusterDir, 0700); err != nil {
		return fmt.Errorf("failed to create cluster directory: %w", err)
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

// CreateSelfSignedCert creates a self-signed certificate for the first node bootstrap.
func (p *AutoProvider) CreateSelfSignedCert(nodeID string, nodePubKey crypto.PubKey, nodePrivKey crypto.PrivKey, clusterPath string) (*Certificate, error) {
	cert, err := CreateSelfSigned(nodeID, nodePubKey, nodePrivKey, clusterPath)
	if err != nil {
		return nil, err
	}

	// Save and cache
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
