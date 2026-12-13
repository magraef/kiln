package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/cli"
)

func TestCLI_FnInitBuildAndRenderWasmMap(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	fnDir := filepath.Join(tmp, "add-team")

	// 1. kiln fn init
	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	cmd.SetArgs([]string{"fn", "init", fnDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("kiln fn init failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Initialized Go wasip1 KRM function") {
		t.Fatalf("unexpected fn init output: %s", stdout.String())
	}

	// Replace scaffolded main.go with a zero-external-dep wasip1 mutator so test runs offline without `go mod tidy`.
	if err := os.WriteFile(filepath.Join(fnDir, "go.mod"), []byte("module example.com/kiln-fn/add-team\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	offlineMain := `package main
import (
	"io"
	"os"
	"strings"
)
func main() {
	in, _ := io.ReadAll(os.Stdin)
	out := strings.Replace(string(in), "name: demo-cm", "name: demo-cm\n    labels:\n      team: platform", 1)
	_, _ = os.Stdout.WriteString(out)
}
`
	if err := os.WriteFile(filepath.Join(fnDir, "main.go"), []byte(offlineMain), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. kiln fn build
	wasmOut := filepath.Join(tmp, "add-team.wasm")
	stdout.Reset()
	stderr.Reset()
	cmd2 := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	cmd2.SetArgs([]string{"fn", "build", fnDir, "-o", wasmOut})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("kiln fn build failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if _, err := os.Stat(wasmOut); err != nil {
		t.Fatalf("expected built wasm file at %s: %v", wasmOut, err)
	}

	// 3. kiln render --wasm-map
	pkgDir := filepath.Join(tmp, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	kptfile := `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: demo
pipeline:
  mutators:
    - name: add-team
      image: ghcr.io/acme/kiln-fn/add-team:v0.1.0
`
	cm := `apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-cm
data:
  hello: world
`
	if err := os.WriteFile(filepath.Join(pkgDir, "Kptfile"), []byte(kptfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "cm.yaml"), []byte(cm), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	cmd3 := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	cmd3.SetArgs([]string{
		"render", pkgDir,
		"--wasm-map", "ghcr.io/acme/kiln-fn/add-team:v0.1.0=" + wasmOut,
	})
	if err := cmd3.Execute(); err != nil {
		t.Fatalf("kiln render --wasm-map failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "team: platform") {
		t.Fatalf("expected custom WASM mutator output to contain 'team: platform', got:\n%s", stdout.String())
	}
}
