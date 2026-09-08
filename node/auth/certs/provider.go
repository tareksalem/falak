// Package certs handles node certificate creation, signing, and verification.
//
// provider.go defines the Provider interface — the single abstraction that the
// authentication code uses for all certificate operations. Two implementations exist:
//
//   - AutoProvider: Derives CA from PSK, auto-generates node keys, auto-signs certs.
//   - ExternalProvider: Uses user-provided CA cert/key and optional pre-signed node certs.
//
// The auth code (handler, pubsub, authenticator) never checks which mode is active.
// The mode decision happens once at startup when creating the provider.
package certs

import (
	"fmt"

	"github.com/libp2p/go-libp2p/core/crypto"
)

// Provider abstracts certificate operations for a single cluster.
// Both auto (PSK-derived) and external (user-provided CA) modes implement this interface.
// The authentication code calls Provider methods exclusively — no mode checks anywhere.
type Provider interface {
	// CACertificate returns the CA/root certificate used for verification.
	// For auto mode, this is derived from the PSK.
	// For external mode, this is the user-provided CA cert.
	CACertificate() (*Certificate, error)

	// NodeCertificate returns this node's certificate for the cluster.
	// Returns an error if no certificate has been created or loaded yet.
	NodeCertificate() (*Certificate, error)

	// SignForNode creates and signs a certificate for a new node joining the cluster.
	// This is called by the voucher node during the Step 2 broadcast.
	// Returns ErrCannotSign if this provider cannot sign (e.g., external mode without CA key).
	SignForNode(nodeID string, nodePubKey crypto.PubKey, clusterPath string) (*Certificate, error)

	// VerifyNodeCertificate verifies a node certificate against the CA.
	// Checks signature validity, expiry, and cluster path match.
	VerifyNodeCertificate(cert *Certificate) (bool, error)

	// CanSign returns true if this provider can sign new node certificates.
	// Auto mode always returns true. External mode returns true only if CA key was provided.
	CanSign() bool

	// SaveNodeCertificate persists the node's certificate to disk.
	SaveNodeCertificate(cert *Certificate) error

	// CreateSelfSignedCert creates a self-signed certificate for the first node bootstrap.
	// The certificate is signed with the node's own private key.
	CreateSelfSignedCert(nodeID string, nodePubKey crypto.PubKey, nodePrivKey crypto.PrivKey, clusterPath string) (*Certificate, error)
}

// ErrCannotSign is returned when a provider does not have signing capability.
// This happens in external mode when only the CA cert (not key) was provided.
var ErrCannotSign = fmt.Errorf("provider cannot sign certificates (no CA key available)")

// ClusterCertConfig holds per-cluster certificate configuration.
// When nil or all fields empty, auto mode is used.
// When CACertPath is set, external mode is used.
type ClusterCertConfig struct {
	// CACertPath is the path to the CA certificate file (PEM-encoded).
	// Required for external mode. When empty, auto mode is used.
	CACertPath string

	// CAKeyPath is the path to the CA private key file (PEM-encoded).
	// Optional for external mode. When set, the voucher can sign new node certs.
	// When empty, all joining nodes must bring pre-signed certificates.
	CAKeyPath string

	// NodeCertPath is the path to a pre-signed node certificate (PEM-encoded).
	// Optional. When set, this cert is loaded instead of auto-generating one.
	NodeCertPath string

	// NodeKeyPath is the path to the node's private key (PEM-encoded).
	// Optional. When set, this key is used instead of auto-generating one.
	NodeKeyPath string
}

// IsExternal returns true if this config specifies external CA mode.
func (c *ClusterCertConfig) IsExternal() bool {
	return c != nil && c.CACertPath != ""
}
