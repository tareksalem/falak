// Package internal provides shared utilities for the falak CLI:
// client configuration, gRPC client factory, and output formatting.
package internal

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

const (
	// ConfigDir is the default config directory.
	ConfigDir = ".falak"
	// ConfigFile is the default config file name.
	ConfigFile = "config"
)

// CLIConfig is the kubeconfig-style configuration file.
type CLIConfig struct {
	CurrentContext string                `yaml:"current-context"`
	Contexts       map[string]CLIContext `yaml:"contexts"`
}

// CLIContext is a named connection context.
type CLIContext struct {
	Endpoint    string `yaml:"endpoint"`
	Cluster     string `yaml:"cluster,omitempty"`
	CACert      string `yaml:"ca-cert,omitempty"`
	Token       string `yaml:"token,omitempty"`
	Insecure    bool   `yaml:"insecure,omitempty"`
}

// ConfigPath returns the default config file path.
func ConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ConfigDir, ConfigFile)
}

// LoadConfig reads the CLI config from disk. Returns a default config
// if the file doesn't exist.
func LoadConfig() (*CLIConfig, error) {
	path := ConfigPath()

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &CLIConfig{Contexts: make(map[string]CLIContext)}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	// Check permissions (must be 0600).
	info, err := os.Stat(path)
	if err == nil && info.Mode().Perm() != 0600 {
		return nil, fmt.Errorf("config file %s has insecure permissions %o (must be 0600)",
			path, info.Mode().Perm())
	}

	var cfg CLIConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Contexts == nil {
		cfg.Contexts = make(map[string]CLIContext)
	}
	return &cfg, nil
}

// SaveConfig writes the CLI config to disk with 0600 permissions.
func SaveConfig(cfg *CLIConfig) error {
	path := ConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	return os.WriteFile(path, data, 0600)
}

// ResolveContext returns the active context, overridden by the flag if set.
func ResolveContext(flagValue string) (*CLIContext, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}

	name := flagValue
	if name == "" {
		name = cfg.CurrentContext
	}
	if name == "" {
		return nil, fmt.Errorf("no context configured. Run: falak config set-context <name> --endpoint <host:port>")
	}

	ctx, ok := cfg.Contexts[name]
	if !ok {
		return nil, fmt.Errorf("context %q not found in config", name)
	}
	return &ctx, nil
}
