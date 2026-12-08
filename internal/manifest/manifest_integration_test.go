//go:build integration

package manifest

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/storage"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// TestCommitGCS runs the commit contract against fake-gcs-server: the CAS is
// the emulator's ifGenerationMatch, not a mock.
func TestCommitGCS(t *testing.T) {
	if os.Getenv("STORAGE_EMULATOR_HOST") == "" {
		t.Fatal("STORAGE_EMULATOR_HOST must be set for GCS integration tests")
	}
	ctx := t.Context()
	client, err := storage.NewClient(ctx, storage.WithJSONReads())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	bucket := fmt.Sprintf("routerewind-manifest-%d", time.Now().UnixNano())
	if err := client.Bucket(bucket).Create(ctx, "test-project", nil); err != nil {
		t.Fatal(err)
	}
	st, err := store.NewGCS(ctx, bucket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if names, err := st.List(c, ""); err == nil {
			for _, n := range names {
				_ = st.Delete(c, n)
			}
		}
		_ = client.Bucket(bucket).Delete(c)
	})
	runCommitContract(t, st)
}
