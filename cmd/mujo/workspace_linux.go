package main

import (
	"fmt"
	"os"

	"mujo/internal/overlay"
)

func (m wsMeta) acquire(_ map[string]any, _ wakeFunc) error {
	return (&overlay.FuseOverlay{LowerDirs: m.LowerDirs, UpperDir: m.UpperDir, WorkDir: m.WorkDir, MergedDir: m.MergedDir}).Mount()
}

func (m wsMeta) freeze(out string, excludes map[string]struct{}) (*overlay.FreezeReport, error) {
	return overlay.FreezeWithExcludes(m.UpperDir, out, excludes)
}

func (m wsMeta) unmount() error {
	return (&overlay.FuseOverlay{MergedDir: m.MergedDir}).Unmount()
}

func discardWorkspace(ws string, _ map[string]any, _ wakeFunc) error {
	meta, err := readWorkspace(ws)
	if err != nil {
		return err
	}
	if err := meta.unmount(); err != nil {
		return err
	}
	return os.RemoveAll(ws)
}

func maintain(string) error { return fmt.Errorf("APFS requires macOS") }

func (m *wsMeta) acquireLayers(result map[string]any, wake wakeFunc, layers []string) ([]string, error) {
	if len(layers) == 0 {
		return nil, m.acquire(result, wake)
	}
	deps := ""
	if len(m.LowerDirs) > 1 {
		deps = m.LowerDirs[1]
	}
	paths, err := overlay.CollectOverlayIgnorePaths(m.LowerDirs[0], deps, layers)
	if err != nil {
		return nil, err
	}
	m.LowerDirs = overlay.BuildLowerDirs(m.LowerDirs[0], deps, layers)
	return paths, m.acquire(result, wake)
}

func (m wsMeta) rollback() {
	if m.unmount() == nil {
		for _, p := range []string{m.MergedDir, m.WorkDir, m.UpperDir} {
			_ = os.Remove(p)
		}
	}
}
