package cas

import (
	"encoding/hex"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/zeebo/blake3"
)

type MergeConflict struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type MergeReport struct {
	Merged      bool            `json:"merged"`
	FastForward bool            `json:"fast_forward,omitempty"`
	Commit      string          `json:"commit,omitempty"`
	Branch      string          `json:"branch"`
	From        string          `json:"from"`
	LCA         string          `json:"lca"`
	Policy      string          `json:"policy"`
	Conflicts   []MergeConflict `json:"conflicts"`
	ElapsedMS   float64         `json:"elapsed_ms"`
}

func manifestParents(m *CommitManifest) []string {
	if len(m.Parents) > 0 {
		return m.Parents
	}
	if m.Parent != "" {
		return []string{m.Parent}
	}
	return nil
}

// FindLCA finds the lowest common ancestor of commitA and commitB in the commit DAG.
func (s *LocalCAS) FindLCA(commitA, commitB string) (string, error) {
	if commitA == commitB {
		return commitA, nil
	}
	ancA := make(map[string]int)
	qA := []string{commitA}
	ancA[commitA] = 0
	for len(qA) > 0 {
		cur := qA[0]
		qA = qA[1:]
		m, err := s.loadManifest(cur)
		if err != nil {
			return "", err
		}
		d := ancA[cur]
		for _, p := range manifestParents(m) {
			if _, seen := ancA[p]; !seen {
				ancA[p] = d + 1
				qA = append(qA, p)
			}
		}
	}

	visitedB := make(map[string]bool)
	qB := []string{commitB}
	visitedB[commitB] = true
	for len(qB) > 0 {
		cur := qB[0]
		qB = qB[1:]
		if _, ok := ancA[cur]; ok {
			return cur, nil
		}
		m, err := s.loadManifest(cur)
		if err != nil {
			return "", err
		}
		for _, p := range manifestParents(m) {
			if !visitedB[p] {
				visitedB[p] = true
				qB = append(qB, p)
			}
		}
	}
	return "", nil
}

func entriesEqual(a, b ManifestEntry, aOk, bOk bool) bool {
	if aOk != bOk {
		return false
	}
	if !aOk {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// Merge performs a deterministic 3-way tree auto-merge of fromRef into targetBranch.
// policy: "fail" (default), "ours", or "theirs".
func (s *LocalCAS) Merge(targetBranch, fromRef, policy string) (*MergeReport, error) {
	if err := ValidateBranch(targetBranch); err != nil {
		return nil, err
	}
	t0 := time.Now()
	if policy == "" {
		policy = "fail"
	}
	if policy != "fail" && policy != "ours" && policy != "theirs" {
		return nil, fmt.Errorf("invalid merge policy %q (expected fail|ours|theirs)", policy)
	}

	lk, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock(lk)
	if err := s.ensureDirs(); err != nil {
		return nil, err
	}

	oursCommit, err := s.ResolveRef(targetBranch)
	if err != nil {
		return nil, fmt.Errorf("resolve target branch %q: %w", targetBranch, err)
	}
	if IsLazyRef(oursCommit) {
		oursCommit, err = s.promoteLazyLocked(targetBranch, nil)
		if err != nil {
			return nil, fmt.Errorf("promote target branch %q: %w", targetBranch, err)
		}
	}
	theirsCommit, err := s.ResolveRef(fromRef)
	if err != nil {
		return nil, fmt.Errorf("resolve from ref %q: %w", fromRef, err)
	}
	if IsLazyRef(theirsCommit) {
		theirsCommit, err = s.promoteLazyLocked(fromRef, nil)
		if err != nil {
			return nil, fmt.Errorf("promote from ref %q: %w", fromRef, err)
		}
	}

	lcaCommit, err := s.FindLCA(oursCommit, theirsCommit)
	if err != nil {
		return nil, err
	}

	refPath := filepath.Join(s.Dir, "refs", targetBranch)
	if lcaCommit == theirsCommit {
		return &MergeReport{
			Merged: true, FastForward: true, Commit: oursCommit,
			Branch: targetBranch, From: fromRef, LCA: lcaCommit, Policy: policy,
			Conflicts: []MergeConflict{},
			ElapsedMS: float64(time.Since(t0).Nanoseconds()) / 1e6,
		}, nil
	}
	if lcaCommit == oursCommit {
		if err := atomicWrite(refPath, []byte(theirsCommit)); err != nil {
			return nil, err
		}
		return &MergeReport{
			Merged: true, FastForward: true, Commit: theirsCommit,
			Branch: targetBranch, From: fromRef, LCA: lcaCommit, Policy: policy,
			Conflicts: []MergeConflict{},
			ElapsedMS: float64(time.Since(t0).Nanoseconds()) / 1e6,
		}, nil
	}

	oursMan, err := s.loadManifest(oursCommit)
	if err != nil {
		return nil, err
	}
	theirsMan, err := s.loadManifest(theirsCommit)
	if err != nil {
		return nil, err
	}
	baseEntries := make(map[string]ManifestEntry)
	if lcaCommit != "" {
		bm, err := s.loadManifest(lcaCommit)
		if err != nil {
			return nil, err
		}
		baseEntries = bm.Entries
	}

	pathSet := make(map[string]struct{}, len(baseEntries)+len(oursMan.Entries)+len(theirsMan.Entries))
	for k := range baseEntries {
		pathSet[k] = struct{}{}
	}
	for k := range oursMan.Entries {
		pathSet[k] = struct{}{}
	}
	for k := range theirsMan.Entries {
		pathSet[k] = struct{}{}
	}
	paths := make([]string, 0, len(pathSet))
	for k := range pathSet {
		paths = append(paths, k)
	}
	sort.Strings(paths)

	mergedEntries := make(map[string]ManifestEntry, len(oursMan.Entries))
	conflicts := make([]MergeConflict, 0)

	for _, p := range paths {
		bEnt, bOk := baseEntries[p]
		oEnt, oOk := oursMan.Entries[p]
		tEnt, tOk := theirsMan.Entries[p]

		oSameBase := entriesEqual(oEnt, bEnt, oOk, bOk)
		tSameBase := entriesEqual(tEnt, bEnt, tOk, bOk)
		oSameTheirs := entriesEqual(oEnt, tEnt, oOk, tOk)

		if oSameTheirs {
			if oOk {
				mergedEntries[p] = oEnt
			}
			continue
		}
		if oSameBase {
			// Only theirs changed
			if tOk {
				mergedEntries[p] = tEnt
			}
			continue
		}
		if tSameBase {
			// Only ours changed
			if oOk {
				mergedEntries[p] = oEnt
			}
			continue
		}

		// True conflict: both sides changed path incompatibly
		reason := "modify/modify"
		if !bOk && oOk && tOk {
			reason = "add/add"
		} else if !oOk && tOk {
			reason = "delete/modify"
		} else if oOk && !tOk {
			reason = "modify/delete"
		}
		conflicts = append(conflicts, MergeConflict{Path: p, Reason: reason})
		if policy == "ours" {
			if oOk {
				mergedEntries[p] = oEnt
			}
		} else if policy == "theirs" {
			if tOk {
				mergedEntries[p] = tEnt
			}
		}
	}

	if len(conflicts) > 0 && policy == "fail" {
		return &MergeReport{
			Merged:    false,
			Branch:    targetBranch,
			From:      fromRef,
			LCA:       lcaCommit,
			Policy:    policy,
			Conflicts: conflicts,
			ElapsedMS: float64(time.Since(t0).Nanoseconds()) / 1e6,
		}, nil
	}

	man := CommitManifest{
		Parent:  oursCommit,
		Parents: []string{oursCommit, theirsCommit},
		Entries: mergedEntries,
	}
	manBytes, err := EncodeManifestMJCM(&man)
	if err != nil {
		return nil, err
	}
	sum := blake3.Sum256(manBytes)
	commitHash := hex.EncodeToString(sum[:])
	if err := atomicWrite(filepath.Join(s.Dir, "manifests", commitHash+".json"), manBytes); err != nil {
		return nil, err
	}
	if err := atomicWrite(refPath, []byte(commitHash)); err != nil {
		return nil, err
	}
	_ = strings.TrimSpace(commitHash)

	return &MergeReport{
		Merged:    true,
		Commit:    commitHash,
		Branch:    targetBranch,
		From:      fromRef,
		LCA:       lcaCommit,
		Policy:    policy,
		Conflicts: conflicts,
		ElapsedMS: float64(time.Since(t0).Nanoseconds()) / 1e6,
	}, nil
}
