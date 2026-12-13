// Package static embeds the vendored frontend assets for the Kiln controller UI.
package static

import "embed"

// FS holds the embedded static CSS and JS assets served under /static/.
//
//go:embed pico.min.css kiln.css htmx.min.js sse.js logo.png
var FS embed.FS
