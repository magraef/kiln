package main_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestControllerNeverLinksForbiddenHeavyDependencies(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "github.com/magraef/kiln/cmd/kilnd")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("running go list -deps: %v\n%s", err, string(out))
	}

	forbiddenPrefixes := []string{
		"helm.sh/helm",
		"github.com/magraef/kiln/internal/cli",
		"github.com/magraef/kiln/internal/importer",
		"sigs.k8s.io/kustomize/api",
		"github.com/testcontainers/testcontainers-go",
	}

	for _, pkg := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(pkg)
		for _, forbidden := range forbiddenPrefixes {
			if strings.HasPrefix(trimmed, forbidden) {
				t.Errorf("cmd/kilnd must remain lightweight, but transitively imports %q", trimmed)
			}
		}
	}
}
