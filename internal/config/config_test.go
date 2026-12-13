package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/config"
)

func TestConfigLoadAndPrecedence(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.yaml")
	content := `sops:
  ageKeyFile: ~/custom-keys/age.txt
git:
  useLocalAuth: false
  sshKeyFile: ~/.ssh/work_ed25519
  knownHostsFile: ~/.ssh/work_known_hosts
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvConfigPath, cfgPath)
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	t.Setenv("KILN_GIT_USE_LOCAL_AUTH", "")
	t.Setenv("KILN_GIT_SSH_KEY_FILE", "")
	t.Setenv("KILN_GIT_KNOWN_HOSTS_FILE", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.UseLocalGitAuth() {
		t.Errorf("expected UseLocalGitAuth=false from config.yaml")
	}
	if !strings.HasSuffix(cfg.ResolveGitSSHKeyFile(), filepath.Join(".ssh", "work_ed25519")) {
		t.Errorf("unexpected sshKeyFile: %q", cfg.ResolveGitSSHKeyFile())
	}
	if !strings.HasSuffix(cfg.ResolveGitKnownHostsFile(), filepath.Join(".ssh", "work_known_hosts")) {
		t.Errorf("unexpected knownHostsFile: %q", cfg.ResolveGitKnownHostsFile())
	}
	if !strings.HasSuffix(cfg.ResolveSOPSAgeKeyFile(""), filepath.Join("custom-keys", "age.txt")) {
		t.Errorf("unexpected ageKeyFile: %q", cfg.ResolveSOPSAgeKeyFile(""))
	}

	// Env vars override config.yaml.
	t.Setenv("KILN_GIT_USE_LOCAL_AUTH", "true")
	t.Setenv("SOPS_AGE_KEY_FILE", "/env/age.txt")
	if !cfg.UseLocalGitAuth() {
		t.Errorf("expected KILN_GIT_USE_LOCAL_AUTH=true to override config.yaml")
	}
	if got := cfg.ResolveSOPSAgeKeyFile(""); got != "/env/age.txt" {
		t.Errorf("expected SOPS_AGE_KEY_FILE override, got %q", got)
	}
	// Explicit CLI flag overrides env var.
	if got := cfg.ResolveSOPSAgeKeyFile("/flag/age.txt"); got != "/flag/age.txt" {
		t.Errorf("expected flag override, got %q", got)
	}
}

func TestConfigMissingFileReturnsDefaults(t *testing.T) {
	t.Setenv(config.EnvConfigPath, filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	t.Setenv("KILN_GIT_USE_LOCAL_AUTH", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("expected missing config to return nil error, got: %v", err)
	}
	if !cfg.UseLocalGitAuth() {
		t.Errorf("expected default UseLocalGitAuth=true")
	}
}
