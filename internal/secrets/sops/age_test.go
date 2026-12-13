package sops_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/secrets/sops"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

func TestAgeDecrypter_RoundTripAndTypes(t *testing.T) {
	t.Parallel()

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating identity: %v", err)
	}

	plaintext := []byte(`apiVersion: v1
kind: Secret
metadata:
  name: app-creds
  namespace: default
stringData:
  password: super-secret-password
  nested:
    port: 5432
    ratio: 0.75
    enabled: true
    items:
      - alpha
      - beta
`)

	encrypted, err := sops.EncryptYAMLForAge(plaintext, id.Recipient())
	if err != nil {
		t.Fatalf("EncryptYAMLForAge: %v", err)
	}
	if strings.Contains(string(encrypted), "super-secret-password") {
		t.Fatalf("encrypted output leaked plaintext secret:\n%s", encrypted)
	}
	if !strings.Contains(string(encrypted), "ENC[AES256_GCM,") || !strings.Contains(string(encrypted), "sops:") {
		t.Fatalf("encrypted output missing SOPS envelope:\n%s", encrypted)
	}

	dec, err := sops.NewAgeDecrypter(id)
	if err != nil {
		t.Fatalf("NewAgeDecrypter: %v", err)
	}

	decrypted, err := dec.DecryptYAML(context.Background(), encrypted)
	if err != nil {
		t.Fatalf("DecryptYAML: %v", err)
	}
	if strings.Contains(string(decrypted), "sops:") {
		t.Errorf("expected sops metadata block to be stripped:\n%s", decrypted)
	}

	got := map[string]any{}
	if err := sigsyaml.Unmarshal(decrypted, &got); err != nil {
		t.Fatalf("unmarshaling decrypted yaml: %v", err)
	}
	sd := got["stringData"].(map[string]any)
	if sd["password"] != "super-secret-password" {
		t.Errorf("password = %v, want super-secret-password", sd["password"])
	}
	nested := sd["nested"].(map[string]any)
	if nested["port"] != float64(5432) {
		t.Errorf("port = %T(%v), want 5432", nested["port"], nested["port"])
	}
	if nested["ratio"] != float64(0.75) {
		t.Errorf("ratio = %T(%v), want 0.75", nested["ratio"], nested["ratio"])
	}
	if nested["enabled"] != true {
		t.Errorf("enabled = %T(%v), want true", nested["enabled"], nested["enabled"])
	}
}

func TestAgeDecrypter_WrongKeyAndPassthrough(t *testing.T) {
	t.Parallel()

	id1, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating id1: %v", err)
	}
	id2, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating id2: %v", err)
	}

	rawSecret := []byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\nstringData:\n  token: abc123\n")
	encrypted, err := sops.EncryptYAMLForAge(rawSecret, id1.Recipient())
	if err != nil {
		t.Fatalf("EncryptYAMLForAge: %v", err)
	}

	wrongDec, err := sops.NewAgeDecrypter(id2)
	if err != nil {
		t.Fatalf("NewAgeDecrypter: %v", err)
	}
	if _, err := wrongDec.DecryptYAML(context.Background(), encrypted); !errors.Is(err, sops.ErrDecryptDataKey) {
		t.Fatalf("expected ErrDecryptDataKey with wrong key, got: %v", err)
	}

	// Non-SOPS document passes through unchanged
	plainCM := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\ndata:\n  k: v\n")
	out, err := wrongDec.DecryptYAML(context.Background(), plainCM)
	if err != nil {
		t.Fatalf("passthrough failed: %v", err)
	}
	if !bytes.Equal(out, plainCM) {
		t.Errorf("passthrough modified output:\ngot:\n%s\nwant:\n%s", out, plainCM)
	}
}

func TestNewAgeDecrypterFromEnv(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating identity: %v", err)
	}

	t.Run("from sops_age_key env", func(t *testing.T) {
		t.Setenv("SOPS_AGE_KEY", id.String())
		t.Setenv("SOPS_AGE_KEY_FILE", "")
		dec, err := sops.NewAgeDecrypterFromEnv()
		if err != nil {
			t.Fatalf("NewAgeDecrypterFromEnv(SOPS_AGE_KEY): %v", err)
		}
		if dec == nil {
			t.Fatal("expected non-nil decrypter")
		}
	})

	t.Run("from sops_age_key_file env", func(t *testing.T) {
		keyPath := filepath.Join(t.TempDir(), "keys.txt")
		if err := os.WriteFile(keyPath, []byte(id.String()+"\n"), 0o600); err != nil {
			t.Fatalf("writing key file: %v", err)
		}
		t.Setenv("SOPS_AGE_KEY", "")
		t.Setenv("SOPS_AGE_KEY_FILE", keyPath)
		dec, err := sops.NewAgeDecrypterFromEnv()
		if err != nil {
			t.Fatalf("NewAgeDecrypterFromEnv(SOPS_AGE_KEY_FILE): %v", err)
		}
		if dec == nil {
			t.Fatal("expected non-nil decrypter")
		}
	})
}

func TestDecryptNodes_ZeroesBuffersOnCleanup(t *testing.T) {
	t.Parallel()

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating identity: %v", err)
	}
	encrypted, err := sops.EncryptYAMLForAge(
		[]byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\nstringData:\n  k: v\n"),
		id.Recipient(),
	)
	if err != nil {
		t.Fatalf("EncryptYAMLForAge: %v", err)
	}

	node, err := yaml.Parse(string(encrypted))
	if err != nil {
		t.Fatalf("yaml.Parse: %v", err)
	}
	if !secrets.HasEncryptedNodes([]*yaml.RNode{node}) {
		t.Fatal("expected HasEncryptedNodes to report true")
	}

	// Verify nil decrypter fails closed
	if _, _, err := secrets.DecryptNodes(context.Background(), nil, []*yaml.RNode{node}); !errors.Is(err, secrets.ErrDecrypterRequired) {
		t.Fatalf("expected ErrDecrypterRequired with nil decrypter, got: %v", err)
	}

	var captured []byte
	inner, err := sops.NewAgeDecrypter(id)
	if err != nil {
		t.Fatalf("NewAgeDecrypter: %v", err)
	}
	spy := spyDecrypter{
		fn: func(ctx context.Context, raw []byte) ([]byte, error) {
			out, err := inner.DecryptYAML(ctx, raw)
			captured = out
			return out, err
		},
	}

	decNodes, cleanup, err := secrets.DecryptNodes(context.Background(), spy, []*yaml.RNode{node})
	if err != nil {
		t.Fatalf("DecryptNodes: %v", err)
	}
	if len(decNodes) != 1 || secrets.IsSOPSEncrypted(decNodes[0]) {
		t.Fatalf("expected 1 decrypted node without sops block")
	}
	if len(captured) == 0 {
		t.Fatal("expected captured decrypted buffer")
	}

	cleanup()
	for i, b := range captured {
		if b != 0 {
			t.Fatalf("decrypted buffer byte %d not zeroed after cleanup: %d", i, b)
		}
	}
}

type spyDecrypter struct {
	fn func(ctx context.Context, raw []byte) ([]byte, error)
}

func (s spyDecrypter) DecryptYAML(ctx context.Context, raw []byte) ([]byte, error) {
	return s.fn(ctx, raw)
}
