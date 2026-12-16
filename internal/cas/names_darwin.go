package cas

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// Check before opening files for concurrent restore. APFS volumes may
// distinguish case, but never distinguish canonically equivalent names.
func checkRestoreNames(out string, entries map[string]ManifestEntry) error {
	for _, fold := range []bool{true, false} {
		seen := make(map[string]string, len(entries))
		for name := range entries {
			key := norm.NFD.String(name)
			if fold {
				key = strings.ToLower(key)
			}
			if prev, ok := seen[key]; ok {
				if fold {
					sensitive, err := caseSensitive(out)
					if err != nil {
						return err
					}
					if sensitive {
						break
					}
				}
				return fmt.Errorf("paths %q and %q collide on this volume", prev, name)
			}
			seen[key] = name
		}
		if len(seen) == len(entries) {
			return nil
		}
	}
	return nil
}

func caseSensitive(out string) (bool, error) {
	probe, err := os.MkdirTemp(out, ".case-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(probe)
	if err = os.Mkdir(filepath.Join(probe, "a"), 0700); err != nil {
		return false, err
	}
	_, err = os.Stat(filepath.Join(probe, "A"))
	if os.IsNotExist(err) {
		return true, nil
	}
	return false, err
}
