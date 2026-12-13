package cli_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/cli"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"
)

func newSecretFakeClient(t *testing.T) *apply.Client {
	t.Helper()
	client, _ := newBootstrapFakeClient(t)
	// Also register v1/Secret on a fresh client sharing the same SSA reactor pattern.
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)
	mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	mapper.AddSpecific(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, gvr, gvr, apimeta.RESTScopeNamespace)

	// Reuse the SSA patch reactor from bootstrap_cmd_test by delegating via client.Dynamic?
	// Even simpler: register Secret on bootstrap fake client's mapper directly.
	if dm, ok := client.Mapper.(*apimeta.DefaultRESTMapper); ok {
		dm.AddSpecific(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, gvr, gvr, apimeta.RESTScopeNamespace)
		return client
	}
	return &apply.Client{Dynamic: dyn, Mapper: mapper}
}

func TestCLI_SecretCreateGitSSH(t *testing.T) {
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "id_ed25519")
	khPath := filepath.Join(tmp, "known_hosts")
	if err := os.WriteFile(keyPath, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\ntestkey\n-----END OPENSSH PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(khPath, []byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_SSH_PASS", "super-secret-pass")

	fakeClient := newSecretFakeClient(t)
	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(
		cli.WithOutput(&stdout, &stderr),
		cli.WithApplyClientFactory(func(_, _ string) (*apply.Client, error) { return fakeClient, nil }),
	)
	cmd.SetArgs([]string{
		"secret", "create", "git-ssh", "git-ssh-secret",
		"--private-key-file", keyPath,
		"--known-hosts-file", khPath,
		"--passphrase-env", "TEST_SSH_PASS",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("secret create git-ssh failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "secret kiln-system/git-ssh-secret applied") {
		t.Fatalf("unexpected stdout: %s", stdout.String())
	}

	sec, err := fakeClient.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).
		Namespace("kiln-system").Get(context.Background(), "git-ssh-secret", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting created secret: %v", err)
	}
	sd := sec.Object["stringData"].(map[string]any)
	if !strings.Contains(sd["identity"].(string), "OPENSSH PRIVATE KEY") {
		t.Errorf("unexpected identity: %v", sd["identity"])
	}
	if !strings.Contains(sd["known_hosts"].(string), "github.com") {
		t.Errorf("unexpected known_hosts: %v", sd["known_hosts"])
	}
	if sd["identityPassword"] != "super-secret-pass" {
		t.Errorf("identityPassword = %v, want super-secret-pass", sd["identityPassword"])
	}
}

func TestCLI_SecretCreateGitTokenExport(t *testing.T) {
	t.Setenv("TEST_GIT_TOKEN", "ghp_exampletoken123")

	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	cmd.SetArgs([]string{
		"secret", "create", "git-token", "git-creds",
		"-n", "custom-ns",
		"--username", "x-access-token",
		"--token-env", "TEST_GIT_TOKEN",
		"--export",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("secret create git-token --export failed: %v", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("exported YAML invalid: %v\n%s", err, stdout.String())
	}
	meta := doc["metadata"].(map[string]any)
	if meta["name"] != "git-creds" || meta["namespace"] != "custom-ns" {
		t.Errorf("unexpected metadata: %v", meta)
	}
	sd := doc["stringData"].(map[string]any)
	if sd["username"] != "x-access-token" || sd["token"] != "ghp_exampletoken123" {
		t.Errorf("unexpected stringData: %v", sd)
	}
}

func TestCLI_SecretCreateOCI(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	passFile := filepath.Join(tmp, "pass")
	if err := os.WriteFile(passFile, []byte("ghp_oci_secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	cmd.SetArgs([]string{
		"secret", "create", "oci", "ghcr-creds",
		"--server", "ghcr.io",
		"--username", "magraef",
		"--password-file", passFile,
		"--export",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("secret create oci failed: %v", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	if doc["type"] != "kubernetes.io/dockerconfigjson" {
		t.Fatalf("type = %v, want kubernetes.io/dockerconfigjson", doc["type"])
	}
	rawCfg := doc["stringData"].(map[string]any)[".dockerconfigjson"].(string)
	var cfg struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal([]byte(rawCfg), &cfg); err != nil {
		t.Fatalf("invalid dockerconfigjson: %v", err)
	}
	entry := cfg.Auths["ghcr.io"]
	wantAuth := base64.StdEncoding.EncodeToString([]byte("magraef:ghp_oci_secret"))
	if entry.Username != "magraef" || entry.Password != "ghp_oci_secret" || entry.Auth != wantAuth {
		t.Errorf("unexpected docker auth entry: %+v", entry)
	}
}

func TestCLI_SecretCreateSOPSAgeGenerateAndValidate(t *testing.T) {
	t.Parallel()

	fakeClient := newSecretFakeClient(t)
	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(
		cli.WithOutput(&stdout, &stderr),
		cli.WithApplyClientFactory(func(_, _ string) (*apply.Client, error) { return fakeClient, nil }),
	)
	cmd.SetArgs([]string{
		"secret", "create", "sops-age", "sops-decryption",
		"--generate",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("secret create sops-age --generate failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "age public key: age1") {
		t.Fatalf("expected public key in stdout, got:\n%s", stdout.String())
	}

	sec, err := fakeClient.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).
		Namespace("kiln-system").Get(context.Background(), "sops-decryption", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting sops-decryption secret: %v", err)
	}
	ageKey := sec.Object["stringData"].(map[string]any)["age.agekey"].(string)
	ids, err := age.ParseIdentities(strings.NewReader(ageKey))
	if err != nil || len(ids) != 1 {
		t.Fatalf("stored age.agekey failed to parse: err=%v len=%d", err, len(ids))
	}

	// Verify invalid age key is rejected.
	badFile := filepath.Join(t.TempDir(), "bad.key")
	if err := os.WriteFile(badFile, []byte("not-an-age-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out2, err2 bytes.Buffer
	cmd2 := cli.NewRootCommand(cli.WithOutput(&out2, &err2))
	cmd2.SetArgs([]string{"secret", "create", "sops-age", "bad", "--key-file", badFile, "--export"})
	if err := cmd2.Execute(); err == nil || !strings.Contains(err.Error(), "invalid age private key") {
		t.Fatalf("expected invalid age private key error, got: %v", err)
	}
}

func TestCLI_SecretCreateSOPSAgeFromLocalConfig(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "local-age.txt")
	if err := os.WriteFile(keyPath, []byte(id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("sops:\n  ageKeyFile: "+keyPath+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILN_CONFIG", cfgPath)
	t.Setenv("SOPS_AGE_KEY", "")
	t.Setenv("SOPS_AGE_KEY_FILE", "")

	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	cmd.SetArgs([]string{"secret", "create", "sops-age", "sops-decryption", "--from-local", "--export"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("secret create sops-age --from-local failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), id.String()) {
		t.Errorf("expected exported Secret to contain local age key")
	}
	if !strings.Contains(stderr.String(), "age public key: "+id.Recipient().String()) {
		t.Errorf("expected public key on stderr with --export, got: %s", stderr.String())
	}
}

func TestCLI_BootstrapWiresSourceAndSOPSSecrets(t *testing.T) {
	t.Parallel()

	fakeClient, _ := newBootstrapFakeClient(t)
	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(
		cli.WithOutput(&stdout, &stderr),
		cli.WithApplyClientFactory(func(_, _ string) (*apply.Client, error) { return fakeClient, nil }),
	)
	cmd.SetArgs([]string{
		"bootstrap",
		"--source-url", "ssh://git@github.com/magraef/magraef-dev-server.git",
		"--source-ref", "main",
		"--source-secret", "git-ssh-secret",
		"--root-path", "gitops-kiln/clusters/homelab",
		"--sops-secret", "sops-decryption",
		"--wait=false",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("kiln bootstrap failed: %v\nstderr:\n%s", err, stderr.String())
	}

	src, err := fakeClient.Dynamic.Resource(schema.GroupVersionResource{
		Group:    kilnv1alpha1.GroupName,
		Version:  kilnv1alpha1.Version,
		Resource: "packagesources",
	}).Namespace("kiln-system").Get(context.Background(), "platform", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting PackageSource: %v", err)
	}
	gitSpec := src.Object["spec"].(map[string]any)["git"].(map[string]any)
	if gitSpec["secretRef"].(map[string]any)["name"] != "git-ssh-secret" {
		t.Errorf("PackageSource git secretRef = %v, want git-ssh-secret", gitSpec["secretRef"])
	}

	dep, err := fakeClient.Dynamic.Resource(schema.GroupVersionResource{
		Group:    kilnv1alpha1.GroupName,
		Version:  kilnv1alpha1.Version,
		Resource: "packagedeployments",
	}).Namespace("kiln-system").Get(context.Background(), "root", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting PackageDeployment: %v", err)
	}
	dec := dep.Object["spec"].(map[string]any)["decryption"].(map[string]any)
	if dec["provider"] != "sops" || dec["secretRef"].(map[string]any)["name"] != "sops-decryption" {
		t.Errorf("PackageDeployment decryption = %v, want sops/sops-decryption", dec)
	}
}
