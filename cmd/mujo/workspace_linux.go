package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"mujo/internal/cas"
	"mujo/internal/overlay"
)

func (m wsMeta) acquire(_ map[string]any, _ wakeFunc) error {
	return (&overlay.FuseOverlay{LowerDirs: m.LowerDirs, UpperDir: m.UpperDir, WorkDir: m.WorkDir, MergedDir: m.MergedDir}).Mount()
}

func (m wsMeta) freeze(out string) (*overlay.FreezeReport, error) {
	return overlay.Freeze(m.UpperDir, out)
}

func (m wsMeta) unmount() error {
	return (&overlay.FuseOverlay{MergedDir: m.MergedDir}).Unmount()
}

func restoreBase(st *cas.LocalCAS, commit, path string) error {
	_, err := st.Restore(commit, path, "")
	return err
}

func discardWorkspace(ws string, _ map[string]any, _ wakeFunc) error {
	mb, err := os.ReadFile(filepath.Join(ws, "ws.json"))
	if err == nil {
		var meta wsMeta
		if json.Unmarshal(mb, &meta) == nil && meta.MergedDir != "" {
			if err := meta.unmount(); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(ws)
}

func maintain(string) error { return fmt.Errorf("APFS requires macOS") }
