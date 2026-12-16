package cas

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCollisionOnRestore(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "probe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(root, "PROBE"))
	collision := checkRestoreNames(root, map[string]ManifestEntry{"Name": {}, "name": {}})
	if (err == nil) != (collision != nil) {
		t.Fatalf("probe: %v, collision: %v", err, collision)
	}
	if checkRestoreNames(root, map[string]ManifestEntry{"é": {}, "e\u0301": {}}) == nil {
		t.Fatal("normalization collision accepted")
	}
}
