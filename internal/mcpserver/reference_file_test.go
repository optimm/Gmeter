package mcpserver

import (
	"io"
	"path/filepath"
	"testing"
)

func TestReferenceFileReplacementWhileOpen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reference.json")
	const original = `{"commit":"original"}`
	const replacement = `{"commit":"replacement"}`
	if err := writePrivateFile(dir, path, []byte(original), renameReferenceFile); err != nil {
		t.Fatal(err)
	}
	reader, err := openReferenceFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	if err := writePrivateFile(dir, path, []byte(replacement), renameReferenceFile); err != nil {
		t.Fatal(err)
	}
	if raw, err := io.ReadAll(reader); err != nil || string(raw) != original {
		t.Fatalf("existing reader returned %q, %v, want %q", raw, err, original)
	}
	if raw, err := readReferenceFile(path); err != nil || string(raw) != replacement {
		t.Fatalf("new reader returned %q, %v, want %q", raw, err, replacement)
	}
}
