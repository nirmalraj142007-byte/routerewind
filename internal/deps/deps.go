//go:build tools

// Package deps pins the project's approved third-party modules in go.mod
// before any production code imports them, so `go mod tidy` keeps them.
package deps

import (
	_ "cloud.google.com/go/storage"
	_ "github.com/gaissmai/bart"
	_ "github.com/osrg/gobgp/v3/pkg/packet/mrt"
	_ "golang.org/x/sync/errgroup"
	_ "pgregory.net/rapid"
)
