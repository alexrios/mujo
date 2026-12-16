package main

import (
	"fmt"
	"os"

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
