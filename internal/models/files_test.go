package models

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func hashOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// fileServer serves "good" for every path and counts the requests.
func fileServer(t *testing.T, content string) (*httptest.Server, *int) {
	t.Helper()
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		io.WriteString(w, content)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func TestEnsureFileUsesCachedFileWithoutNetwork(t *testing.T) {
	srv, requests := fileServer(t, "good")
	path := filepath.Join(t.TempDir(), "model.safetensors")
	if err := os.WriteFile(path, []byte("good"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureFile(context.Background(), path, hashOf("good"), srv.URL); err != nil {
		t.Fatalf("ensureFile with a valid cached file: %v", err)
	}
	if *requests != 0 {
		t.Errorf("%d requests were made for a cached file, want none", *requests)
	}
}

func TestEnsureFileReplacesWrongFileAndChecksEveryLaterStart(t *testing.T) {
	srv, requests := fileServer(t, "good")
	path := filepath.Join(t.TempDir(), "model.safetensors")
	if err := os.WriteFile(path, []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureFile(context.Background(), path, hashOf("good"), srv.URL); err != nil {
		t.Fatalf("ensureFile with a wrong cached file: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "good" {
		t.Errorf("file is %q, %v, want the downloaded content", b, err)
	}
	if err := ensureFile(context.Background(), path, hashOf("good"), srv.URL); err != nil {
		t.Fatal(err)
	}
	if *requests != 1 {
		t.Errorf("%d requests, want 1: the second call must use the cache", *requests)
	}
}

func TestEnsureFileRejectsWrongDownload(t *testing.T) {
	srv, _ := fileServer(t, "corrupt")
	path := filepath.Join(t.TempDir(), "model.safetensors")
	err := ensureFile(context.Background(), path, hashOf("good"), srv.URL)
	if err == nil {
		t.Fatal("a download with the wrong sha256 was accepted")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("the rejected download was left at %s", path)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.part"))
	if len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestEnsureFileHonoursCancellation(t *testing.T) {
	srv, requests := fileServer(t, "good")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := filepath.Join(t.TempDir(), "model.safetensors")
	if err := ensureFile(ctx, path, hashOf("good"), srv.URL); err == nil {
		t.Fatal("a download with a cancelled context was accepted")
	}
	if *requests != 0 {
		t.Errorf("%d requests, want none", *requests)
	}
}

func TestEnsureModelsRefusesWrongHash(t *testing.T) {
	// The pinned hash belongs to another content, so the server's answer is
	// refused however often it is offered.
	srv, _ := fileServer(t, "not the model")
	url := srv.URL + "/repo/resolve/rev/config.json"
	path := filepath.Join(t.TempDir(), "config.json")
	if err := ensureFile(context.Background(), path, pinnedModels[0].files[0].sha256, url); err == nil {
		t.Fatal("a file with the wrong sha256 was accepted")
	}
}

func TestMissingModelFilesCountsAbsentFiles(t *testing.T) {
	root := t.TempDir()
	n, err := missingModelFiles(root)
	if err != nil || n != 6 {
		t.Fatalf("%d missing, %v; want 6, nil in an empty cache", n, err)
	}
}
