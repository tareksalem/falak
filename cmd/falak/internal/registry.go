package internal

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// daemonsDirName is the directory under the falak data-home that holds one
// registry file per locally-running daemon. It lives alongside the
// per-node data directories (which are siblings under the same root).
const daemonsDirName = "daemons"

// DaemonEntry is the registry record a running daemon publishes so the CLI
// can target it by node name instead of a hand-tracked host:port. One file
// per daemon lives at <data-home>/daemons/<name>.json.
type DaemonEntry struct {
	// Name is the node name (--name), also the registry file's basename.
	Name string `json:"name"`
	// Endpoint is the dialable API address (host:port) for this daemon,
	// already resolved past any auto port-shift and rewritten to a
	// loopback host when the daemon bound a wildcard address.
	Endpoint string `json:"endpoint"`
	// PID is the daemon process ID, mirroring the per-node pidfile.
	PID int `json:"pid"`
	// DataDir is the daemon's data directory, recorded for diagnostics.
	DataDir string `json:"data_dir,omitempty"`
	// Secure is true when the daemon serves the API over TLS with bearer-token
	// authz. The co-located CLI uses CACertPath + TokenPath below to connect.
	Secure bool `json:"secure,omitempty"`
	// CACertPath is the cluster TLS CA cert the CLI must trust (set when Secure).
	CACertPath string `json:"ca_cert_path,omitempty"`
	// TokenPath is the bootstrap-admin token file the CLI reads to authenticate
	// (set when Secure). Readable only by the daemon's user (0600), which the
	// co-located CLI shares.
	TokenPath string `json:"token_path,omitempty"`
}

// DaemonsDir returns the directory that holds the local daemon registry,
// creating nothing. It mirrors the data-home layout the daemon uses for
// per-node directories so the registry sits next to them.
func DaemonsDir() (string, error) {
	root, err := dataHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, daemonsDirName), nil
}

// dataHome returns the OS-appropriate falak data-home root (the parent of
// both the per-node data dirs and the daemons registry). It mirrors the
// layout in node.defaultDataDir without importing the node package.
func dataHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	// Linux/other: ~/.local/share/falak. The CLI runs on the same host as
	// the daemons it targets, so this is the only relevant layout for the
	// name-targeting use case; macOS/Windows operators use --endpoint.
	return filepath.Join(home, ".local", "share", "falak"), nil
}

// RegisterDaemon writes (or overwrites) the registry file for a daemon.
// A failure is returned to the caller, which should treat it as
// best-effort (a daemon that can't register still serves --endpoint).
func RegisterDaemon(e DaemonEntry) error {
	if e.Name == "" {
		return fmt.Errorf("register daemon: empty node name")
	}
	dir, err := DaemonsDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create daemons dir: %w", err)
	}
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal daemon entry: %w", err)
	}
	path := daemonEntryPath(dir, e.Name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("write daemon entry %s: %w", path, err)
	}
	return nil
}

// UnregisterDaemon removes a daemon's registry file. A missing file is not
// an error so callers can defer it unconditionally.
func UnregisterDaemon(name string) error {
	dir, err := DaemonsDir()
	if err != nil {
		return err
	}
	if err := os.Remove(daemonEntryPath(dir, name)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove daemon entry: %w", err)
	}
	return nil
}

// LookupDaemon resolves a node name to its registry entry. The error is
// actionable: it names the directory searched and points at --endpoint as
// the fallback for daemons that didn't register (custom data-home, remote).
func LookupDaemon(name string) (*DaemonEntry, error) {
	dir, err := DaemonsDir()
	if err != nil {
		return nil, err
	}
	path := daemonEntryPath(dir, name)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("no local daemon named %q (looked in %s) — is it running? Use --endpoint host:port for remote daemons", name, dir)
	}
	if err != nil {
		return nil, fmt.Errorf("read daemon entry %s: %w", path, err)
	}
	var e DaemonEntry
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("parse daemon entry %s: %w", path, err)
	}
	if e.Endpoint == "" {
		return nil, fmt.Errorf("daemon %q registered without an endpoint (API disabled?)", name)
	}
	return &e, nil
}

// ListDaemons returns every registered local daemon, sorted by name. A
// missing registry directory yields an empty slice, not an error.
func ListDaemons() ([]DaemonEntry, error) {
	dir, err := DaemonsDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read daemons dir %s: %w", dir, err)
	}
	var out []DaemonEntry
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, de.Name()))
		if err != nil {
			continue // skip unreadable entries rather than failing the list
		}
		var e DaemonEntry
		if err := json.Unmarshal(data, &e); err != nil {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DialableEndpoint rewrites a server's bound listen address into one a
// client on the same host can dial. A wildcard or empty host (":9091",
// "0.0.0.0:9091", "[::]:9091") becomes loopback; an explicit host is left
// untouched. Inputs that aren't host:port are returned verbatim.
func DialableEndpoint(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// daemonEntryPath returns the registry file path for a node name. The name
// is base-sanitized so a stray separator can't escape the registry dir.
func daemonEntryPath(dir, name string) string {
	return filepath.Join(dir, filepath.Base(name)+".json")
}
