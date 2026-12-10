package certs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// RevocationEntry records a single certificate revocation.
type RevocationEntry struct {
	// CertFingerprint is the SHA-256 hash of the certificate's protobuf bytes.
	CertFingerprint string `json:"cert_fingerprint"`

	// NodeID is the node whose certificate was revoked.
	NodeID string `json:"node_id"`

	// ClusterPath is the cluster this revocation applies to.
	ClusterPath string `json:"cluster_path"`

	// RevokedAt is when the revocation was issued.
	RevokedAt time.Time `json:"revoked_at"`

	// Reason describes why the certificate was revoked.
	Reason string `json:"reason"`

	// RevokedBy is the node ID that initiated the revocation.
	RevokedBy string `json:"revoked_by"`
}

// RevocationList manages revoked certificates for a cluster.
// Thread-safe. Persists to disk as JSON. Supports sync (union merge).
type RevocationList struct {
	mu      sync.RWMutex
	entries map[string]*RevocationEntry // fingerprint → entry
	dataDir string                       // directory for persistence
	cluster string                       // cluster path (for file naming)
}

// NewRevocationList creates a new revocation list.
// If dataDir is non-empty, loads existing revocations from disk.
func NewRevocationList(clusterPath, dataDir string) (*RevocationList, error) {
	rl := &RevocationList{
		entries: make(map[string]*RevocationEntry),
		dataDir: dataDir,
		cluster: clusterPath,
	}

	// Load existing revocations from disk
	if dataDir != "" {
		if err := rl.load(); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to load revocation list: %w", err)
		}
	}

	return rl, nil
}

// Revoke adds a revocation entry. Idempotent — revoking an already-revoked cert is a no-op.
func (rl *RevocationList) Revoke(entry RevocationEntry) error {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	// Don't overwrite existing revocations (first revocation wins)
	if _, exists := rl.entries[entry.CertFingerprint]; exists {
		return nil
	}

	rl.entries[entry.CertFingerprint] = &entry

	// Persist to disk
	if rl.dataDir != "" {
		return rl.saveLocked()
	}
	return nil
}

// IsRevoked returns true if a certificate with the given fingerprint has been revoked.
func (rl *RevocationList) IsRevoked(certFingerprint string) bool {
	rl.mu.RLock()
	defer rl.mu.RUnlock()
	_, revoked := rl.entries[certFingerprint]
	return revoked
}

// IsNodeRevoked returns true if any certificate for the given node has been revoked.
func (rl *RevocationList) IsNodeRevoked(nodeID string) bool {
	rl.mu.RLock()
	defer rl.mu.RUnlock()
	for _, entry := range rl.entries {
		if entry.NodeID == nodeID {
			return true
		}
	}
	return false
}

// List returns all revocation entries for this cluster.
func (rl *RevocationList) List() []RevocationEntry {
	rl.mu.RLock()
	defer rl.mu.RUnlock()

	result := make([]RevocationEntry, 0, len(rl.entries))
	for _, entry := range rl.entries {
		result = append(result, *entry)
	}
	return result
}

// Sync merges remote revocation entries using union semantics.
// New entries are added; existing entries are not overwritten (first-wins).
// Returns the number of new entries added.
func (rl *RevocationList) Sync(entries []RevocationEntry) (int, error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	added := 0
	for i := range entries {
		entry := entries[i]
		if _, exists := rl.entries[entry.CertFingerprint]; !exists {
			rl.entries[entry.CertFingerprint] = &entry
			added++
		}
	}

	if added > 0 && rl.dataDir != "" {
		if err := rl.saveLocked(); err != nil {
			return added, fmt.Errorf("failed to persist after sync: %w", err)
		}
	}

	return added, nil
}

// Len returns the number of revoked certificates.
func (rl *RevocationList) Len() int {
	rl.mu.RLock()
	defer rl.mu.RUnlock()
	return len(rl.entries)
}

// CertFingerprint computes the SHA-256 fingerprint of a certificate's protobuf bytes.
func CertFingerprint(cert *Certificate) (string, error) {
	data, err := cert.Marshal()
	if err != nil {
		return "", fmt.Errorf("failed to marshal certificate: %w", err)
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

// filePath returns the path to the revocations JSON file.
func (rl *RevocationList) filePath() string {
	clusterDir := filepath.Join(rl.dataDir, "clusters", clusterDirName(rl.cluster))
	return filepath.Join(clusterDir, "revocations.json")
}

// clusterDirName converts a cluster path to a flat directory name.
// e.g., "us-east/dc1/prod" becomes "us-east-dc1-prod"
// Matches the convention in nodekeys package.
func clusterDirName(clusterPath string) string {
	return strings.ReplaceAll(clusterPath, "/", "-")
}

// revocationFileData is the JSON structure persisted to disk.
type revocationFileData struct {
	Entries []RevocationEntry `json:"entries"`
}

// saveLocked persists the revocation list to disk. Caller must hold rl.mu.
func (rl *RevocationList) saveLocked() error {
	path := rl.filePath()

	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create revocations directory: %w", err)
	}

	entries := make([]RevocationEntry, 0, len(rl.entries))
	for _, entry := range rl.entries {
		entries = append(entries, *entry)
	}

	data, err := json.MarshalIndent(revocationFileData{Entries: entries}, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal revocations: %w", err)
	}

	return os.WriteFile(path, data, 0600)
}

// load reads revocations from disk. Caller does NOT need to hold rl.mu
// (only called during construction).
func (rl *RevocationList) load() error {
	path := rl.filePath()

	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var fileData revocationFileData
	if err := json.Unmarshal(data, &fileData); err != nil {
		return fmt.Errorf("failed to parse revocations: %w", err)
	}

	for i := range fileData.Entries {
		entry := fileData.Entries[i]
		rl.entries[entry.CertFingerprint] = &entry
	}

	return nil
}
