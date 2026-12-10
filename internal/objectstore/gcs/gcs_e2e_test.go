//go:build e2e

package gcs_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
	"github.com/KimNorgaard/margit/internal/objectstore/objectstoretest"
)

// endpoint returns the local fake-gcs-server from compose.yaml.
func endpoint() string {
	if e := os.Getenv("MARGIT_TEST_GCS_ENDPOINT"); e != "" {
		return e
	}
	return "http://127.0.0.1:4443"
}

// newBucket creates an empty bucket and returns a store for it.
func newBucket(t *testing.T) *gcs.Store {
	t.Helper()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	name := "test-" + hex.EncodeToString(b)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint()+"/storage/v1/b",
		bytes.NewReader([]byte(`{"name":"`+name+`"}`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create bucket: %s", resp.Status)
	}
	return gcs.New(http.DefaultClient, endpoint(), name)
}

func TestContract(t *testing.T) {
	objectstoretest.Run(t, func(t *testing.T) objectstoretest.Store {
		t.Helper()
		return newBucket(t)
	})
}

func TestProbe(t *testing.T) {
	if err := objectstore.Probe(t.Context(), newBucket(t)); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}
