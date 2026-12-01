package reduce

import (
	"slices"
	"testing"
)

func TestInterner(t *testing.T) {
	in := NewInterner()
	if in.Len() != 1 {
		t.Fatalf("empty interner Len = %d, want 1", in.Len())
	}
	if got := in.Intern(nil); got != 0 {
		t.Fatalf("Intern(nil) = %d, want 0", got)
	}
	if got := in.Intern([]uint32{}); got != 0 {
		t.Fatalf("Intern([]) = %d, want 0", got)
	}
	if got := in.Set(0); len(got) != 0 {
		t.Fatalf("Set(0) = %v, want empty", got)
	}
	if got := in.Set(999); got != nil {
		t.Fatalf("Set(999) = %v, want nil", got)
	}

	id1 := in.Intern([]uint32{64500})
	if id1 != 1 {
		t.Fatalf("first non-empty id = %d, want 1", id1)
	}
	id2 := in.Intern([]uint32{100, 200})
	if id2 != 2 {
		t.Fatalf("second id = %d, want 2", id2)
	}
	if got := in.Intern([]uint32{100, 200}); got != id2 {
		t.Fatalf("repeat Intern([100,200]) = %d, want %d", got, id2)
	}

	// Large set (> 4 ASNs, exercises heap key path).
	large := []uint32{1, 2, 3, 4, 5, 6}
	id3 := in.Intern(large)
	if id3 != 3 {
		t.Fatalf("third id = %d, want 3", id3)
	}
	if got := in.Intern([]uint32{1, 2, 3, 4, 5, 6}); got != id3 {
		t.Fatalf("repeat large Intern = %d, want %d", got, id3)
	}
	if in.Len() != 4 {
		t.Fatalf("Len = %d, want 4", in.Len())
	}

	// Input slice mutation must not corrupt stored sets.
	large[0] = 9999
	if got := in.Set(id3); !slices.Equal(got, []uint32{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("Set(%d) after caller mutation = %v, want [1 2 3 4 5 6]", id3, got)
	}

	// Returned slice mutation must not corrupt stored sets.
	got := in.Set(id2)
	got[0] = 8888
	if got2 := in.Set(id2); !slices.Equal(got2, []uint32{100, 200}) {
		t.Fatalf("Set(%d) after output mutation = %v, want [100 200]", id2, got2)
	}
}

func TestInternerDeterministic(t *testing.T) {
	inputs := [][]uint32{
		nil,
		{6939},
		{293, 6939},
		{6939},
		{10297},
		{293, 6939, 10297, 37100, 42013},
		{293, 6939},
	}
	run := func() []uint32 {
		in := NewInterner()
		ids := make([]uint32, len(inputs))
		for i, s := range inputs {
			ids[i] = in.Intern(s)
		}
		return ids
	}
	a := run()
	b := run()
	if !slices.Equal(a, b) {
		t.Fatalf("non-deterministic interner IDs: %v vs %v", a, b)
	}
	want := []uint32{0, 1, 2, 1, 3, 4, 2}
	if !slices.Equal(a, want) {
		t.Fatalf("ids = %v, want %v", a, want)
	}
}

func TestInternerPanicsOnInvalidInput(t *testing.T) {
	for _, bad := range [][]uint32{{2, 1}, {5, 5}, {1, 3, 3}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Intern(%v) did not panic", bad)
				}
			}()
			NewInterner().Intern(bad)
		}()
	}
}
