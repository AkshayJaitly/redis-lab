// Package docs embeds the static playground that GitHub Pages publishes, so
// the same binary can serve it locally at /playground/ for previewing.
package docs

import "embed"

// Files contains the published playground site.
//
//go:embed index.html assets
var Files embed.FS
