//go:build integration

package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/storage"
)

func TestGCSStoreIntegration(t *testing.T) {
	if os.Getenv("STORAGE_EMULATOR_HOST") == "" {
		t.Fatal("STORAGE_EMULATOR_HOST must be set for GCS integration tests")
	}

	ctx := t.Context()
	client, err := storage.NewClient(ctx, storage.WithJSONReads())
	if err != nil {
		t.Fatalf("storage.NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	bucket := fmt.Sprintf("routerewind-test-%d", time.Now().UnixNano())
	if err := client.Bucket(bucket).Create(ctx, "test-project", nil); err != nil {
		t.Fatalf("create bucket %s: %v", bucket, err)
	}

	st, err := NewGCS(ctx, bucket)
	if err != nil {
		t.Fatalf("NewGCS: %v", err)
	}
	defer func() { _ = st.Close() }()

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		names, err := st.List(cleanCtx, "")
		if err == nil {
			for _, name := range names {
				_ = st.Delete(cleanCtx, name)
			}
		}
		_ = client.Bucket(bucket).Delete(cleanCtx)
	})

	runCASAndStoreContract(t, st)
}
