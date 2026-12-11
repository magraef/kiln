// Command validate-features is the standalone KRM function binary for
// ghcr.io/magraef/kiln-fn/validate-features, enabling upstream `kpt fn render` parity.
package main

import (
	"os"

	"github.com/magraef/kiln/internal/krmfn/standalone"
	"github.com/magraef/kiln/internal/krmfn/validate"
)

func main() {
	os.Exit(standalone.Run(
		"validate-features",
		"Validate Kiln ApplyFeature configs and verify no unresolved parameter placeholders remain",
		validate.New(),
	))
}
