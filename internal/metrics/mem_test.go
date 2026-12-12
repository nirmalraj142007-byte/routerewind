package metrics

import "testing"

func TestMeasureBytes(t *testing.T) {
	const n = 8 << 20
	v, got, err := MeasureBytes(func() []byte { return make([]byte, n) })
	if err != nil {
		t.Fatal(err)
	}
	// The runtime may count a few bytes of the allocation elsewhere (seen:
	// 16 bytes short under -race in CI), so allow a page of slack below n.
	if len(v) != n || got < n-4096 || got > 2*n {
		t.Errorf("MeasureBytes of %d bytes = %d", n, got)
	}

}
