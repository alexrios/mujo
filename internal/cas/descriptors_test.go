package cas

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPackReaderEvictsAndReopens(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "packs"), 0755); err != nil {
		t.Fatal(err)
	}
	p := newPackReaderCache(root, nil)
	defer p.close()
	p.maxFiles = 1
	for _, id := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(root, "packs", id+".pack"), []byte(id), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b", "a"} {
		var buf [1]byte
		if err := p.readAt(id, buf[:], 0); err != nil || string(buf[:]) != id || len(p.files) != 1 {
			t.Fatalf("read %s: %q, %d open packs, %v", id, buf, len(p.files), err)
		}
	}
}
