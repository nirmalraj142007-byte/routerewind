// Package manifest is the generation manifest (blueprint §8) and its commit
// protocol: a JSON object written only by compare-and-swap on the store's
// object generation (R21), so that of two jobs that read the same manifest
// exactly one publishes.
package manifest

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// Schema is the manifest schema this code reads and writes.
const Schema = 1

// MaxPrevious is how many generations before the current one a manifest keeps.
const MaxPrevious = 2

// Name is the manifest's object name under an environment prefix.
func Name(env string) string { return env + "/manifest.json" }

// SegmentName is the object name of generation gen's segment, sum its SHA-256.
func SegmentName(env string, gen uint64, sum [32]byte) string {
	return fmt.Sprintf("segments/%s/gen-%08d-%s.rrwd", env, gen, hex.EncodeToString(sum[:6]))
}

// StateName is the object name of generation gen's reducer state.
func StateName(env string, gen uint64, sum [32]byte) string {
	return fmt.Sprintf("state/%s/state-gen-%08d-%s.bin", env, gen, hex.EncodeToString(sum[:6]))
}

// GenRef binds one generation's segment and reducer state (R10).
type GenRef struct {
	Gen              uint64    `json:"gen"`
	Segment          string    `json:"segment"`
	SegmentCRC       uint32    `json:"segment_crc"` // CRC-32C of the whole object
	State            string    `json:"state"`
	StateCRC         uint32    `json:"state_crc"` // CRC-32C of the whole object
	SHA256           string    `json:"sha256"`    // of the segment object, hex
	ChangesIndexed   int64     `json:"changes_indexed"`
	UpdatesProcessed int64     `json:"updates_processed"`
	CreatedAt        time.Time `json:"created_at"`
}

// Cursor is the last input file applied.
type Cursor struct {
	File string    `json:"file"`
	Time time.Time `json:"time"`
}

// Manifest names the current generation and up to MaxPrevious before it.
type Manifest struct {
	Schema      int       `json:"schema"`
	Collector   string    `json:"collector"`
	Peers       []string  `json:"peers"`
	WindowDays  int       `json:"window_days"`
	Current     GenRef    `json:"current"`
	Previous    []GenRef  `json:"previous"` // newest first
	InputCursor Cursor    `json:"input_cursor"`
	GapsTotal   int       `json:"gaps_total"`
	UpdatedAt   time.Time `json:"updated_at"`
	CodeVersion string    `json:"code_version"`
}

// ErrInvalid is returned (wrapped) by Validate.
var ErrInvalid = errors.New("manifest: invalid")

// Validate checks the schema, the current generation and the chain of
// previous ones: each is one older than the one before it, at most
// MaxPrevious of them.
func (m Manifest) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
	}
	switch {
	case m.Schema != Schema:
		return bad("schema %d, want %d", m.Schema, Schema)
	case m.Current.Gen == 0:
		return bad("no current generation")
	case m.Current.Segment == "" || m.Current.State == "":
		return bad("generation %d lacks a segment or state object", m.Current.Gen)
	case len(m.Previous) > MaxPrevious:
		return bad("%d previous generations, at most %d", len(m.Previous), MaxPrevious)
	case m.WindowDays <= 0:
		return bad("window of %d days", m.WindowDays)
	}
	want := m.Current.Gen
	for i, p := range m.Previous {
		want--
		if p.Gen != want {
			return bad("previous[%d] is generation %d, want %d", i, p.Gen, want)
		}
	}
	return nil
}

// Read reads the manifest and the object generation it was read at, the CAS
// token for Commit. A missing manifest is the zero Manifest at generation 0.
// A manifest that exists must decode and validate.
func Read(ctx context.Context, st store.Store, name string) (Manifest, int64, error) {
	b, attrs, err := st.Read(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return Manifest{}, 0, nil
	}
	if err != nil {
		return Manifest{}, 0, fmt.Errorf("manifest: read: %w", err)
	}
	m, err := decode(b)
	if err != nil {
		return Manifest{}, 0, err
	}
	return m, attrs.Generation, nil
}

func decode(b []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("manifest: decode: %w", err)
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// Encode returns m as written: indented JSON with a final newline.
func Encode(m Manifest) ([]byte, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("manifest: encode: %w", err)
	}
	return append(b, '\n'), nil
}

// Commit writes m if the manifest is still at object generation expectGen (0:
// it must not exist). When another writer got there first the error wraps
// store.ErrPrecondition.
//
// A retry after a lost response is idempotent: when the write fails with
// ErrPrecondition or ErrExists, Commit re-reads the manifest, and if it holds
// exactly m (this commit landed before its response was lost) it returns nil.
func Commit(ctx context.Context, st store.Store, name string, m Manifest, expectGen int64) error {
	if err := m.Validate(); err != nil {
		return err
	}
	b, err := Encode(m)
	if err != nil {
		return err
	}
	_, err = st.WriteIfGeneration(ctx, name, expectGen, b)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrPrecondition) && !errors.Is(err, store.ErrExists) {
		return fmt.Errorf("manifest: commit: %w", err)
	}
	cur, _, rerr := st.Read(ctx, name)
	if rerr == nil && bytes.Equal(cur, b) {
		return nil // ours, landed on an earlier attempt
	}
	return fmt.Errorf("manifest: commit at generation %d: %w", expectGen, store.ErrPrecondition)
}
