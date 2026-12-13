// Command kilnd is the ultra-lightweight cacheless GitOps controller for Kpt packages.
// It deliberately never imports `internal/importer`, `helm.sh/helm`, or `sigs.k8s.io/kustomize/api`.
package main

import (
	"flag"
	"log/slog"
	"os"

	"github.com/magraef/kiln/internal/kilnd"
	ctrl "sigs.k8s.io/controller-runtime"
)

func main() {
	cfg := kilnd.DefaultConfig()
	cfg.BindFlags(flag.CommandLine)
	flag.Parse()

	ctx := ctrl.SetupSignalHandler()
	if err := kilnd.Run(ctx, cfg); err != nil {
		slog.ErrorContext(ctx, "kilnd exited with error", "error", err)
		os.Exit(1)
	}
}
