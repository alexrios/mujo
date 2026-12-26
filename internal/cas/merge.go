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

// FindLCA finds a maximal (lowest) common ancestor of commitA and commitB in the commit DAG.
// Unlike single-sided BFS from commitB, it filters out common ancestors that are
// themselves ancestors of another common ancestor, and breaks criss-cross ties deterministically.
func (s *LocalCAS) FindLCA(commitA, commitB string) (string, error) {
	if commitA == commitB {
		return commitA, nil
	}
	parentsOf := make(map[string][]string)
	loadParents := func(commit string) ([]string, error) {
		if ps, ok := parentsOf[commit]; ok {
			return ps, nil
		}
		m, err := s.loadManifest(commit)
		if err != nil {
			return nil, err
		}
		ps := manifestParents(m)
		parentsOf[commit] = ps
		return ps, nil
	}
	ancestors := func(start string) (map[string]int, error) {
		dist := map[string]int{start: 0}
		q := []string{start}
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			ps, err := loadParents(cur)
			if err != nil {
				return nil, err
			}
			d := dist[cur]
			for _, p := range ps {
				if _, seen := dist[p]; !seen {
					dist[p] = d + 1
					q = append(q, p)
				}
			}
		}
		return dist, nil
	}

	ancA, err := ancestors(commitA)
	if err != nil {
		return "", err
	}
	ancB, err := ancestors(commitB)
	if err != nil {
		return "", err
	}

	common := make(map[string]struct{})
	for c := range ancA {
		if _, ok := ancB[c]; ok {
			common[c] = struct{}{}
		}
	}
	if len(common) == 0 {
		return "", nil
	}
	if len(common) == 1 {
		for c := range common {
			return c, nil
		}
	}

	// Mark any common ancestor strictly reachable from another common ancestor.
	dominated := make(map[string]struct{})
	for c := range common {
		if _, ok := dominated[c]; ok {
			continue
		}
		visited := map[string]struct{}{}
		var stack []string
		for _, p := range parentsOf[c] {
			stack = append(stack, p)
		}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if _, seen := visited[cur]; seen {
				continue
			}
			visited[cur] = struct{}{}
			if _, isCommon := common[cur]; isCommon {
				dominated[cur] = struct{}{}
			}
			for _, p := range parentsOf[cur] {
				stack = append(stack, p)
			}
		}
	}

	best := ""
	bestDist := 0
	for c := range common {
		if _, skip := dominated[c]; skip {
			continue
		}
		d := ancA[c] + ancB[c]
		if best == "" || d < bestDist || (d == bestDist && c < best) {
			best = c
			bestDist = d
		}
	}
	return best, nil
}

func normalizeEntry(e ManifestEntry) ManifestEntry {
	if len(e.Chunks) == 0 {
		e.Chunks = nil
	}
	if len(e.Extents) == 0 {
		e.Extents = nil
	}
	if len(e.Xattrs) == 0 {
		e.Xattrs = nil
	}
	return e
}

func entriesEqual(a, b ManifestEntry, aOk, bOk bool) bool {
	if aOk != bOk {
		return false
	}
	if !aOk {
		return true
	}
	return reflect.DeepEqual(normalizeEntry(a), normalizeEntry(b))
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
		oursCommit, err = s.promoteLazyLocked(targetBranch)
		if err != nil {
			return nil, fmt.Errorf("promote target branch %q: %w", targetBranch, err)
		}
	}
	theirsCommit, err := s.ResolveRef(fromRef)
	if err != nil {
		return nil, fmt.Errorf("resolve from ref %q: %w", fromRef, err)
	}
	if IsLazyRef(theirsCommit) {
		theirsCommit, err = s.promoteLazyLocked(fromRef)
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
	mergedSrc := make(map[string]string, len(oursMan.Entries))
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
				mergedSrc[p] = "same"
			}
			continue
		}
		if oSameBase {
			// Only theirs changed
			if tOk {
				mergedEntries[p] = tEnt
				mergedSrc[p] = "theirs"
			}
			continue
		}
		if tSameBase {
			// Only ours changed
			if oOk {
				mergedEntries[p] = oEnt
				mergedSrc[p] = "ours"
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
				mergedSrc[p] = "ours"
			}
		} else if policy == "theirs" {
			if tOk {
				mergedEntries[p] = tEnt
				mergedSrc[p] = "theirs"
			}
		}
	}

	// Detect POSIX file/symlink vs. directory ancestor collisions across sides.
	mergedKeys := make([]string, 0, len(mergedEntries))
	for k := range mergedEntries {
		mergedKeys = append(mergedKeys, k)
	}
	sort.Strings(mergedKeys)
	seenConflict := make(map[string]struct{}, len(conflicts))
	for _, c := range conflicts {
		seenConflict[c.Path] = struct{}{}
	}
	dropKeys := make(map[string]struct{})
	restoreDirs := make(map[string]struct {
		ent ManifestEntry
		src string
	})
	for _, p := range mergedKeys {
		cur := p
		for {
			idx := strings.LastIndexByte(cur, '/')
			if idx < 0 {
				break
			}
			cur = cur[:idx]
			anc, exists := mergedEntries[cur]
			if !exists || anc.Type == "D" {
				continue
			}
			if _, already := seenConflict[cur]; !already {
				seenConflict[cur] = struct{}{}
				conflicts = append(conflicts, MergeConflict{Path: cur, Reason: "file/dir"})
			}
			if policy == "ours" {
				if e, inOurs := oursMan.Entries[cur]; inOurs && e.Type != "D" {
					dropKeys[p] = struct{}{}
				} else if inOurs && e.Type == "D" {
					restoreDirs[cur] = struct {
						ent ManifestEntry
						src string
					}{ent: e, src: "ours"}
				} else {
					dropKeys[cur] = struct{}{}
				}
			} else if policy == "theirs" {
				if e, inTheirs := theirsMan.Entries[cur]; inTheirs && e.Type != "D" {
					dropKeys[p] = struct{}{}
				} else if inTheirs && e.Type == "D" {
					restoreDirs[cur] = struct {
						ent ManifestEntry
						src string
					}{ent: e, src: "theirs"}
				} else {
					dropKeys[cur] = struct{}{}
				}
			}
		}
	}
	for k := range dropKeys {
		delete(mergedEntries, k)
		delete(mergedSrc, k)
	}
	for k, rd := range restoreDirs {
		if _, dropped := dropKeys[k]; !dropped {
			mergedEntries[k] = rd.ent
			mergedSrc[k] = rd.src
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

	// Repair dangling or cross-side-rebound HardlinkTo anchors so a valid merge
	// never produces an unrestorable tree or silently rebinds a link to new content.
	origAnchorFor := func(side, old string) (ManifestEntry, bool) {
		switch side {
		case "theirs":
			e, ok := theirsMan.Entries[old]
			return e, ok
		case "ours":
			e, ok := oursMan.Entries[old]
			return e, ok
		default:
			if e, ok := baseEntries[old]; ok {
				return e, true
			}
			if e, ok := oursMan.Entries[old]; ok {
				return e, true
			}
			e, ok := theirsMan.Entries[old]
			return e, ok
		}
	}
	type hlKey struct {
		side string
		old  string
	}
	var repairKeys []string
	for k, e := range mergedEntries {
		if e.HardlinkTo == "" {
			continue
		}
		side := mergedSrc[k]
		anchorEnt, anchorAlive := mergedEntries[e.HardlinkTo]
		origAnchor, origOk := origAnchorFor(side, e.HardlinkTo)
		if !anchorAlive || (origOk && !entriesEqual(anchorEnt, origAnchor, true, true)) {
			repairKeys = append(repairKeys, k)
		}
	}
	sort.Strings(repairKeys)
	reanchored := make(map[hlKey]string)
	for _, k := range repairKeys {
		e := mergedEntries[k]
		side := mergedSrc[k]
		old := e.HardlinkTo
		gk := hlKey{side: side, old: old}
		if newAnchor, ok := reanchored[gk]; ok {
			e.HardlinkTo = newAnchor
			mergedEntries[k] = e
			continue
		}
		if orig, ok := origAnchorFor(side, old); ok {
			orig.Mode = e.Mode
			if len(e.Xattrs) > 0 {
				orig.Xattrs = e.Xattrs
			}
			orig.HardlinkTo = ""
			mergedEntries[k] = orig
			reanchored[gk] = k
		}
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
