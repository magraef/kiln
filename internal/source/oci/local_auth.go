package oci

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// dockerCredHelperFunc is overridable in tests to avoid invoking system credential helpers.
var dockerCredHelperFunc = defaultDockerCredHelperGet

type dockerConfigFile struct {
	Auths       map[string]dockerAuthEntry `json:"auths"`
	CredsStore  string                     `json:"credsStore"`
	CredHelpers map[string]string          `json:"credHelpers"`
}

type dockerAuthEntry struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Auth     string `json:"auth"`
}

// ResolveLocalCredentials resolves ambient OCI registry credentials for CLI commands.
// Precedence: KILN_OCI_TOKEN -> docker config credHelpers/credsStore -> docker config auths.
func ResolveLocalCredentials(ctx context.Context, registryHost, dockerConfigPath string) (username, password, token string) {
	if tok := strings.TrimSpace(os.Getenv("KILN_OCI_TOKEN")); tok != "" {
		return "", "", tok
	}

	cfgPath := strings.TrimSpace(dockerConfigPath)
	if cfgPath == "" {
		if dc := strings.TrimSpace(os.Getenv("DOCKER_CONFIG")); dc != "" {
			cfgPath = filepath.Join(dc, "config.json")
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgPath = filepath.Join(home, ".docker", "config.json")
		}
	}
	if cfgPath == "" {
		return "", "", ""
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", "", ""
	}

	var cfg dockerConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", "", ""
	}

	host := normalizeRegistryHost(registryHost)
	if host != "" {
		if helper := lookupCredHelper(cfg, host); helper != "" {
			if u, p, ok := dockerCredHelperFunc(ctx, helper, host); ok {
				return u, p, ""
			}
		}
	}

	u, p := ParseDockerConfigAuth(raw, registryHost)
	return u, p, ""
}

// ParseDockerConfigAuth extracts username and password for targetRegistry from a
// standard Docker config.json / kubernetes.io/dockerconfigjson payload.
func ParseDockerConfigAuth(raw []byte, targetRegistry string) (username, password string) {
	var cfg dockerConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil || len(cfg.Auths) == 0 {
		return "", ""
	}

	want := normalizeRegistryHost(targetRegistry)
	// 1. Exact/normalized host match first.
	for k, entry := range cfg.Auths {
		if want != "" && normalizeRegistryHost(k) == want {
			if u, p := extractDockerAuthEntry(entry); u != "" || p != "" {
				return u, p
			}
		}
	}
	// 2. If only one auth entry exists and no host was specified, use it.
	if want == "" && len(cfg.Auths) == 1 {
		for _, entry := range cfg.Auths {
			return extractDockerAuthEntry(entry)
		}
	}
	return "", ""
}

func extractDockerAuthEntry(entry dockerAuthEntry) (string, string) {
	if entry.Username != "" || entry.Password != "" {
		return entry.Username, entry.Password
	}
	if entry.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth))
		if err == nil {
			u, p, ok := strings.Cut(string(decoded), ":")
			if ok {
				return u, p
			}
		}
	}
	return "", ""
}

func lookupCredHelper(cfg dockerConfigFile, host string) string {
	for k, helper := range cfg.CredHelpers {
		if normalizeRegistryHost(k) == host && strings.TrimSpace(helper) != "" {
			return strings.TrimSpace(helper)
		}
	}
	return strings.TrimSpace(cfg.CredsStore)
}

func normalizeRegistryHost(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "oci://")
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		s = s[:slash]
	}
	return s
}

func defaultDockerCredHelperGet(ctx context.Context, helper, serverURL string) (username, secret string, ok bool) {
	bin, err := exec.LookPath("docker-credential-" + helper)
	if err != nil {
		return "", "", false
	}
	cmd := exec.CommandContext(ctx, bin, "get")
	cmd.Stdin = strings.NewReader(serverURL)
	out, err := cmd.Output()
	if err != nil {
		return "", "", false
	}
	var resp struct {
		Username string `json:"Username"`
		Secret   string `json:"Secret"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return "", "", false
	}
	return resp.Username, resp.Secret, resp.Username != "" || resp.Secret != ""
}
