// Package config loads optional local CLI configuration from ~/.kiln/config.yaml.
// Raw secrets (tokens, private keys) are intentionally never stored here; only
// file paths and non-secret CLI defaults are configured.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

// EnvConfigPath overrides the default ~/.kiln/config.yaml location.
const EnvConfigPath = "KILN_CONFIG"

// Config represents the optional local Kiln CLI configuration (~/.kiln/config.yaml).
type Config struct {
	SOPS SOPSConfig `json:"sops,omitempty"`
	Git  GitConfig  `json:"git,omitempty"`
	OCI  OCIConfig  `json:"oci,omitempty"`
	WASM WASMConfig `json:"wasm,omitempty"`
}

// OCIConfig configures local OCI registry credential lookup for CLI commands.
type OCIConfig struct {
	DockerConfig string `json:"dockerConfig,omitempty"`
}

// WASMConfig configures default local CLI WASM execution settings.
type WASMConfig struct {
	Enabled           *bool    `json:"enabled,omitempty"`
	AllowedRegistries []string `json:"allowedRegistries,omitempty"`
	RequireDigest     *bool    `json:"requireDigest,omitempty"`
	SecretPolicy      string   `json:"secretPolicy,omitempty"`
}

// SOPSConfig configures local SOPS age key resolution for CLI commands.
type SOPSConfig struct {
	AgeKeyFile string `json:"ageKeyFile,omitempty"`
}

// GitConfig configures local Git authentication defaults for CLI import/update commands.
type GitConfig struct {
	// UseLocalAuth enables ambient ssh-agent / ~/.ssh / git credential fill resolution.
	// Defaults to true when omitted.
	UseLocalAuth   *bool  `json:"useLocalAuth,omitempty"`
	SSHKeyFile     string `json:"sshKeyFile,omitempty"`
	KnownHostsFile string `json:"knownHostsFile,omitempty"`
}

// DefaultPath returns the default config file path (~/.kiln/config.yaml),
// or $KILN_CONFIG when set.
func DefaultPath() (string, error) {
	if custom := strings.TrimSpace(os.Getenv(EnvConfigPath)); custom != "" {
		return ExpandHome(custom)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("config: determining home directory: %w", err)
	}
	return filepath.Join(home, ".kiln", "config.yaml"), nil
}

// Load reads ~/.kiln/config.yaml (or $KILN_CONFIG). If the file does not exist,
// Load returns an empty Config and nil error.
func Load() (*Config, error) {
	path, err := DefaultPath()
	if err != nil {
		return &Config{}, nil
	}
	return LoadFile(path)
}

// LoadFile reads a Kiln config YAML file from path. Missing files return an empty Config.
func LoadFile(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Config{}, nil
		}
		return nil, fmt.Errorf("config: reading %q: %w", path, err)
	}
	var cfg Config
	if len(strings.TrimSpace(string(raw))) == 0 {
		return &cfg, nil
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("config: parsing %q: %w", path, err)
	}
	return &cfg, nil
}

// UseLocalGitAuth reports whether local ambient Git auth is enabled.
// Precedence: KILN_GIT_USE_LOCAL_AUTH env var -> config.git.useLocalAuth -> true.
func (c *Config) UseLocalGitAuth() bool {
	if raw := strings.TrimSpace(os.Getenv("KILN_GIT_USE_LOCAL_AUTH")); raw != "" {
		if parsed, err := strconv.ParseBool(raw); err == nil {
			return parsed
		}
	}
	if c != nil && c.Git.UseLocalAuth != nil {
		return *c.Git.UseLocalAuth
	}
	return true
}

// ResolveGitSSHKeyFile returns the configured SSH key file path, if any.
// Precedence: KILN_GIT_SSH_KEY_FILE -> config.git.sshKeyFile.
func (c *Config) ResolveGitSSHKeyFile() string {
	if env := strings.TrimSpace(os.Getenv("KILN_GIT_SSH_KEY_FILE")); env != "" {
		if expanded, err := ExpandHome(env); err == nil {
			return expanded
		}
		return env
	}
	if c != nil && strings.TrimSpace(c.Git.SSHKeyFile) != "" {
		if expanded, err := ExpandHome(c.Git.SSHKeyFile); err == nil {
			return expanded
		}
		return c.Git.SSHKeyFile
	}
	return ""
}

// ResolveGitKnownHostsFile returns the configured known_hosts file path, if any.
// Precedence: KILN_GIT_KNOWN_HOSTS_FILE -> config.git.knownHostsFile.
func (c *Config) ResolveGitKnownHostsFile() string {
	if env := strings.TrimSpace(os.Getenv("KILN_GIT_KNOWN_HOSTS_FILE")); env != "" {
		if expanded, err := ExpandHome(env); err == nil {
			return expanded
		}
		return env
	}
	if c != nil && strings.TrimSpace(c.Git.KnownHostsFile) != "" {
		if expanded, err := ExpandHome(c.Git.KnownHostsFile); err == nil {
			return expanded
		}
		return c.Git.KnownHostsFile
	}
	return ""
}

// ResolveSOPSAgeKeyFile returns the effective SOPS age key file path.
// Precedence: explicit flag -> SOPS_AGE_KEY_FILE -> config.sops.ageKeyFile ->
// $XDG_CONFIG_HOME/sops/age/keys.txt -> ~/.config/sops/age/keys.txt.
func (c *Config) ResolveSOPSAgeKeyFile(flagValue string) string {
	if v := strings.TrimSpace(flagValue); v != "" {
		if expanded, err := ExpandHome(v); err == nil {
			return expanded
		}
		return v
	}
	if v := strings.TrimSpace(os.Getenv("SOPS_AGE_KEY_FILE")); v != "" {
		if expanded, err := ExpandHome(v); err == nil {
			return expanded
		}
		return v
	}
	if c != nil && strings.TrimSpace(c.SOPS.AgeKeyFile) != "" {
		if expanded, err := ExpandHome(c.SOPS.AgeKeyFile); err == nil {
			return expanded
		}
		return c.SOPS.AgeKeyFile
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "sops", "age", "keys.txt")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "sops", "age", "keys.txt")
	}
	return ""
}

// ResolveDockerConfigPath returns the Docker config.json path for local OCI auth.
// Precedence: KILN_DOCKER_CONFIG -> config.oci.dockerConfig -> $DOCKER_CONFIG/config.json -> ~/.docker/config.json.
func (c *Config) ResolveDockerConfigPath() string {
	if env := strings.TrimSpace(os.Getenv("KILN_DOCKER_CONFIG")); env != "" {
		if expanded, err := ExpandHome(env); err == nil {
			return expanded
		}
		return env
	}
	if c != nil && strings.TrimSpace(c.OCI.DockerConfig) != "" {
		if expanded, err := ExpandHome(c.OCI.DockerConfig); err == nil {
			return expanded
		}
		return c.OCI.DockerConfig
	}
	if dc := strings.TrimSpace(os.Getenv("DOCKER_CONFIG")); dc != "" {
		return filepath.Join(dc, "config.json")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".docker", "config.json")
	}
	return ""
}

// ExpandHome expands a leading "~/" to the current user's home directory.
func ExpandHome(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", fmt.Errorf("expanding home directory for %q: %w", path, err)
		}
		return filepath.Join(home, trimmed[2:]), nil
	}
	return trimmed, nil
}
