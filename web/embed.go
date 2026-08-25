// Package web holds the explorer's single-page UI, compiled into the binary so
// `go build` produces one self-contained artifact.
package web

import "embed"

// Files contains the static assets served at the root of the HTTP server.
//
//go:embed index.html app.js styles.css
var Files embed.FS
