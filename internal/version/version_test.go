package version

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const sha = "8f7435f0773ef87dc5b60700fa06dbfaced9014d"

func TestPick(t *testing.T) {
	other := strings.Repeat("ab", 20)
	for _, c := range []struct {
		name, linked     string
		settings         map[string]string
		wantSHA, wantSrc string
	}{
		{"linker wins", sha, map[string]string{"vcs.revision": other, "vcs.modified": "false"}, sha, SourceLinker},
		{"clean build info", "", map[string]string{"vcs.revision": other, "vcs.modified": "false"}, other, SourceBuildInfo},
		{"modified tree", "", map[string]string{"vcs.revision": other, "vcs.modified": "true"}, "", ""},
		{"bad linker value falls back", "HEAD", map[string]string{"vcs.revision": other, "vcs.modified": "false"}, other, SourceBuildInfo},
		{"short sha", sha[:12], nil, "", ""},
		{"upper case", strings.ToUpper(sha), nil, "", ""},
		{"nothing", "", nil, "", ""},
	} {
		if got, src := pick(c.linked, c.settings); got != c.wantSHA || src != c.wantSrc {
			t.Errorf("%s: pick = %q, %q; want %q, %q", c.name, got, src, c.wantSHA, c.wantSrc)
		}
	}
}

// TestLinkerFlag builds a program with the exact -ldflags the Dockerfile
// uses, without VCS stamping (as in the image, which has no .git), and checks
// that Revision reports the linked SHA.
func TestLinkerFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary")
	}
	dir := t.TempDir()
	main := `package main

import (
	"fmt"

	"github.com/nirmalraj142007-byte/routerewind/internal/version"
)

func main() { fmt.Println(version.Revision()) }
`
	// Inside the module, so the internal package is importable.
	src := filepath.Join("testdata", "linkcheck")
	if err := os.MkdirAll(src, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll("testdata") })
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(main), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "linkcheck")
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command on PATH")
	}
	build := exec.Command(gobin, "build", "-buildvcs=false", "-trimpath", //nolint:gosec // fixed arguments
		"-ldflags", "-s -w -X github.com/nirmalraj142007-byte/routerewind/internal/version.revision="+sha,
		"-o", bin, "./"+filepath.ToSlash(src))
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin).Output() //nolint:gosec // the binary just built
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != sha+" "+SourceLinker {
		t.Fatalf("linked binary reports %q, want %q", got, sha+" "+SourceLinker)
	}
}
