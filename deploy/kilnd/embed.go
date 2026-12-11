// Package kilnd embeds the deploy/kilnd Kpt package for zero-config `kiln bootstrap`.
package kilnd

import "embed"

// FS holds the complete deploy/kilnd Kpt package (Kptfile, CRDs, Namespace, RBAC, Deployment).
//
//go:embed Kptfile resources
var FS embed.FS
