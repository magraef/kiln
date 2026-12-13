package wasm_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/krmfn/registry"
	"github.com/magraef/kiln/internal/krmfn/wasm"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func compileWasip1Fixture(t *testing.T, mainSrc string) ([]byte, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module wasmfixture\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "fn.wasm")
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", outPath, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compiling wasip1 fixture: %v\n%s", err, string(out))
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return raw, "sha256:" + hex.EncodeToString(sum[:])
}

func TestPolicy_CheckImage(t *testing.T) {
	t.Parallel()

	p := wasm.DefaultControllerPolicy()
	if err := p.CheckImage("ghcr.io/acme/fn:v1"); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected denied when disabled, got: %v", err)
	}

	p.Enabled = true
	p.AllowedRegistries = []string{"ghcr.io/acme/kiln-fn/*"}
	p.RequireDigest = true

	if err := p.CheckImage("ghcr.io/acme/kiln-fn/add-label:v1"); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected denied when missing @sha256 digest, got: %v", err)
	}
	if err := p.CheckImage("ghcr.io/evil/fn@sha256:" + strings.Repeat("a", 64)); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected denied for unlisted registry, got: %v", err)
	}
	if err := p.CheckImage("ghcr.io/acme/kiln-fn/add-label@sha256:" + strings.Repeat("a", 64)); err != nil {
		t.Fatalf("expected allowed for pinned allowlisted image, got: %v", err)
	}
}

func TestWasmMutatorValidatorAndSecretBoundary(t *testing.T) {
	t.Parallel()

	// Pure stdlib wasip1 mutator that adds a label annotation line & verifies no Secret is in stdin.
	mutatorSrc := `package main
import (
	"fmt"
	"io"
	"os"
	"strings"
)
func main() {
	in, _ := io.ReadAll(os.Stdin)
	s := string(in)
	if strings.Contains(s, "SUPER_SECRET_VALUE") {
		fmt.Fprintln(os.Stderr, "secret leaked into wasm stdin!")
		os.Exit(2)
	}
	// Replace label placeholder while preserving all comments (like # kpt-set:).
	out := strings.Replace(s, "name: web", "name: web\n    labels:\n      org.acme/wasm: \"true\"", 1)
	_, _ = os.Stdout.WriteString(out)
}
`
	validatorSrc := `package main
import (
	"io"
	"os"
)
func main() {
	_, _ = io.ReadAll(os.Stdin)
	_, _ = os.Stdout.WriteString("apiVersion: config.kubernetes.io/v1\nkind: ResourceList\nitems: []\nresults:\n  - message: replicas must be >= 2\n    severity: error\n")
	os.Exit(1)
}
`
	mutBytes, mutDigest := compileWasip1Fixture(t, mutatorSrc)
	valBytes, valDigest := compileWasip1Fixture(t, validatorSrc)

	mutFile := filepath.Join(t.TempDir(), "mut.wasm")
	valFile := filepath.Join(t.TempDir(), "val.wasm")
	if err := os.WriteFile(mutFile, mutBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(valFile, valBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	res, err := wasm.NewResolver(ctx, wasm.ResolverOptions{
		Policy: wasm.DefaultCLIPolicy(),
		LocalMap: map[string]string{
			"ghcr.io/acme/mutator:v1":   mutFile,
			"ghcr.io/acme/validator:v1": valFile,
		},
	})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	defer func() { _ = res.Close(ctx) }()

	// 1. Test mutator preserves # kpt-set: comments AND redacts Secret under SecretPolicyRedact.
	deployNode, err := yaml.Parse("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 1 # kpt-set: ${replicas}\n")
	if err != nil {
		t.Fatal(err)
	}
	secretNode, err := yaml.Parse("apiVersion: v1\nkind: Secret\nmetadata:\n  name: db-creds\nstringData:\n  password: SUPER_SECRET_VALUE\n")
	if err != nil {
		t.Fatal(err)
	}

	pkg := &pkgmodel.Package{
		Kptfile: &pkgmodel.Kptfile{
			TypeMeta: kilnv1alpha1.TypeMeta{APIVersion: "kpt.dev/v1", Kind: "Kptfile"},
			Metadata: kilnv1alpha1.ObjectMeta{Name: "demo"},
			Pipeline: &pkgmodel.Pipeline{
				Mutators: []pkgmodel.Function{
					{Name: "custom-mut", Image: "ghcr.io/acme/mutator:v1"},
				},
			},
		},
		Resources: []*yaml.RNode{deployNode, secretNode},
	}

	runner := pipeline.New(pipeline.WithResolver(registry.NewChainResolver(registry.Default(), res)))
	runRes, err := runner.Run(ctx, pkg, pipeline.RunOptions{})
	if err != nil {
		t.Fatalf("pipeline.Run(mutator): %v", err)
	}
	if len(runRes.Items) != 2 {
		t.Fatalf("expected 2 items (Deployment + restored Secret), got %d", len(runRes.Items))
	}
	if runRes.Items[0].GetLabels()["org.acme/wasm"] != "true" {
		t.Errorf("expected wasm label on Deployment, got labels: %v", runRes.Items[0].GetLabels())
	}
	renderedDeploy, _ := runRes.Items[0].String()
	if !strings.Contains(renderedDeploy, "# kpt-set: ${replicas}") {
		t.Errorf("expected # kpt-set: comment preserved, got:\n%s", renderedDeploy)
	}
	if runRes.Items[1].GetKind() != "Secret" || runRes.Items[1].GetName() != "db-creds" {
		t.Errorf("expected redacted Secret restored at index 1, got %s/%s", runRes.Items[1].GetKind(), runRes.Items[1].GetName())
	}

	// 2. Test validator error results propagate as *pipeline.ValidationError.
	valPkg := &pkgmodel.Package{
		Kptfile: &pkgmodel.Kptfile{
			TypeMeta: kilnv1alpha1.TypeMeta{APIVersion: "kpt.dev/v1", Kind: "Kptfile"},
			Metadata: kilnv1alpha1.ObjectMeta{Name: "demo"},
			Pipeline: &pkgmodel.Pipeline{
				Validators: []pkgmodel.Function{
					{Name: "custom-val", Image: "ghcr.io/acme/validator:v1"},
				},
			},
		},
		Resources: []*yaml.RNode{deployNode.Copy()},
	}
	_, valErr := runner.Run(ctx, valPkg, pipeline.RunOptions{})
	var vErr *pipeline.ValidationError
	if !errors.As(valErr, &vErr) || !strings.Contains(vErr.Error(), "replicas must be >= 2") {
		t.Fatalf("expected ValidationError with message, got: %v", valErr)
	}

	// 3. Test concurrent execution against the same compiled module (-race safe).
	rt, err := wasm.NewRuntime(ctx, wasm.DefaultCLIPolicy(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close(ctx) }()
	proc := wasm.NewProcessor(rt, "ghcr.io/acme/mutator:v1", mutDigest, mutBytes)
	_ = valDigest
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rl := &framework.ResourceList{Items: []*yaml.RNode{deployNode.Copy()}}
			if err := proc.ProcessContext(ctx, rl); err != nil {
				t.Errorf("concurrent ProcessContext failed: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestWasmSandbox_TimeoutOutputLimitAndIsolation(t *testing.T) {
	t.Parallel()

	loopSrc := `package main
func main() { for {} }
`
	bombSrc := `package main
import "os"
func main() {
	buf := make([]byte, 4096)
	for i := range buf { buf[i] = 'A' }
	for range 10 { _, _ = os.Stdout.Write(buf) }
}
`
	fsEnvSrc := `package main
import (
	"fmt"
	"os"
)
func main() {
	if _, err := os.ReadFile("/etc/passwd"); err == nil {
		fmt.Fprintln(os.Stderr, "unexpectedly read /etc/passwd")
		os.Exit(3)
	}
	if len(os.Environ()) != 0 {
		fmt.Fprintf(os.Stderr, "unexpected host env: %v\n", os.Environ())
		os.Exit(4)
	}
	_, _ = os.Stdout.WriteString("apiVersion: config.kubernetes.io/v1\nkind: ResourceList\nitems: []\n")
}
`
	loopBytes, loopDigest := compileWasip1Fixture(t, loopSrc)
	bombBytes, bombDigest := compileWasip1Fixture(t, bombSrc)
	isoBytes, isoDigest := compileWasip1Fixture(t, fsEnvSrc)

	ctx := context.Background()
	policy := wasm.DefaultControllerPolicy()
	policy.Timeout = 200 * time.Millisecond
	policy.MaxOutputBytes = 4096

	rt, err := wasm.NewRuntime(ctx, policy, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close(ctx) }()

	// Infinite loop must abort with ErrTimeout.
	if err := wasm.NewProcessor(rt, "loop", loopDigest, loopBytes).ProcessContext(ctx, &framework.ResourceList{}); !errors.Is(err, wasm.ErrTimeout) {
		t.Fatalf("expected ErrTimeout for infinite loop, got: %v", err)
	}

	// Stdout bomb must abort with ErrOutputLimitExceeded.
	if err := wasm.NewProcessor(rt, "bomb", bombDigest, bombBytes).ProcessContext(ctx, &framework.ResourceList{}); !errors.Is(err, wasm.ErrOutputLimitExceeded) {
		t.Fatalf("expected ErrOutputLimitExceeded, got: %v", err)
	}

	// Filesystem & host env must be inaccessible inside sandbox.
	if err := wasm.NewProcessor(rt, "iso", isoDigest, isoBytes).ProcessContext(ctx, &framework.ResourceList{}); err != nil {
		t.Fatalf("sandbox isolation check failed: %v", err)
	}

	// SecretPolicyDeny must fail closed when a Secret is present.
	denyPolicy := wasm.DefaultControllerPolicy()
	denyPolicy.SecretPolicy = wasm.SecretPolicyDeny
	rtDeny, err := wasm.NewRuntime(ctx, denyPolicy, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtDeny.Close(ctx) }()
	secNode, _ := yaml.Parse("apiVersion: v1\nkind: Secret\nmetadata:\n  name: s1\n")
	if err := wasm.NewProcessor(rtDeny, "iso", isoDigest, isoBytes).ProcessContext(ctx, &framework.ResourceList{Items: []*yaml.RNode{secNode}}); !errors.Is(err, wasm.ErrSecretPolicyDenied) {
		t.Fatalf("expected ErrSecretPolicyDenied, got: %v", err)
	}
}
