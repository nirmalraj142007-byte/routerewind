package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"slices"
	"testing"
)

// maxFuzzInput bounds fuzz inputs: with it Load allocates at most the input's
// size in arrays plus bart's nodes for a few thousand prefixes, well inside
// the budget.
const (
	maxFuzzInput = 64 << 10
	maxFuzzAlloc = 64 << 20
)

// FuzzLoad loads the input as it is and, because few mutations survive a
// CRC-32C, again with the checksums made right.
func FuzzLoad(f *testing.F) {
	good := mustWrite(f, tiny(f))
	f.Add(good)
	var v1 bytes.Buffer
	if _, _, err := write(&v1, tiny(f), meta, version1); err != nil {
		f.Fatal(err)
	}
	f.Add(v1.Bytes())
	for _, n := range []int{0, 3, headerSize - 1, headerSize, 100, headerSize + numSections*entrySize, len(good) / 2, len(good) - 1} {
		f.Add(good[:n])
	}
	for _, at := range []int{0, 4, atP, atE, 40, 70, atOffset(0), atLength(0), atOffset(3), atLength(3), 240, 264, 272, 290, 320, 340, 370} {
		b := bytes.Clone(good)
		b[at] ^= 0x81
		f.Add(b)
	}
	f.Add(put32(good, atE, MaxEvents))
	f.Add(put32(good, atP, MaxPrefixes))
	f.Add(put64(good, atLength(3), 1<<40))
	f.Add(append(bytes.Clone(good), "trailing"...))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}
		fuzzLoad(t, data)
		if len(data) >= headerSize+numSections*entrySize {
			data = bytes.Clone(data)
			refreshCRC(data)
			fuzzLoad(t, data)
		}
	})
}

func fuzzLoad(t *testing.T, data []byte) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ix, st, err := Load(context.Background(), bytes.NewReader(data), int64(len(data)))
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > maxFuzzAlloc {
		t.Fatalf("allocated %d bytes for %d", got, len(data))
	}
	if st.Bytes > int64(len(data)) {
		t.Fatalf("read %d bytes of %d", st.Bytes, len(data))
	}
	if err != nil {
		if ix != nil {
			t.Fatalf("an index and %v", err)
		}
		return
	}
	// What loads is consistent enough to write, and loads again the same.
	if len(ix.Lens) != len(ix.Prefixes) || len(ix.Off) != len(ix.Prefixes)+1 || int(ix.Off[len(ix.Prefixes)]) != len(ix.Ev) {
		t.Fatalf("inconsistent: %d prefixes, %d lens, %d off, %d events", len(ix.Prefixes), len(ix.Lens), len(ix.Off), len(ix.Ev))
	}
	if err := ix.CheckForest(); err != nil {
		t.Fatalf("loaded a bad forest: %v", err)
	}
	var buf bytes.Buffer
	m := Meta{Gen: binary.LittleEndian.Uint64(data[6:]), CodeVersion: [20]byte(data[50:70])}
	if _, _, err := Write(&buf, ix, m); err != nil {
		t.Fatalf("write what was loaded: %v", err)
	}
	again, _, err := loadBytes(buf.Bytes())
	if err != nil {
		t.Fatalf("load what was written: %v", err)
	}
	if again.SHA256() != ix.SHA256() || again.Gen != ix.Gen || !slices.Equal(again.Parent, ix.Parent) {
		t.Fatal("another index after a round trip")
	}
}
