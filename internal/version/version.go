// Package version reports the git commit a binary was built from: the code
// version recorded in every manifest and segment header, and shown by
// /v1/meta.
//
// Images are built without .git, so Go's own VCS stamp is absent there; the
// build passes the commit instead:
//
//	go build -ldflags "-X github.com/nirmalraj142007-byte/routerewind/internal/version.revision=$(git rev-parse HEAD)"
//
// (the Dockerfile does this from its CODE_VERSION build argument).
package version

import (
	"runtime/debug"
	"strings"
)

// revision is the commit set by the linker (-X). It is assigned only at link
// time and never written at run time: in effect a constant.
var revision string

// Sources of a revision.
const (
	SourceLinker    = "ldflags"   // -X at link time
	SourceBuildInfo = "buildinfo" // Go's VCS stamp of a clean tree
)

// Revision returns the commit, a 40-digit lowercase hex SHA, and where it came
// from: the linker's value if it is a valid SHA, otherwise Go's VCS stamp if
// the tree was clean. It returns "", "" when the commit is unknown, or the
// binary was built from a modified tree.
func Revision() (sha, source string) {
	settings := map[string]string{}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			settings[s.Key] = s.Value
		}
	}
	return pick(revision, settings)
}

func pick(linked string, settings map[string]string) (sha, source string) {
	if Valid(linked) {
		return linked, SourceLinker
	}
	if rev := settings["vcs.revision"]; Valid(rev) && settings["vcs.modified"] == "false" {
		return rev, SourceBuildInfo
	}
	return "", ""
}

// Valid reports whether s is a full git SHA-1: 40 lowercase hex digits.
func Valid(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}
