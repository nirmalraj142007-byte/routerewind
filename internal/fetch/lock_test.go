package fetch

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLockRoundTripIsByteIdentical(t *testing.T) {
	orig, err := os.ReadFile("testdata/lock.json")
	if err != nil {
		t.Fatal(err)
	}
	l, err := ReadLock("testdata/lock.json")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "lock.json")
	if err := WriteLock(out, l); err != nil {
		t.Fatal(err)
	}
	got, err := readUnder(filepath.Dir(out), filepath.Base(out))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, orig) {
		t.Errorf("round trip changed the file:\n got:\n%s\nwant:\n%s", got, orig)
	}
}

func TestWriteLockIsCanonical(t *testing.T) {
	l := Lock{
		Collector: DefaultCollector,
		Windows:   map[string]Window{"w": {From: ts("2018-04-24T10:00:00+02:00"), To: ts("2018-04-24T10:15:00+02:00")}},
		Entries: []Entry{
			{URL: "u/b", Path: "b", SHA256: "bb", Bytes: 2},
			{URL: "u/a", Path: "a", SHA256: "aa", Bytes: 1},
		},
	}
	path := filepath.Join(t.TempDir(), "sub", "lock.json")
	if err := WriteLock(path, l); err != nil {
		t.Fatal(err)
	}
	got, err := readUnder(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "collector": "route-views2",
  "windows": {
    "w": {
      "from": "2018-04-24T08:00:00Z",
      "to": "2018-04-24T08:15:00Z"
    }
  },
  "entries": [
    {
      "url": "u/a",
      "path": "a",
      "sha256": "aa",
      "bytes": 1
    },
    {
      "url": "u/b",
      "path": "b",
      "sha256": "bb",
      "bytes": 2
    }
  ]
}
`
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if l.Entries[0].Path != "b" {
		t.Error("WriteLock reordered the caller's slice")
	}
	leftover, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp"))
	if len(leftover) != 0 {
		t.Errorf("temporary files left: %v", leftover)
	}
}

func TestLockMergeKeepsOldEntries(t *testing.T) {
	l := Lock{Entries: []Entry{
		{URL: "u/old", Path: "old", SHA256: "o1", Bytes: 1},
		{URL: "u/same", Path: "same", SHA256: "s1", Bytes: 1},
		{URL: "u/keep", Path: "keep", SHA256: "k1", Bytes: 1},
		{URL: "u/unhashed", Path: "unhashed"},
	}}
	l.Merge([]Entry{
		{URL: "u/new", Path: "new", SHA256: "n1", Bytes: 3},
		{URL: "u/same", Path: "same", SHA256: "s2", Bytes: 2}, // newer checksum wins
		{URL: "u/keep", Path: "keep"},                         // failed this run: keep old checksum
		{URL: "u/unhashed", Path: "unhashed", SHA256: "h", Bytes: 9},
	})
	want := []Entry{
		{URL: "u/old", Path: "old", SHA256: "o1", Bytes: 1},
		{URL: "u/same", Path: "same", SHA256: "s2", Bytes: 2},
		{URL: "u/keep", Path: "keep", SHA256: "k1", Bytes: 1},
		{URL: "u/unhashed", Path: "unhashed", SHA256: "h", Bytes: 9},
		{URL: "u/new", Path: "new", SHA256: "n1", Bytes: 3},
	}
	if !slices.Equal(l.Entries, want) {
		t.Errorf("merged:\n got %+v\nwant %+v", l.Entries, want)
	}
}

func TestReadLockErrors(t *testing.T) {
	_, err := ReadLock(filepath.Join(t.TempDir(), "nope.json"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing lock: err = %v, want fs.ErrNotExist", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"collector":"x","surprise":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLock(bad); err == nil {
		t.Error("unknown field accepted")
	}
}
