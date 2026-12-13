package oci

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveLocalCredentials_EnvAuthsAndCredHelper(t *testing.T) {
	// 1. KILN_OCI_TOKEN takes highest precedence.
	t.Setenv("KILN_OCI_TOKEN", "oci-bearer-token")
	u, p, tok := ResolveLocalCredentials(context.Background(), "ghcr.io", "")
	if u != "" || p != "" || tok != "oci-bearer-token" {
		t.Fatalf("expected KILN_OCI_TOKEN, got u=%q p=%q tok=%q", u, p, tok)
	}
	t.Setenv("KILN_OCI_TOKEN", "")

	// 2. Docker config.json auths (base64 auth field).
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	b64 := base64.StdEncoding.EncodeToString([]byte("alice:secret-pass"))
	rawCfg := `{"auths":{"https://ghcr.io":{"auth":"` + b64 + `"},"zot.homelab.lan":{"username":"bob","password":"zot-pass"}}}`
	if err := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	u, p, tok = ResolveLocalCredentials(context.Background(), "ghcr.io", cfgPath)
	if u != "alice" || p != "secret-pass" || tok != "" {
		t.Fatalf("expected alice/secret-pass for ghcr.io, got u=%q p=%q tok=%q", u, p, tok)
	}
	u, p, tok = ResolveLocalCredentials(context.Background(), "zot.homelab.lan", cfgPath)
	if u != "bob" || p != "zot-pass" || tok != "" {
		t.Fatalf("expected bob/zot-pass for zot.homelab.lan, got u=%q p=%q tok=%q", u, p, tok)
	}

	// 3. credHelpers takes precedence over auths for matching host.
	origHelper := dockerCredHelperFunc
	t.Cleanup(func() { dockerCredHelperFunc = origHelper })
	dockerCredHelperFunc = func(_ context.Context, helper, server string) (string, string, bool) {
		if helper == "osxkeychain" && server == "ghcr.io" {
			return "keychain-user", "keychain-pass", true
		}
		return "", "", false
	}
	helperCfg := `{"credHelpers":{"ghcr.io":"osxkeychain"},"auths":{"ghcr.io":{"auth":"` + b64 + `"}}}`
	if err := os.WriteFile(cfgPath, []byte(helperCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	u, p, tok = ResolveLocalCredentials(context.Background(), "ghcr.io", cfgPath)
	if u != "keychain-user" || p != "keychain-pass" || tok != "" {
		t.Fatalf("expected credHelper creds, got u=%q p=%q tok=%q", u, p, tok)
	}
}
