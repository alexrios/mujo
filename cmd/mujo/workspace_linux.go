package main

import (
	"mujo/internal/cas"
	"mujo/internal/overlay"
)

func (m wsMeta) fork() error {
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
