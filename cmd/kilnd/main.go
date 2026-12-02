// Command kilnd is the ultra-lightweight GitOps controller for Kpt packages.
// It deliberately never imports `internal/importer` or `helm.sh/helm/v3`.
package main

import (
	"log/slog"
	"os"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	logger.Info("kilnd controller stub initialized")
}
