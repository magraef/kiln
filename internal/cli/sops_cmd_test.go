package cli_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/cli"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/secrets/sops"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestCLI_VerificationGate3_SOPSEphemeralDecryptionAndRedaction(t *testing.T) {
	t.Parallel()

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating age identity: %v", err)
	}
	decrypter, err := sops.NewAgeDecrypter(id)
	if err != nil {
		t.Fatalf("NewAgeDecrypter: %v", err)
	}

	pkgDir := t.TempDir()
	kptfile := `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: secure-app
`
	if err := os.WriteFile(filepath.Join(pkgDir, "Kptfile"), []byte(kptfile), 0o644); err != nil {
		t.Fatalf("writing Kptfile: %v", err)
	}

	const secretPlaintextValue = "top-secret-db-password-999"
	plainSecret := []byte(`apiVersion: v1
kind: Secret
metadata:
  name: db-credentials
  namespace: apps
type: Opaque
stringData:
  password: ` + secretPlaintextValue + `
`)
	encryptedSecret, err := sops.EncryptYAMLForAge(plainSecret, id.Recipient())
	if err != nil {
		t.Fatalf("EncryptYAMLForAge: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "secret.yaml"), encryptedSecret, 0o644); err != nil {
		t.Fatalf("writing encrypted secret.yaml: %v", err)
	}

	filesBefore := listFilesInDir(t, pkgDir)

	fakeClient := newFakeApplyClient(t)
	runCmd := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCommand(
			cli.WithOutput(&stdout, &stderr),
			cli.WithApplyClientFactory(func(_, _ string) (*apply.Client, error) {
				return fakeClient, nil
			}),
			cli.WithDecrypterFactory(func() (secrets.Decrypter, error) {
				return decrypter, nil
			}),
		)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return stdout.String(), err
	}

	// 1. `kiln render` MUST leave SOPS secrets encrypted by default
	renderOut, err := runCmd("render", pkgDir)
	if err != nil {
		t.Fatalf("kiln render failed: %v", err)
	}
	if strings.Contains(renderOut, secretPlaintextValue) {
		t.Fatalf("SECURITY VIOLATION: kiln render leaked plaintext secret without --decrypt:\n%s", renderOut)
	}
	if !strings.Contains(renderOut, "ENC[AES256_GCM,") || !strings.Contains(renderOut, "sops:") {
		t.Fatalf("expected kiln render to preserve SOPS ciphertext and sops block:\n%s", renderOut)
	}

	// 2. `kiln render --decrypt` explicitly decrypts to stdout
	decRenderOut, err := runCmd("render", pkgDir, "--decrypt")
	if err != nil {
		t.Fatalf("kiln render --decrypt failed: %v", err)
	}
	if !strings.Contains(decRenderOut, secretPlaintextValue) {
		t.Fatalf("expected kiln render --decrypt to output plaintext secret:\n%s", decRenderOut)
	}
	if strings.Contains(decRenderOut, "sops:") {
		t.Fatalf("expected sops metadata block stripped when decrypted:\n%s", decRenderOut)
	}

	// 3. `kiln diff --exit-code` decrypts in memory and REDACTS secret values before printing
	diffOut, err := runCmd("diff", pkgDir, "--namespace", "apps", "--exit-code")
	var exitErr *cli.ExitCodeError
	if !errors.As(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("expected ExitCodeError(2) for diff, got err=%v\nout:\n%s", err, diffOut)
	}
	if strings.Contains(diffOut, secretPlaintextValue) {
		t.Fatalf("SECURITY VIOLATION: kiln diff leaked plaintext secret:\n%s", diffOut)
	}
	if !strings.Contains(diffOut, "<redacted:sha256:") {
		t.Fatalf("expected redacted sha256 placeholder in diff output:\n%s", diffOut)
	}

	// 4. `kiln apply` sends decrypted plaintext Secret to the API server without writing temp files
	applyOut, err := runCmd("apply", pkgDir, "--namespace", "apps", "--wait=false")
	if err != nil {
		t.Fatalf("kiln apply failed: %v\nout:\n%s", err, applyOut)
	}

	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	appliedSecret, err := fakeClient.Dynamic.Resource(secretGVR).Namespace("apps").Get(
		context.Background(), "db-credentials", metav1.GetOptions{},
	)
	if err != nil {
		t.Fatalf("getting applied Secret from cluster: %v", err)
	}
	sd, _ := appliedSecret.Object["stringData"].(map[string]any)
	if sd["password"] != secretPlaintextValue {
		t.Errorf("cluster Secret stringData.password = %v, want %q", sd["password"], secretPlaintextValue)
	}
	if _, hasSops := appliedSecret.Object["sops"]; hasSops {
		t.Errorf("cluster Secret should not contain sops metadata block")
	}

	// 5. Verify no temporary decrypted files were left in pkgDir
	filesAfter := listFilesInDir(t, pkgDir)
	if strings.Join(filesBefore, ",") != strings.Join(filesAfter, ",") {
		t.Errorf("package directory files changed during render/diff/apply: before=%v after=%v", filesBefore, filesAfter)
	}
}

func listFilesInDir(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, rel)
		}
		return nil
	}); err != nil {
		t.Fatalf("walking %s: %v", dir, err)
	}
	return files
}
