package secrets_test

import (
	"context"
	"errors"
	"testing"

	"github.com/magraef/kiln/internal/secrets"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type stubDecrypter struct {
	output []byte
}

func (s stubDecrypter) DecryptYAML(_ context.Context, _ []byte) ([]byte, error) {
	return s.output, nil
}

func TestDecryptNodesAndRequiresDecrypter(t *testing.T) {
	encrypted, err := yaml.Parse(`apiVersion: v1
kind: Secret
metadata:
  name: db
stringData:
  password: ENC[AES256_GCM,data:abc,type:str]
sops:
  version: 3.9.0
`)
	if err != nil {
		t.Fatalf("yaml.Parse: %v", err)
	}

	if !secrets.HasEncryptedNodes([]*yaml.RNode{encrypted}) {
		t.Fatalf("expected encrypted node to be detected")
	}

	if _, cleanup, err := secrets.DecryptNodes(context.Background(), nil, []*yaml.RNode{encrypted}); !errors.Is(err, secrets.ErrDecrypterRequired) {
		cleanup()
		t.Fatalf("expected ErrDecrypterRequired, got %v", err)
	}

	plain := []byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  password: supersecret\n")
	out, cleanup, err := secrets.DecryptNodes(context.Background(), stubDecrypter{output: plain}, []*yaml.RNode{encrypted})
	defer cleanup()
	if err != nil {
		t.Fatalf("DecryptNodes: %v", err)
	}
	if len(out) != 1 || secrets.HasEncryptedNodes(out) {
		t.Fatalf("expected decrypted output without sops metadata")
	}
}

func TestZeroBytes(t *testing.T) {
	buf := []byte("secret-key-material")
	secrets.ZeroBytes(buf)
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("byte %d not zeroed: got %d", i, b)
		}
	}
}
