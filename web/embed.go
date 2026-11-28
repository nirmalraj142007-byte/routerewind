// Package web holds the built frontend console, embedded into the server
// binary. Run `make web` to populate dist/ before building for release.
package web

import "embed"

// Dist holds the Vite build output under the "dist" directory.
//
//go:embed all:dist
var Dist embed.FS
