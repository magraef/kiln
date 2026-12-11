// Command pod-checksum is the standalone KRM function binary for
// ghcr.io/magraef/kiln-fn/pod-checksum, enabling upstream `kpt fn render` parity.
package main

import (
	"os"

	"github.com/magraef/kiln/internal/krmfn/checksum"
	"github.com/magraef/kiln/internal/krmfn/standalone"
)

func main() {
	os.Exit(standalone.Run(
		"pod-checksum",
		"Recompute pod template checksum annotations for ConfigMap and Secret targets",
		checksum.New(),
	))
}
