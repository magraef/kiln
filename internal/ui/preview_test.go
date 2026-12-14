package ui_test

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"testing"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/ui"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestUI_DevPreview starts a standalone local preview server with sample data and live CSS
// reloading when KILN_UI_PREVIEW is set (e.g. `KILN_UI_PREVIEW=127.0.0.1:8082 go test -v ./internal/ui -run TestUI_DevPreview`).
func TestUI_DevPreview(t *testing.T) {
	addr := os.Getenv("KILN_UI_PREVIEW")
	if addr == "" {
		t.Skip("set KILN_UI_PREVIEW=127.0.0.1:8082 to run the interactive UI preview server")
	}

	deps := newTestUIDeps(t)

	// Seed sample FunctionSources so /sources previews both PackageSource and FunctionSource cards.
	reqDigest := true
	allowTags := false
	for _, fnSrc := range []*kilnv1alpha1.FunctionSource{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "platform-wasm-fns", Namespace: "kiln-system"},
			Spec: kilnv1alpha1.FunctionSourceSpec{
				Registry:      "ghcr.io/acme/kiln-fn/*",
				RequireDigest: &reqDigest,
				SecretPolicy:  "redact",
				SecretRef:     &kilnv1alpha1.LocalObjectReference{Name: "ghcr-creds"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "staging-experimental", Namespace: "prod"},
			Spec: kilnv1alpha1.FunctionSourceSpec{
				Registry:      "registry.internal:5000/fn/*",
				RequireDigest: &allowTags,
				Insecure:      true,
				SecretPolicy:  "deny",
				Suspend:       true,
			},
		},
	} {
		if err := deps.ctrlClient.Create(context.Background(), fnSrc); err != nil {
			t.Fatalf("seed FunctionSource %s: %v", fnSrc.Name, err)
		}
	}

	// Rebuild with the requested address and disk-backed static assets for instant CSS edits.
	srv, err := ui.New(ui.Options{
		BindAddress:  addr,
		Version:      "dev-preview",
		Client:       deps.ctrlClient,
		APIReader:    deps.ctrlClient,
		ApplyClient:  deps.applyClient,
		KubeClient:   deps.kubeClient,
		LogFetcher:   deps.logFetcher,
		DevStaticDir: "static",
	})
	if err != nil {
		t.Fatalf("ui.New: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	t.Logf("Kiln UI dev preview running at http://%s (Ctrl-C to stop)", addr)
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
}
