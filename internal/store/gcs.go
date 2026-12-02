package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

// GCS is a Store backed by a single Google Cloud Storage bucket.
// It uses cloud.google.com/go/storage, which honours STORAGE_EMULATOR_HOST.
type GCS struct {
	client *storage.Client
	bucket *storage.BucketHandle
}

// NewGCS creates a GCS Store for the named bucket.
func NewGCS(ctx context.Context, bucket string) (*GCS, error) {
	if bucket == "" {
		return nil, errors.New("store: gcs bucket must not be empty")
	}
	client, err := storage.NewClient(ctx, storage.WithJSONReads())
	if err != nil {
		return nil, fmt.Errorf("store: gcs client: %w", err)
	}
	return &GCS{
		client: client,
		bucket: client.Bucket(bucket),
	}, nil
}

// Close closes the underlying GCS client.
func (g *GCS) Close() error {
	return g.client.Close()
}

// Attrs returns the size and generation of name.
func (g *GCS) Attrs(ctx context.Context, name string) (Attrs, error) {
	clean, err := cleanName(name)
	if err != nil {
		return Attrs{}, err
	}
	oa, err := g.bucket.Object(clean).Attrs(ctx)
	if err != nil {
		return Attrs{}, mapGCSError("attrs", clean, err, ErrPrecondition)
	}
	return Attrs{Size: oa.Size, Generation: oa.Generation}, nil
}

// ReaderAt returns a ReaderAtCloser backed by per-ReadAt GCS range requests.
func (g *GCS) ReaderAt(ctx context.Context, name string) (ReaderAtCloser, Attrs, error) {
	attrs, err := g.Attrs(ctx, name)
	if err != nil {
		return nil, Attrs{}, err
	}
	clean, _ := cleanName(name)
	return &gcsReaderAt{
		ctx:  ctx,
		obj:  g.bucket.Object(clean).Generation(attrs.Generation),
		size: attrs.Size,
	}, attrs, nil
}

type gcsReaderAt struct {
	ctx  context.Context //nolint:containedctx // bounds the ReaderAt calls opened by Load
	obj  *storage.ObjectHandle
	size int64
}

func (r *gcsReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("store: negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		return 0, fmt.Errorf("store: read range: %w", err)
	}
	want := min(int64(len(p)), r.size-off)
	rc, err := r.obj.NewRangeReader(r.ctx, off, want)
	if err != nil {
		return 0, mapGCSError("range read", "", err, ErrPrecondition)
	}
	defer func() { _ = rc.Close() }()

	n, err := io.ReadFull(rc, p[:want])
	if err != nil {
		return n, fmt.Errorf("store: range read: %w", err)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *gcsReaderAt) Close() error { return nil }

// Read downloads the entire contents of name.
func (g *GCS) Read(ctx context.Context, name string) ([]byte, Attrs, error) {
	clean, err := cleanName(name)
	if err != nil {
		return nil, Attrs{}, err
	}
	rc, err := g.bucket.Object(clean).NewReader(ctx)
	if err != nil {
		return nil, Attrs{}, mapGCSError("read", clean, err, ErrPrecondition)
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, Attrs{}, fmt.Errorf("store: read %s: %w", clean, err)
	}
	return data, Attrs{Size: int64(len(data)), Generation: rc.Attrs.Generation}, nil
}

// Create uploads a new object in a single request, failing with ErrExists if
// the object already exists.
func (g *GCS) Create(ctx context.Context, name string, r io.Reader) (Attrs, error) {
	clean, err := cleanName(name)
	if err != nil {
		return Attrs{}, err
	}
	w := g.bucket.Object(clean).If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	w.ChunkSize = 0
	if _, err := io.Copy(w, r); err != nil {
		_ = w.Close()
		return Attrs{}, mapGCSError("create", clean, err, ErrExists)
	}
	if err := w.Close(); err != nil {
		return Attrs{}, mapGCSError("create", clean, err, ErrExists)
	}
	oa := w.Attrs()
	return Attrs{Size: oa.Size, Generation: oa.Generation}, nil
}

// WriteIfGeneration writes data when the object's generation matches gen
// (gen == 0 requires that the object does not exist).
func (g *GCS) WriteIfGeneration(ctx context.Context, name string, gen int64, data []byte) (Attrs, error) {
	clean, err := cleanName(name)
	if err != nil {
		return Attrs{}, err
	}
	if gen < 0 {
		return Attrs{}, fmt.Errorf("store: write %s: negative generation %d: %w", clean, gen, ErrPrecondition)
	}
	var cond storage.Conditions
	if gen == 0 {
		cond.DoesNotExist = true
	} else {
		cond.GenerationMatch = gen
	}
	w := g.bucket.Object(clean).If(cond).NewWriter(ctx)
	w.ChunkSize = 0
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return Attrs{}, mapGCSError("write", clean, err, ErrPrecondition)
	}
	if err := w.Close(); err != nil {
		return Attrs{}, mapGCSError("write", clean, err, ErrPrecondition)
	}
	oa := w.Attrs()
	return Attrs{Size: oa.Size, Generation: oa.Generation}, nil
}

// Delete deletes name from the bucket.
func (g *GCS) Delete(ctx context.Context, name string) error {
	clean, err := cleanName(name)
	if err != nil {
		return err
	}
	if err := g.bucket.Object(clean).Delete(ctx); err != nil {
		return mapGCSError("delete", clean, err, ErrPrecondition)
	}
	return nil
}

// List returns sorted object names matching prefix.
func (g *GCS) List(ctx context.Context, prefix string) ([]string, error) {
	it := g.bucket.Objects(ctx, &storage.Query{Prefix: prefix})
	var names []string
	for {
		oa, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("store: list %q: %w", prefix, err)
		}
		names = append(names, oa.Name)
	}
	slices.Sort(names)
	return names, nil
}

func mapGCSError(op, name string, err error, on412 error) error {
	prefix := "store: " + op
	if name != "" {
		prefix += " " + name
	}
	if errors.Is(err, storage.ErrObjectNotExist) {
		return fmt.Errorf("%s: %w", prefix, ErrNotFound)
	}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		switch ge.Code {
		case http.StatusNotFound:
			return fmt.Errorf("%s: %w", prefix, ErrNotFound)
		case http.StatusPreconditionFailed:
			return fmt.Errorf("%s: %w", prefix, on412)
		}
	}
	return fmt.Errorf("%s: %w", prefix, err)
}
