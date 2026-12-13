package git

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	gossh "golang.org/x/crypto/ssh"
)

func TestBuildAuth_LocalAuthDisabledByDefault(t *testing.T) {
	t.Setenv("KILN_GIT_TOKEN", "should-not-be-used")

	auth, err := buildAuth(context.Background(), FetchOptions{
		URL: "https://github.com/org/repo.git",
	})
	if err != nil {
		t.Fatalf("buildAuth: %v", err)
	}
	if auth != nil {
		t.Fatalf("expected nil auth when UseLocalAuth=false, got %T", auth)
	}
}

func TestBuildAuth_LocalHTTPTokenAndCredentialHelper(t *testing.T) {
	t.Setenv("KILN_GIT_TOKEN", "env-token-123")
	auth, err := buildAuth(context.Background(), FetchOptions{
		URL:          "https://github.com/org/repo.git",
		UseLocalAuth: true,
	})
	if err != nil {
		t.Fatalf("buildAuth(token): %v", err)
	}
	tokAuth, ok := auth.(*githttp.TokenAuth)
	if !ok || tokAuth.Token != "env-token-123" {
		t.Fatalf("expected TokenAuth(env-token-123), got %#v", auth)
	}

	// Clear KILN_GIT_TOKEN and verify git credential fill fallback.
	t.Setenv("KILN_GIT_TOKEN", "")
	orig := gitCredentialFillFunc
	t.Cleanup(func() { gitCredentialFillFunc = orig })
	gitCredentialFillFunc = func(_ context.Context, parsed *url.URL) (string, string, bool) {
		if parsed.Host != "github.com" {
			return "", "", false
		}
		return "magraef", "helper-pass", true
	}

	auth2, err := buildAuth(context.Background(), FetchOptions{
		URL:          "https://github.com/magraef/repo.git",
		UseLocalAuth: true,
	})
	if err != nil {
		t.Fatalf("buildAuth(helper): %v", err)
	}
	basic, ok := auth2.(*githttp.BasicAuth)
	if !ok || basic.Username != "magraef" || basic.Password != "helper-pass" {
		t.Fatalf("expected BasicAuth(magraef/helper-pass), got %#v", auth2)
	}
}

func TestBuildAuth_LocalSSHKeyFile(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, repoURL := range []string{
		"ssh://git@github.com/magraef/repo.git",
		"git@github.com:magraef/repo.git",
	} {
		auth, err := buildAuth(context.Background(), FetchOptions{
			URL:                   repoURL,
			UseLocalAuth:          true,
			SSHKeyFile:            keyPath,
			InsecureIgnoreHostKey: true,
		})
		if err != nil {
			t.Fatalf("buildAuth(%s): %v", repoURL, err)
		}
		pk, ok := auth.(*gitssh.PublicKeys)
		if !ok || pk.User != "git" {
			t.Fatalf("expected *gitssh.PublicKeys(user=git) for %s, got %#v", repoURL, auth)
		}
	}
}
