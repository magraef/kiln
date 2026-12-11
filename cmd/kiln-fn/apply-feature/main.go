// Command apply-feature is the standalone KRM function binary for
// ghcr.io/magraef/kiln-fn/apply-feature, enabling upstream `kpt fn render` parity.
package main

import (
	"os"

	"github.com/magraef/kiln/internal/krmfn/applyfeature"
	"github.com/magraef/kiln/internal/krmfn/standalone"
)

func main() {
	os.Exit(standalone.Run(
		"apply-feature",
		"Evaluate Kiln ApplyFeature functionConfigs against FeatureDefinitions",
		applyfeature.New(),
	))
}
