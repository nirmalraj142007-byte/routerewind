package querygen

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
)

const (
	fileMagic   = "RRQY"
	fileVersion = uint16(1)
	headerSize  = 24
	recordSize  = 25
)

const (
	addrInvalid uint8 = 0
	addrV4      uint8 = 4
	addrV6      uint8 = 6
)

// Save writes qs and seed to path in a versioned, little-endian binary format.
// The write is atomic via a temporary file and rename.
func Save(path string, qs []oracle.Query, seed int64) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("querygen save: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("querygen save: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	bw := bufio.NewWriterSize(tmp, 64*1024)
	var hdr [headerSize]byte
	copy(hdr[:4], fileMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], fileVersion)
	binary.LittleEndian.PutUint16(hdr[6:8], 0)
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(seed)) //nolint:gosec // bit pattern of signed seed
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(len(qs)))
	if _, err := bw.Write(hdr[:]); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("querygen save: %w", err)
	}

	var rec [recordSize]byte
	for _, q := range qs {
		clear(rec[:])
		ip := q.IP.WithZone("")
		switch {
		case !ip.IsValid():
			rec[0] = addrInvalid
		case ip.Is4():
			rec[0] = addrV4
			a4 := ip.As4()
			copy(rec[1:5], a4[:])
		default:
			rec[0] = addrV6
			a16 := ip.As16()
			copy(rec[1:17], a16[:])
		}
		binary.LittleEndian.PutUint64(rec[17:25], uint64(q.T)) //nolint:gosec // bit pattern of Unix seconds
		if _, err := bw.Write(rec[:]); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("querygen save: %w", err)
		}
	}

	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("querygen save: %w", err)
	}
	if err := errors.Join(tmp.Chmod(0o644), tmp.Sync(), tmp.Close()); err != nil { //nolint:gosec // benchmark input file
		return fmt.Errorf("querygen save: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("querygen save: %w", err)
	}
	return nil
}

// Load reads a binary query file written by Save and returns the queries and seed.
func Load(path string) ([]oracle.Query, int64, error) {
	f, err := os.Open(path) //nolint:gosec // caller-supplied query file path
	if err != nil {
		return nil, 0, fmt.Errorf("querygen load: %w", err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("querygen load: %w", err)
	}

	var hdr [headerSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, 0, fmt.Errorf("querygen load header: %w", err)
	}
	if string(hdr[:4]) != fileMagic {
		return nil, 0, fmt.Errorf("querygen load: bad magic %q", hdr[:4])
	}
	if ver := binary.LittleEndian.Uint16(hdr[4:6]); ver != fileVersion {
		return nil, 0, fmt.Errorf("querygen load: unsupported version %d", ver)
	}
	if flags := binary.LittleEndian.Uint16(hdr[6:8]); flags != 0 {
		return nil, 0, fmt.Errorf("querygen load: unsupported flags %d", flags)
	}
	seed := int64(binary.LittleEndian.Uint64(hdr[8:16])) //nolint:gosec // bit pattern of signed seed
	count := binary.LittleEndian.Uint64(hdr[16:24])
	if count > (math.MaxInt64-headerSize)/recordSize {
		return nil, 0, fmt.Errorf("querygen load: count %d overflows file size", count)
	}
	wantSize := int64(headerSize + count*recordSize) //nolint:gosec // checked above
	if fi.Size() != wantSize {
		return nil, 0, fmt.Errorf("querygen load: file size %d, want %d for %d queries", fi.Size(), wantSize, count)
	}

	qs := make([]oracle.Query, count)
	br := bufio.NewReaderSize(f, 64*1024)
	var rec [recordSize]byte
	for i := range qs {
		if _, err := io.ReadFull(br, rec[:]); err != nil {
			return nil, 0, fmt.Errorf("querygen load record %d: %w", i, err)
		}
		var ip netip.Addr
		switch rec[0] {
		case addrInvalid:
		case addrV4:
			ip = netip.AddrFrom4([4]byte(rec[1:5]))
		case addrV6:
			ip = netip.AddrFrom16([16]byte(rec[1:17]))
		default:
			return nil, 0, fmt.Errorf("querygen load record %d: bad addr kind %d", i, rec[0])
		}
		t := int64(binary.LittleEndian.Uint64(rec[17:25])) //nolint:gosec // bit pattern of Unix seconds
		qs[i] = oracle.Query{IP: ip, T: t}
	}
	return qs, seed, nil
}
