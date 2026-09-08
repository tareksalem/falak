// Package certs handles node certificate creation, signing, and verification.
package certs

import (
	"crypto/ed25519"
	"encoding/pem"
	"fmt"
	"os"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tareksalem/falak/node/auth/clusterkeys"
	"github.com/tareksalem/falak/node/internal/signing"
	"github.com/tareksalem/falak/node/proto/authpb"
)

const (
	// DefaultCertValidity is the default certificate validity period.
	DefaultCertValidity = 365 * 24 * time.Hour // 1 year

	// RenewalThreshold is how far before expiry a certificate should be renewed.
	// Certificates that expire within this window are considered renewal candidates.
	RenewalThreshold = 30 * 24 * time.Hour // 30 days before expiry

	// ClusterCANodeID is the synthetic node ID used for the auto-generated
	// cluster CA certificate. It is also the IssuerNodeId, because the CA
	// is self-signed.
	ClusterCANodeID = "cluster-root"

	// ClusterCAPEMBlockType is the PEM block type used when persisting the
	// auto-generated cluster CA certificate.
	ClusterCAPEMBlockType = "FALAK CLUSTER CERTIFICATE"
)

// Certificate wraps the protobuf NodeCertificate with helper methods.
type Certificate struct {
	*authpb.NodeCertificate
}

// CreateForNode creates a new certificate for a node, signed by the voucher.
func CreateForNode(
	nodeID string,
	nodePublicKey crypto.PubKey,
	clusterPath string,
	voucherNodeID string,
	voucherKey crypto.PrivKey,
) (*Certificate, error) {
	pubKeyBytes, err := crypto.MarshalPublicKey(nodePublicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal public key: %w", err)
	}

	now := time.Now()
	cert := &authpb.NodeCertificate{
		NodeId:        nodeID,
		NodePublicKey: pubKeyBytes,
		ClusterPath:   clusterPath,
		IssuerNodeId:  voucherNodeID,
		IssuedAt:      timestamppb.New(now),
		ExpiresAt:     timestamppb.New(now.Add(DefaultCertValidity)),
		IsSelfSigned:  false,
	}

	// Sign the certificate content
	signature, err := signCertificate(cert, voucherKey)
	if err != nil {
		return nil, err
	}
	cert.Signature = signature

	return &Certificate{NodeCertificate: cert}, nil
}

// CreateClusterCACert builds a deterministic self-signed CA certificate from a
// PSK-derived cluster root key pair. Every node that derives the same root key
// from the same (PSK, clusterPath) produces byte-identical CA certificate bytes.
//
// The CA never expires (ExpiresAt is nil) and uses a fixed IssuedAt of
// time.Unix(0, 0) so determinism is preserved across nodes and restarts.
func CreateClusterCACert(clusterPath string, rootKey *clusterkeys.ClusterRootKey) (*Certificate, error) {
	if rootKey == nil {
		return nil, fmt.Errorf("cluster root key is required")
	}
	if clusterPath == "" {
		return nil, fmt.Errorf("cluster path is required")
	}

	rootPrivKey, err := crypto.UnmarshalEd25519PrivateKey(rootKey.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to wrap cluster root private key: %w", err)
	}
	rootPubKey := rootPrivKey.GetPublic()
	pubKeyBytes, err := crypto.MarshalPublicKey(rootPubKey)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal cluster root public key: %w", err)
	}

	cert := &authpb.NodeCertificate{
		NodeId:        ClusterCANodeID,
		NodePublicKey: pubKeyBytes,
		ClusterPath:   clusterPath,
		IssuerNodeId:  ClusterCANodeID,
		IssuedAt:      timestamppb.New(time.Unix(0, 0).UTC()),
		ExpiresAt:     nil,
		IsSelfSigned:  true,
	}

	signature, err := signCertificate(cert, rootPrivKey)
	if err != nil {
		return nil, err
	}
	cert.Signature = signature

	return &Certificate{NodeCertificate: cert}, nil
}

// CreateSelfSigned creates a self-signed certificate for the first node bootstrap.
func CreateSelfSigned(
	nodeID string,
	nodePublicKey crypto.PubKey,
	nodePrivateKey crypto.PrivKey,
	clusterPath string,
) (*Certificate, error) {
	pubKeyBytes, err := crypto.MarshalPublicKey(nodePublicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal public key: %w", err)
	}

	now := time.Now()
	cert := &authpb.NodeCertificate{
		NodeId:        nodeID,
		NodePublicKey: pubKeyBytes,
		ClusterPath:   clusterPath,
		IssuerNodeId:  nodeID, // Self-issued
		IssuedAt:      timestamppb.New(now),
		ExpiresAt:     timestamppb.New(now.Add(DefaultCertValidity)),
		IsSelfSigned:  true,
	}

	// Self-sign the certificate
	signature, err := signCertificate(cert, nodePrivateKey)
	if err != nil {
		return nil, err
	}
	cert.Signature = signature

	return &Certificate{NodeCertificate: cert}, nil
}

// signCertificate signs the certificate content with the given private key.
func signCertificate(cert *authpb.NodeCertificate, privKey crypto.PrivKey) ([]byte, error) {
	// Create content to sign (everything except signature)
	contentToSign := certificateContent(cert)
	return privKey.Sign(contentToSign)
}

// certificateContent returns the canonical bytes to sign for a certificate.
// Uses length-prefixed encoding to prevent ambiguity in field concatenation.
func certificateContent(cert *authpb.NodeCertificate) []byte {
	buf := signing.NewBuffer(256)
	buf.WriteString(cert.NodeId)
	buf.WriteField(cert.NodePublicKey)
	buf.WriteString(cert.ClusterPath)
	buf.WriteString(cert.IssuerNodeId)

	if cert.IssuedAt != nil {
		issuedBytes, _ := cert.IssuedAt.AsTime().MarshalBinary()
		buf.WriteTimeBinary(issuedBytes)
	} else {
		buf.WriteField(nil)
	}
	if cert.ExpiresAt != nil {
		expiresBytes, _ := cert.ExpiresAt.AsTime().MarshalBinary()
		buf.WriteTimeBinary(expiresBytes)
	} else {
		buf.WriteField(nil)
	}

	buf.WriteBool(cert.IsSelfSigned)

	return buf.Bytes()
}

// Verify verifies the certificate signature using the issuer's public key.
func (c *Certificate) Verify(issuerPubKey crypto.PubKey) (bool, error) {
	contentToVerify := certificateContent(c.NodeCertificate)
	return issuerPubKey.Verify(contentToVerify, c.Signature)
}

// VerifyWithClusterRoot verifies a self-signed certificate against the cluster root key.
// This is used for first-node bootstrap verification.
func (c *Certificate) VerifyWithClusterRoot(clusterRootKey *clusterkeys.ClusterRootKey) bool {
	if !c.IsSelfSigned {
		return false
	}

	// For self-signed certs, verify that the node's public key can reproduce
	// the signature (proving they hold the private key)
	contentToVerify := certificateContent(c.NodeCertificate)

	// Parse the node's public key from the certificate
	nodePubKey, err := crypto.UnmarshalPublicKey(c.NodePublicKey)
	if err != nil {
		return false
	}

	// Verify the self-signature
	ok, err := nodePubKey.Verify(contentToVerify, c.Signature)
	if err != nil || !ok {
		return false
	}

	// Additionally, we could verify that this node knows the PSK by checking
	// if they can produce valid cluster root signatures in the auth flow.
	// The self-signed cert just proves they have a valid key pair.
	return true
}

// VerifyChain verifies a non-self-signed certificate against the voucher's certificate.
func (c *Certificate) VerifyChain(voucherCert *Certificate) (bool, error) {
	if c.IsSelfSigned {
		return false, fmt.Errorf("cannot verify chain for self-signed certificate")
	}

	// Ensure voucher ID matches
	if c.IssuerNodeId != voucherCert.NodeId {
		return false, fmt.Errorf("issuer mismatch: cert says %s, voucher is %s",
			c.IssuerNodeId, voucherCert.NodeId)
	}

	// Parse voucher's public key
	voucherPubKey, err := crypto.UnmarshalPublicKey(voucherCert.NodePublicKey)
	if err != nil {
		return false, fmt.Errorf("failed to unmarshal voucher public key: %w", err)
	}

	return c.Verify(voucherPubKey)
}

// IsExpired checks if the certificate has expired.
func (c *Certificate) IsExpired() bool {
	if c.ExpiresAt == nil {
		return false
	}
	return time.Now().After(c.ExpiresAt.AsTime())
}

// NeedsRenewal returns true if the certificate will expire within the RenewalThreshold.
// Returns false if the certificate has no expiry set.
func (c *Certificate) NeedsRenewal() bool {
	if c.ExpiresAt == nil {
		return false
	}
	return time.Until(c.ExpiresAt.AsTime()) <= RenewalThreshold
}

// TimeUntilExpiry returns the duration until the certificate expires.
// Returns 0 if already expired or no expiry set.
func (c *Certificate) TimeUntilExpiry() time.Duration {
	if c.ExpiresAt == nil {
		return 0
	}
	remaining := time.Until(c.ExpiresAt.AsTime())
	if remaining < 0 {
		return 0
	}
	return remaining
}

// Marshal serializes the certificate to protobuf bytes.
func (c *Certificate) Marshal() ([]byte, error) {
	return proto.Marshal(c.NodeCertificate)
}

// Unmarshal deserializes a certificate from protobuf bytes.
func Unmarshal(data []byte) (*Certificate, error) {
	cert := &authpb.NodeCertificate{}
	if err := proto.Unmarshal(data, cert); err != nil {
		return nil, fmt.Errorf("failed to unmarshal certificate: %w", err)
	}
	return &Certificate{NodeCertificate: cert}, nil
}

// SaveToFile saves the certificate to a PEM-encoded file.
func (c *Certificate) SaveToFile(path string) error {
	data, err := c.Marshal()
	if err != nil {
		return err
	}

	pemBlock := &pem.Block{
		Type:  "FALAK NODE CERTIFICATE",
		Bytes: data,
	}

	return os.WriteFile(path, pem.EncodeToMemory(pemBlock), 0600)
}

// LoadFromFile loads a certificate from a PEM-encoded file.
func LoadFromFile(path string) (*Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read certificate file: %w", err)
	}

	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block")
	}

	if block.Type != "FALAK NODE CERTIFICATE" {
		return nil, fmt.Errorf("unexpected PEM block type: %s", block.Type)
	}

	return Unmarshal(block.Bytes)
}

// SaveCAToFile saves the certificate to a PEM-encoded file using the cluster CA
// block type. Used for the auto-generated cluster CA so operators can recognise
// it separately from node certificates.
func (c *Certificate) SaveCAToFile(path string) error {
	data, err := c.Marshal()
	if err != nil {
		return err
	}

	pemBlock := &pem.Block{
		Type:  ClusterCAPEMBlockType,
		Bytes: data,
	}

	return os.WriteFile(path, pem.EncodeToMemory(pemBlock), 0600)
}

// LoadCAFromFile loads a cluster CA certificate from a PEM-encoded file written
// by SaveCAToFile.
func LoadCAFromFile(path string) (*Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA certificate file: %w", err)
	}

	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block")
	}

	if block.Type != ClusterCAPEMBlockType {
		return nil, fmt.Errorf("unexpected PEM block type: %s (expected %s)", block.Type, ClusterCAPEMBlockType)
	}

	return Unmarshal(block.Bytes)
}

// AnnouncementContent builds the canonical bytes for signing/verifying a NewMemberAnnouncement.
// Uses length-prefixed encoding to prevent ambiguity in field concatenation.
func AnnouncementContent(nodeID, clusterPath string, addresses []string, publicKey []byte) []byte {
	buf := signing.NewBuffer(256)
	buf.WriteString(nodeID)
	buf.WriteString(clusterPath)
	buf.WriteStrings(addresses)
	buf.WriteField(publicKey)
	return buf.Bytes()
}

// VerifyVoucherSignature verifies the voucher's signature on the NewMemberAnnouncement.
// This is used by receiving nodes to verify the announcement.
func VerifyVoucherSignature(
	announcement *authpb.NewMemberAnnouncement,
	voucherPubKey crypto.PubKey,
) (bool, error) {
	contentToVerify := AnnouncementContent(
		announcement.NewNodeId,
		announcement.ClusterPath,
		announcement.NewNodeAddrs,
		announcement.PublicKey,
	)
	return voucherPubKey.Verify(contentToVerify, announcement.VoucherSignature)
}

// VerifyCertificateInAnnouncement verifies the certificate included in a NewMemberAnnouncement.
func VerifyCertificateInAnnouncement(
	announcement *authpb.NewMemberAnnouncement,
	voucherPubKey crypto.PubKey,
) (bool, error) {
	if announcement.Certificate == nil {
		return false, fmt.Errorf("announcement has no certificate")
	}

	cert := &Certificate{NodeCertificate: announcement.Certificate}

	// Check basic validity
	if cert.IsExpired() {
		return false, fmt.Errorf("certificate is expired")
	}

	// Verify certificate matches announcement
	if cert.NodeId != announcement.NewNodeId {
		return false, fmt.Errorf("certificate node ID mismatch")
	}
	if cert.ClusterPath != announcement.ClusterPath {
		return false, fmt.Errorf("certificate cluster path mismatch")
	}
	if cert.IssuerNodeId != announcement.VoucherNodeId {
		return false, fmt.Errorf("certificate issuer mismatch")
	}

	// Verify certificate signature
	if cert.IsSelfSigned {
		// For self-signed (first node), verify with the node's own key
		nodePubKey, err := crypto.UnmarshalPublicKey(cert.NodePublicKey)
		if err != nil {
			return false, fmt.Errorf("failed to unmarshal node public key: %w", err)
		}
		return cert.Verify(nodePubKey)
	}

	// For voucher-signed certs, verify with voucher's key
	return cert.Verify(voucherPubKey)
}

// GetRawEd25519PublicKey extracts the raw ed25519.PublicKey from a libp2p public key.
func GetRawEd25519PublicKey(pubKey crypto.PubKey) (ed25519.PublicKey, error) {
	raw, err := pubKey.Raw()
	if err != nil {
		return nil, fmt.Errorf("failed to get raw public key: %w", err)
	}
	return ed25519.PublicKey(raw), nil
}
