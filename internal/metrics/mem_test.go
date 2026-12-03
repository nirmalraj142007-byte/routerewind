package metrics

import "testing"

func TestMeasureBytes(t *testing.T) {
	const n = 8 << 20
	v, got, err := MeasureBytes(func() []byte { return make([]byte, n) })
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != n || got < n || got > 2*n {
		t.Errorf("MeasureBytes of %d bytes = %d", n, got)
	}

}
