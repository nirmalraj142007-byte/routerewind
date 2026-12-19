package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func TestConflictsRev(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.NewDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	orig := []byte(`{"dataset":"incident-2018","generation":2,"ranking":"v2.3","n_ranked":2861,"total":1,"items":[{"rank":1,"addresses":256}]}`)
	if _, err := st.Create(ctx, "conflicts/incident-2018/gen-2.json", bytes.NewReader(orig)); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	args := []string{"-store", dir, "-dataset", "incident-2018", "-from", "gen-2.json", "-gen", "1", "-rev", "1", "-note", "wrong generation number", "-upload=false"}
	if err := runConflictsRev(ctx, args, io.Discard, log); err != nil {
		t.Fatal(err)
	}
	b, _, err := st.Read(ctx, "conflicts/incident-2018/gen-1.r1.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Generation, Revision uint64
		NRanked              int `json:"n_ranked"`
		Items                []map[string]any
		DerivedFrom          map[string]string `json:"derived_from"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Generation != 1 || doc.Revision != 1 || doc.NRanked != 2861 || len(doc.Items) != 1 || doc.DerivedFrom["object"] != "conflicts/incident-2018/gen-2.json" || doc.DerivedFrom["sha256"] == "" {
		t.Fatalf("re-issued file: %s", b)
	}
	// The source is kept, and running again with the same input is a no-op.
	if have, _, err := st.Read(ctx, "conflicts/incident-2018/gen-2.json"); err != nil || !bytes.Equal(have, orig) {
		t.Fatalf("source changed: %v", err)
	}
	if err := runConflictsRev(ctx, args, io.Discard, log); err != nil {
		t.Fatalf("second run: %v", err)
	}
	// A different note would need other bytes under the same name: refused.
	args[len(args)-2] = "other note"
	if err := runConflictsRev(ctx, args, io.Discard, log); err == nil {
		t.Fatal("re-issue with other bytes under an existing name succeeded")
	}
}
