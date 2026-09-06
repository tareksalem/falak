package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// TestTransfer_SingleFileArchive_RoundTrip guards the O11 replication bug:
// the checkpoint is exported as a single archive FILE (SnapshotPath is that
// file), but the transfer once walked it as a directory. filepath.Walk on a
// file yields the relative name ".", and the receiver — after EnsureDir'ing the
// archive path AS a directory — tried to os.Create that directory, failing with
// "open ...: is a directory". Every cross-node push failed → shortfall.
//
// This exercises the fix end to end through the file helpers: names are taken
// relative to the leaf's PARENT (so the archive travels under its real base
// name), and the receiver writes into the parent dir — reproducing a
// slash-bearing tag (docker.io/library/nginx:alpine), the exact live case.
func TestTransfer_SingleFileArchive_RoundTrip(t *testing.T) {
	const (
		capsuleID = "cap123"
		tag       = "docker.io/library/nginx:alpine"
	)
	payload := []byte("fake CRIU checkpoint archive bytes \x00\x01\x02")

	// --- Holder side: a single-file snapshot at .../<cap>/<tag> ---
	srcRoot := t.TempDir()
	srcLeaf := filepath.Join(srcRoot, capsuleID, tag)
	if err := os.MkdirAll(filepath.Dir(srcLeaf), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcLeaf, payload, 0600); err != nil {
		t.Fatal(err)
	}

	// Sender: names relative to the leaf's PARENT (the fix).
	sendRoot := filepath.Dir(srcLeaf)
	files, totalSize, checksum, err := collectFiles(srcLeaf, sendRoot)
	if err != nil {
		t.Fatalf("collectFiles: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("want 1 file, got %d: %+v", len(files), files)
	}
	if files[0].Name != filepath.Base(srcLeaf) {
		t.Fatalf("file name = %q, want %q (must NOT be \".\")", files[0].Name, filepath.Base(srcLeaf))
	}
	if files[0].Name == "." {
		t.Fatal("regression: file name is \".\" — the receiver cannot create it over the archive dir")
	}
	if totalSize != int64(len(payload)) {
		t.Fatalf("totalSize = %d, want %d", totalSize, len(payload))
	}

	var buf bytes.Buffer
	for _, f := range files {
		if err := sendFile(&buf, sendRoot, f); err != nil {
			t.Fatalf("sendFile: %v", err)
		}
	}

	// --- Receiver side: write relative to the leaf's PARENT (the fix) ---
	dstRoot := t.TempDir()
	dstLeaf := filepath.Join(dstRoot, capsuleID, tag)
	destPath := filepath.Dir(dstLeaf)
	if err := os.MkdirAll(destPath, 0700); err != nil {
		t.Fatal(err)
	}

	hasher := sha256.New()
	var got int64
	for i := 0; i < len(files); i++ {
		n, err := receiveFile(&buf, destPath, hasher)
		if err != nil {
			t.Fatalf("receiveFile: %v", err)
		}
		got += n
	}

	// The leaf must exist as a regular FILE with the exact bytes.
	info, err := os.Stat(dstLeaf)
	if err != nil {
		t.Fatalf("stat received leaf: %v", err)
	}
	if info.IsDir() {
		t.Fatal("received leaf is a directory, want a file")
	}
	gotBytes, err := os.ReadFile(dstLeaf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("received bytes mismatch: got %q, want %q", gotBytes, payload)
	}
	if got != int64(len(payload)) {
		t.Fatalf("received %d bytes, want %d", got, len(payload))
	}
	if h := hex.EncodeToString(hasher.Sum(nil)); h != checksum {
		t.Fatalf("checksum mismatch: got %s, want %s", h, checksum)
	}
}
