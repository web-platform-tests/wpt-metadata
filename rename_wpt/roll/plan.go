// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Tier is the review tier of a planned operation.
type Tier string

const (
	// TierAuto operations are proven by independent, agreeing signals and are
	// safe to auto-merge.
	TierAuto Tier = "auto"
	// TierHold operations are applied, but the PR is held for human review.
	TierHold Tier = "hold"
)

// OpKind is the kind of a planned metadata mutation.
type OpKind string

const (
	OpMove   OpKind = "move"
	OpDelete OpKind = "delete"
)

// Op is one planned mutation of one metadata tuple.
type Op struct {
	Kind    OpKind   `json:"kind"`
	Source  Tuple    `json:"source"`
	Dest    *Tuple   `json:"dest,omitempty"`
	Tier    Tier     `json:"tier"`
	Signals []string `json:"signals"`
	Reason  string   `json:"reason"`

	srcFile   string // RelPath of the source META.yml
	linkIdx   int
	resultIdx int
	oldFile   string // WPT source file in the old manifest
	newFile   string // WPT source file in the new manifest (moves)
}

// Unresolved is a dangling test the bot deliberately leaves for a human.
type Unresolved struct {
	TestURL string  `json:"test_url"`
	Reason  string  `json:"reason"`
	Hint    string  `json:"hint,omitempty"`
	Tuples  []Tuple `json:"tuples"`
}

// Policy tunes the tiering of operations. Every knob can only move work
// between tiers or leave it unresolved; none relaxes a correctness check.
type Policy struct {
	// AutoEditedRenames allows renames whose content changed (compare API
	// rename + exact variant bijection + consistent content provenance, but
	// no identical blob) to auto-merge.
	AutoEditedRenames bool
	// HashOnlyMoves applies (held) moves proven only by identical content
	// when the compare API did not report the rename; otherwise they are left
	// for a human with a hint.
	HashOnlyMoves bool
	// LabeledDeletes is the tier for deleting labeled entries of removed
	// tests; "" leaves them for a human.
	LabeledDeletes Tier
	// SameDirAddedDeletes is the tier for deletions when other tests were
	// added to the same directory in this roll; "" leaves them for a human.
	SameDirAddedDeletes Tier
	// HoldCrossTreeRenames holds pure renames that change both the top-level
	// directory and the file name (e.g. an unrelated identical file added
	// elsewhere in the same window).
	HoldCrossTreeRenames bool
	// VariantRemovalDeletes deletes unlabeled metadata of test variants or
	// globals that were removed from a still-existing file when no variant
	// was added (compare API "modified" + blob change + strict URL subset).
	VariantRemovalDeletes bool
	// MaxAutoEditLines is the largest compare-API "changes" count of an
	// edited rename that may auto-merge; larger edits are held.
	MaxAutoEditLines int
	// HoldEditedVariantRenames proposes (holds) edited renames of ?variant
	// entries instead of leaving them for a human.
	HoldEditedVariantRenames bool
	// HoldDeleteThreshold holds the PR when more than this many tuples would
	// be deleted (0 disables the check).
	HoldDeleteThreshold int
}

// DefaultPolicy is the production policy.
func DefaultPolicy() Policy {
	return Policy{
		AutoEditedRenames:        true,
		HashOnlyMoves:            false,
		LabeledDeletes:           "",
		SameDirAddedDeletes:      TierAuto,
		HoldCrossTreeRenames:     true,
		VariantRemovalDeletes:    true,
		MaxAutoEditLines:         10,
		HoldEditedVariantRenames: true,
	}
}

// Plan is the complete, deterministic set of mutations for a roll.
type Plan struct {
	Ops         []Op         `json:"ops"`
	Unresolved  []Unresolved `json:"unresolved"`
	Dangling    int          `json:"dangling_tests"`
	HoldReasons []string     `json:"hold_reasons,omitempty"`
	Labels      []string     `json:"labels,omitempty"`
	// Watch lists CI-valid entries whose test file's previous content moved
	// to a new path (e.g. rename a->b, then an unrelated new a): the metadata
	// may belong to the new path. They are never mutated, only held.
	Watch []string `json:"watch,omitempty"`
}

// Hold reports whether the PR must be held for human review.
func (p *Plan) Hold() bool { return len(p.HoldReasons) > 0 }

type planner struct {
	old, new *Manifest
	repo     *MetaRepo
	g        gIndex
	policy   Policy

	// Optional per-commit WPT history (third signal).
	hist           *GitRepo
	oldSHA, newSHA string

	newHashIdx  map[string][]string // blob hash -> new test files that did not exist before
	newByBase   map[string][]string // basename -> new test files that did not exist before
	newByDirStm map[string][]string // dir + "\x00" + stem -> new test files that did not exist before

	// Content provenance (any item type, including support files):
	arrived  map[string][]string // blob hash -> new paths whose content is new at that path
	departed map[string][]string // blob hash -> old paths whose content left that path
	// Directories that gained a test file that did not exist before.
	addedTestDirs map[string][]string
	// Test files present before and after the roll whose content changed.
	modifiedTestsByDir map[string][]string
}

type dGroup struct {
	file    *MetaFile
	test    string
	url     string
	entries []Entry
}

type decision struct {
	ops     []Op
	unres   *Unresolved
	oldFile string
	// viaHistory marks decisions whose rename/removal evidence comes only
	// from per-commit WPT history (the compare API list was truncated).
	viaHistory bool
}

func stemOf(base string) string {
	if i := strings.Index(base, "."); i > 0 {
		return base[:i]
	}
	return base
}

func newPlanner(old, new *Manifest, repo *MetaRepo, g gIndex, policy Policy) *planner {
	p := &planner{old: old, new: new, repo: repo, g: g, policy: policy,
		newHashIdx: map[string][]string{}, newByBase: map[string][]string{}, newByDirStm: map[string][]string{},
		arrived: map[string][]string{}, departed: map[string][]string{}, addedTestDirs: map[string][]string{}}
	for _, f := range new.TestFiles() {
		if old.HasPath(f) {
			continue
		}
		if h := new.Hash(f); h != "" {
			p.newHashIdx[h] = append(p.newHashIdx[h], f)
		}
		base := path.Base(f)
		p.newByBase[base] = append(p.newByBase[base], f)
		k := path.Dir(f) + "\x00" + stemOf(base)
		p.newByDirStm[k] = append(p.newByDirStm[k], f)
		p.addedTestDirs[path.Dir(f)] = append(p.addedTestDirs[path.Dir(f)], f)
	}
	for f, h := range new.hashes {
		if h == "" {
			continue
		}
		if oh, ok := old.hashes[f]; !ok || oh != h {
			p.arrived[h] = append(p.arrived[h], f)
		}
	}
	for f, h := range old.hashes {
		if h == "" {
			continue
		}
		if nh, ok := new.hashes[f]; !ok || nh != h {
			p.departed[h] = append(p.departed[h], f)
		}
	}
	for _, idx := range []map[string][]string{p.arrived, p.departed} {
		for h := range idx {
			sort.Strings(idx[h])
		}
	}
	p.modifiedTestsByDir = map[string][]string{}
	for _, f := range new.TestFiles() {
		if of := old.File(f); of != nil && of.Hash != "" && of.Hash != new.Hash(f) {
			p.modifiedTestsByDir[path.Dir(f)] = append(p.modifiedTestsByDir[path.Dir(f)], f)
		}
	}
	return p
}

// danglingGroups returns every (file, test) whose test URL fails the CI check
// against the new manifest, in deterministic order.
func (p *planner) danglingGroups() []*dGroup { return danglingGroupsOf(p.repo, p.new) }

// danglingGroupsOf returns every (file, test) of repo whose test URL fails the
// CI check (go_test/test_paths_test.go) against manifest m.
func danglingGroupsOf(repo *MetaRepo, m *Manifest) []*dGroup {
	var out []*dGroup
	for _, f := range repo.All {
		idx := map[string]*dGroup{}
		var order []string
		for _, e := range f.Entries {
			if e.Test == "" {
				continue
			}
			var ok bool
			var err error
			if e.Test == "*" {
				ok = m.ContainsFile(f.Dir)
			} else {
				ok, err = m.ContainsTest(e.TestURL())
			}
			if ok && err == nil {
				continue
			}
			g := idx[e.Test]
			if g == nil {
				g = &dGroup{file: f, test: e.Test, url: e.TestURL()}
				idx[e.Test] = g
				order = append(order, e.Test)
			}
			g.entries = append(g.entries, e)
		}
		sort.Strings(order)
		for _, t := range order {
			out = append(out, idx[t])
		}
	}
	return out
}

func multiGlobalExt(p string) string {
	for _, ext := range []string{".any.js", ".window.js", ".worker.js"} {
		if strings.HasSuffix(p, ext) {
			return ext
		}
	}
	return ""
}

// mapURL maps test URL u generated by old file oldF to the URL generated by
// new file newF, preserving the multi-global suffix and the variant query.
func mapURL(u, oldF, newF string) (string, bool) {
	extO, extN := multiGlobalExt(oldF), multiGlobalExt(newF)
	if extO != extN {
		return "", false
	}
	if extO == "" {
		if u == oldF {
			return newF, true
		}
		if strings.HasPrefix(u, oldF+"?") {
			return newF + u[len(oldF):], true
		}
		return "", false
	}
	pO, pN := strings.TrimSuffix(oldF, extO), strings.TrimSuffix(newF, extN)
	if !strings.HasPrefix(u, pO+".") {
		return "", false
	}
	return pN + u[len(pO):], true
}

// bijective reports whether mapURL is a bijection between the test URLs of
// oldF (old manifest) and newF (new manifest).
func (p *planner) bijective(oldF, newF string) bool {
	of, nf := p.old.File(oldF), p.new.File(newF)
	if of == nil || nf == nil || len(of.URLs) != len(nf.URLs) || len(of.URLs) == 0 {
		return false
	}
	want := map[string]bool{}
	for _, u := range nf.URLs {
		want[u] = true
	}
	got := map[string]bool{}
	for _, u := range of.URLs {
		m, ok := mapURL(u, oldF, newF)
		if !ok || !want[m] || got[m] {
			return false
		}
		got[m] = true
	}
	return len(got) == len(want)
}

// splitTestURL splits a test URL into its META.yml directory and test name,
// splitting off the query first (queries may contain '/').
func splitTestURL(u string) (dir, name string) {
	pth, q := u, ""
	if i := strings.Index(u, "?"); i >= 0 {
		pth, q = u[:i], u[i:]
	}
	d := path.Dir(pth)
	if d == "." || d == "/" {
		d = ""
	}
	return d, path.Base(pth) + q
}

func unresolved(g *dGroup, reason, hint string) *Unresolved {
	u := &Unresolved{TestURL: g.url, Reason: reason, Hint: hint}
	for _, e := range g.entries {
		u.Tuples = append(u.Tuples, e.Tuple)
	}
	return u
}

func limitList(xs []string, n int) string {
	if len(xs) <= n {
		return strings.Join(xs, ", ")
	}
	return strings.Join(xs[:n], ", ") + fmt.Sprintf(", ... (%d more)", len(xs)-n)
}

func (p *planner) classify(g *dGroup) decision {
	if g.test == "*" {
		return decision{unres: unresolved(g, "directory wildcard (test: \"*\") no longer matches any manifest path", "")}
	}
	u := g.url
	inOld, errOld := p.old.ContainsTest(u)
	if errOld != nil || !inOld {
		return decision{unres: unresolved(g, "entry was not valid against the previous manifest either (pre-existing/stale entry, not caused by this roll)", "")}
	}
	oldF := p.old.OwnerOf(u)
	if oldF == "" {
		return decision{unres: unresolved(g, "could not attribute the test URL to a single source file in the previous manifest", "")}
	}
	dec := decision{oldFile: oldF}
	if nf := p.new.File(oldF); nf != nil {
		if d, ok := p.variantRemoval(g, dec, oldF, nf); ok {
			return d
		}
		dec.unres = unresolved(g, "source file "+oldF+" still exists but no longer generates this test URL (variant/global change)",
			"test URLs now generated by "+oldF+": "+limitList(nf.URLs, 12))
		return dec
	}
	if p.new.HasPath(oldF) {
		dec.unres = unresolved(g, "source file "+oldF+" still exists but is no longer a test", "")
		return dec
	}
	gs := p.g.statusOf(oldF)
	// Third signal: real per-commit WPT history. It vetoes compare-API
	// pairings it contradicts (e.g. a delete and an unrelated identical add
	// in separate commits look like R100 at the endpoints), and supplies the
	// evidence for files the truncated compare API does not list; anything
	// based on history alone is only ever proposed (held).
	if p.hist != nil {
		tr := p.hist.TracePath(p.oldSHA, p.newSHA, oldF)
		switch {
		case tr.Kind == "unknown":
		case gs.kind == "renamed" && !(tr.Kind == "renamed" && tr.Target == gs.target):
			dec.unres = unresolved(g, "compare API pairs "+oldF+" with "+gs.target+", but per-commit WPT history disagrees ("+tr.Kind+" "+tr.Target+")", "")
			return dec
		case gs.kind == "removed" && tr.Kind != "removed":
			dec.unres = unresolved(g, "compare API reports "+oldF+" as removed, but per-commit WPT history shows it renamed to "+tr.Target, "likely target: "+tr.Target)
			return dec
		case gs.kind == "absent":
			dec.viaHistory = true
			if tr.Kind == "renamed" {
				if tr.MinScore < 85 {
					// No compare-API edit size is available past the cap: use
					// git's similarity and refuse weak (likely rewritten) pairings.
					dec.unres = unresolved(g, fmt.Sprintf("per-commit WPT history renames %s to %s at only %d%% similarity; a human should decide", oldF, tr.Target, tr.MinScore), "likely target: "+tr.Target)
					return dec
				}
				gs = gStatus{kind: "renamed", target: tr.Target}
				break
			}
			// A history-only removal must be a plain removal: the removing
			// commit adds no tests and renames nothing with edits (else it
			// may be a consolidation or a rewrite git cannot pair).
			var addedTests []string
			for _, a := range tr.CommitAdded {
				if p.new.File(a) != nil {
					addedTests = append(addedTests, a)
				}
			}
			if len(addedTests) > 0 || tr.CommitEditedRenames > 0 {
				dec.unres = unresolved(g, "per-commit WPT history removes "+oldF+" in a commit that also adds tests or renames with edits (possible consolidation or rewrite); a human should decide",
					"tests added by that commit: "+limitList(addedTests, 6))
				return dec
			}
			gs = gStatus{kind: "removed"}
		}
	}
	oldHash := p.old.Hash(oldF)
	if oldHash == "" {
		dec.unres = unresolved(g, "the previous manifest has no content hash for "+oldF, "")
		return dec
	}
	// Where did oldF's exact content go (any path whose content changed to it)?
	arrivals := p.arrived[oldHash]
	var cands []string // brand-new test files with identical content
	for _, a := range arrivals {
		if p.new.File(a) != nil && !p.old.HasPath(a) {
			cands = append(cands, a)
		}
	}
	sameSource := func(h string) bool {
		d := p.departed[h]
		return len(d) == 1 && d[0] == oldF
	}

	switch gs.kind {
	case "renamed":
		t := gs.target
		if p.new.File(t) == nil {
			dec.unres = unresolved(g, "compare API reports a rename to "+t+", which is not a test in the new manifest", "")
			return dec
		}
		if p.old.HasPath(t) {
			dec.unres = unresolved(g, "compare API reports a rename to "+t+", which already existed before the roll", "")
			return dec
		}
		if gs.entry.SHA != "" && p.new.Hash(t) != "" && !strings.EqualFold(gs.entry.SHA, p.new.Hash(t)) {
			dec.unres = unresolved(g, "compare API blob SHA for "+t+" disagrees with the new manifest", "")
			return dec
		}
		pure := p.new.Hash(t) == oldHash
		if pure {
			if !(len(arrivals) == 1 && arrivals[0] == t) {
				dec.unres = unresolved(g, "identical content also appeared at other paths", limitList(arrivals, 6))
				return dec
			}
			if !sameSource(oldHash) {
				dec.unres = unresolved(g, "identical content also left other paths (ambiguous source)", limitList(p.departed[oldHash], 6))
				return dec
			}
		} else {
			if len(arrivals) > 0 {
				dec.unres = unresolved(g, "the content of "+oldF+" now lives at "+limitList(arrivals, 4)+", contradicting the compare API rename to "+t, "")
				return dec
			}
			if d := p.departed[p.new.Hash(t)]; len(d) > 0 {
				dec.unres = unresolved(g, "the content of "+t+" came from "+limitList(d, 4)+", contradicting the compare API rename from "+oldF, "")
				return dec
			}
		}
		signals := []string{"G:renamed(" + oldF + "->" + t + ")"}
		kind := moveEdited
		if pure {
			signals = append(signals, "M:identical-blob", "M:unique-provenance")
			kind = movePure
		} else {
			signals = append(signals, "M:provenance-consistent")
		}
		return p.moveDecision(g, dec, oldF, t, kind, gs.entry.Changes, signals)
	case "other":
		dec.unres = unresolved(g, fmt.Sprintf("compare API reports %s as %q, but the new manifest no longer lists it", oldF, gs.entry.Status), "")
		return dec
	}

	// removed / absent (compare API truncated or rename not detected)
	if len(arrivals) > 0 {
		if len(arrivals) == 1 && len(cands) == 1 && sameSource(oldHash) {
			t := cands[0]
			if p.g.available {
				if e, ok := p.g.byName[t]; ok && e.Status == "renamed" && e.PreviousFilename != oldF {
					dec.unres = unresolved(g, "identical content at "+t+", but compare API says it was renamed from "+e.PreviousFilename, "")
					return dec
				}
			}
			if !p.policy.HashOnlyMoves {
				dec.unres = unresolved(g, "identical content moved to "+t+", but the compare API did not report the rename ("+gs.kind+")", "likely move target: "+t)
				return dec
			}
			signals := []string{"M:identical-blob(" + oldF + "->" + t + ")", "M:unique-provenance", "G:" + gs.kind}
			return p.moveDecision(g, dec, oldF, t, moveHashOnly, 0, signals)
		}
		dec.unres = unresolved(g, "the content of "+oldF+" now lives at "+limitList(arrivals, 4)+" (renumbering/copy?)", "")
		return dec
	}
	if gs.kind != "removed" {
		hint := ""
		if succ := p.successors(oldF); len(succ) > 0 {
			hint = "possible successors: " + limitList(succ, 6)
		}
		dec.unres = unresolved(g, "the new manifest no longer has "+oldF+", but the compare API does not confirm a removal ("+gs.kind+"); refusing single-signal deletion", hint)
		return dec
	}
	// Deletion: G says removed, M says the file and every test URL it
	// generated are gone, and its content did not reappear anywhere.
	if of := p.old.File(oldF); of != nil {
		for _, ou := range of.URLs {
			if ok, err := p.new.ContainsTest(ou); ok && err == nil {
				dec.unres = unresolved(g, "source file was removed but test URL "+ou+" still resolves in the new manifest", "")
				return dec
			}
		}
	}
	if succ := p.successors(oldF); len(succ) > 0 {
		dec.unres = unresolved(g, "test file removed, but possible successor(s) were added; a human should decide whether to migrate the metadata", "possible successors: "+limitList(succ, 6))
		return dec
	}
	if sus := p.renumberingSuspects(oldF); len(sus) > 0 {
		dec.unres = unresolved(g, "test file removed while similarly numbered tests were added next to it (possible renumbering); a human should decide", "added: "+limitList(sus, 6))
		return dec
	}
	if added := p.addedTestDirs[path.Dir(oldF)]; len(added) > 0 && p.policy.SameDirAddedDeletes != TierAuto {
		if p.policy.SameDirAddedDeletes == "" {
			dec.unres = unresolved(g, "test file removed while other tests were added to the same directory (possible rename/renumbering); a human should decide", "added: "+limitList(added, 6))
			return dec
		}
	}
	tier := TierAuto
	reason := "test file removed"
	if added := p.addedTestDirs[path.Dir(oldF)]; len(added) > 0 && p.policy.SameDirAddedDeletes == TierHold {
		tier = TierHold
		reason = "test file removed while tests were added to the same directory: " + limitList(added, 4)
	}
	if mod := p.modifiedTestsByDir[path.Dir(oldF)]; len(mod) > 0 {
		// Its tests may have been folded into a modified neighbour.
		tier = TierHold
		reason = "test file removed while other tests in its directory were modified (check it was not folded into them): " + limitList(mod, 4)
	}
	for _, e := range g.entries {
		t := tier
		r := reason
		if e.Label != "" {
			switch p.policy.LabeledDeletes {
			case TierAuto:
			case TierHold:
				t = TierHold
				r = reason + "; labeled entry"
			default:
				dec.ops = nil
				dec.unres = unresolved(g, "test file removed, but it carries the label \""+e.Label+"\"; a human should decide whether the label moves to a replacement test", "")
				return dec
			}
		}
		dec.ops = append(dec.ops, Op{Kind: OpDelete, Source: e.Tuple, Tier: t, Reason: r,
			Signals: []string{"G:removed", "M:file-absent", "M:content-gone"},
			srcFile: g.file.RelPath(), linkIdx: e.LinkIdx, resultIdx: e.ResultIdx, oldFile: oldF})
	}
	return dec
}

// variantRemoval handles a test URL that disappeared from a file that still
// exists. It is deleted only when the compare API reports the file as
// modified, its blob changed, and its new test-URL set is a strict subset of
// the old one (variants/globals were removed and none were added, so there is
// no replacement to migrate to). Labeled entries are left for a human.
func (p *planner) variantRemoval(g *dGroup, dec decision, oldF string, nf *FileInfo) (decision, bool) {
	if !p.policy.VariantRemovalDeletes {
		return dec, false
	}
	of := p.old.File(oldF)
	gs := p.g.statusOf(oldF)
	if of == nil || gs.kind != "other" || gs.entry.Status != "modified" || p.old.Hash(oldF) == "" || p.old.Hash(oldF) == p.new.Hash(oldF) {
		return dec, false
	}
	oldSet := map[string]bool{}
	for _, u := range of.URLs {
		oldSet[u] = true
	}
	for _, u := range nf.URLs {
		if !oldSet[u] {
			return dec, false // a variant/global was added: possible remap, human decides
		}
	}
	if len(nf.URLs) >= len(of.URLs) || !oldSet[g.url] {
		return dec, false
	}
	for _, e := range g.entries {
		if e.Label != "" {
			dec.unres = unresolved(g, "a variant of "+oldF+" was removed, but it carries the label \""+e.Label+"\"; a human should decide", "")
			return dec, true
		}
	}
	// A vanished variant is indistinguishable from one folded into a
	// surviving variant, so the deletion is only ever proposed (held).
	for _, e := range g.entries {
		dec.ops = append(dec.ops, Op{Kind: OpDelete, Source: e.Tuple, Tier: TierHold,
			Reason:  "test variant/global removed from " + oldF + " (no replacement variant added; check it was not folded into a surviving variant)",
			Signals: []string{"G:modified", "M:blob-changed", "S:url-set-strict-subset"},
			srcFile: g.file.RelPath(), linkIdx: e.LinkIdx, resultIdx: e.ResultIdx, oldFile: oldF})
	}
	return dec, true
}

// successors lists newly added test files that plausibly replace oldF.
func (p *planner) successors(oldF string) []string {
	base := path.Base(oldF)
	set := map[string]bool{}
	for _, f := range p.newByBase[base] {
		set[f] = true
	}
	for _, f := range p.newByDirStm[path.Dir(oldF)+"\x00"+stemOf(base)] {
		set[f] = true
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

type moveKind int

const (
	movePure     moveKind = iota // compare API rename + identical blob
	moveEdited                   // compare API rename, content edited
	moveHashOnly                 // identical blob only (compare API silent)
)

func topDir(p string) string {
	if i := strings.Index(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

// splitSiblings detects a likely split of oldF: newF's stem extends oldF's
// stem (foo -> foo-a) and another newly added test next to newF extends it
// too (foo-b), e.g. base-url-detached-document -> -blank + -srcdoc.
func (p *planner) splitSiblings(oldF, newF string) []string {
	so, sn := stemOf(path.Base(oldF)), stemOf(path.Base(newF))
	if sn == so || !strings.HasPrefix(sn, so) {
		return nil
	}
	var out []string
	for _, f := range p.addedTestDirs[path.Dir(newF)] {
		if f == newF {
			continue
		}
		if strings.HasPrefix(stemOf(path.Base(f)), so) {
			out = append(out, f)
		}
	}
	return out
}

var digitRun = regexp.MustCompile(`[0-9]+`)

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// genericNameTokens are too common in WPT file names to show relatedness.
var genericNameTokens = map[string]bool{
	"test": true, "tests": true, "basic": true, "html": true, "css": true, "dom": true,
	"api": true, "ref": true, "crash": true, "manual": true, "simple": true, "tentative": true,
	"https": true, "window": true, "worker": true, "any": true, "sub": true, "expected": true,
}

// nameTokens returns the meaningful alphabetic tokens (len >= 3, not purely
// numeric, not generic) of a file's stem.
func nameTokens(p string) map[string]bool {
	out := map[string]bool{}
	for _, t := range nonAlnum.Split(strings.ToLower(stemOf(path.Base(p))), -1) {
		if len(t) >= 3 && strings.Trim(t, "0123456789") != "" && !genericNameTokens[t] {
			out[t] = true
		}
	}
	return out
}

// relatedNames reports whether two file names share a meaningful token, e.g.
// scroll-start-target-computed -> scroll-initial-target-computed. A content
// similarity pairing between unrelated names (alpha-feature ->
// gamma-behaviour) is not evidence of the same test.
func relatedNames(a, b string) bool {
	ta := nameTokens(a)
	for t := range nameTokens(b) {
		if ta[t] {
			return true
		}
	}
	return false
}

// modifiedNeighbours lists test files in oldF's or newF's directory that
// exist before and after the roll with changed content. Git pairs only
// deleted with added files, so a squashed renumbering chain with edits
// (t-002->t-003, t-001->t-002) shows up as "renamed t-001->t-003" plus
// "modified t-002": an edited rename next to a modified test is ambiguous.
func (p *planner) modifiedNeighbours(oldF, newF string) []string {
	set := map[string]bool{}
	for _, dir := range []string{path.Dir(oldF), path.Dir(newF)} {
		for _, f := range p.modifiedTestsByDir[dir] {
			set[f] = true
		}
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// nameShape normalizes digit runs so that renumbered files compare equal
// (t-001.html and t-003.html both become t-#.html).
func nameShape(base string) string { return digitRun.ReplaceAllString(base, "#") }

// renumberingSuspects lists tests added next to oldF whose name differs from
// it only in numbers (a renumbering chain such as t-002->t-003, t-001->t-002
// shows up at the endpoints as D t-001 / M t-002 / A t-003).
func (p *planner) renumberingSuspects(oldF string) []string {
	shape := nameShape(path.Base(oldF))
	if shape == path.Base(oldF) {
		return nil
	}
	var out []string
	for _, f := range p.addedTestDirs[path.Dir(oldF)] {
		if nameShape(path.Base(f)) == shape {
			out = append(out, f)
		}
	}
	return out
}

func (p *planner) moveDecision(g *dGroup, dec decision, oldF, newF string, kind moveKind, editSize int, signals []string) decision {
	var tier Tier
	var reason string
	switch kind {
	case movePure:
		tier, reason = TierAuto, "pure rename"
		if topDir(oldF) != topDir(newF) && path.Base(oldF) != path.Base(newF) && p.policy.HoldCrossTreeRenames {
			tier, reason = TierHold, "pure rename across top-level directories with a different file name"
		} else if path.Dir(oldF) != path.Dir(newF) && path.Base(oldF) != path.Base(newF) && p.g.dirRenames[[2]string{path.Dir(oldF), path.Dir(newF)}] < 2 {
			// Both directory and name changed with no other rename between
			// the same directories: could be an unrelated identical file
			// added elsewhere in the same window (s41b).
			tier, reason = TierHold, "pure rename that changes both directory and file name, with no other rename between the same directories"
		}
	case moveEdited:
		reason = "renamed with content changes"
		tier = TierHold
		if p.policy.AutoEditedRenames {
			tier = TierAuto
		}
		if sib := p.splitSiblings(oldF, newF); len(sib) > 0 {
			dec.unres = unresolved(g, "compare API pairs "+oldF+" with "+newF+", but related tests were also added (possible split); a human should decide", "also added: "+limitList(sib, 6))
			return dec
		}
		if !relatedNames(oldF, newF) {
			dec.unres = unresolved(g, "compare API pairs "+oldF+" with "+newF+" by content similarity only, and the names are unrelated; a human should decide", "")
			return dec
		}
		for _, e := range g.entries {
			if strings.Contains(e.Test, "?") {
				// Humans moved such entries in one roll and deleted the very same
				// entries in the next (wpt-metadata#9269 vs #9290): propose only.
				tier = TierHold
				reason = "renamed with content changes; test variants need review"
			}
		}
		if editSize > p.policy.MaxAutoEditLines {
			// Renames usually carry small edits (title/link updates). A weak
			// similarity pairing within a family of templated tests can share
			// name tokens (feature-basic -> feature-advanced), so larger edits
			// are only proposed.
			tier = TierHold
			reason = fmt.Sprintf("renamed with substantial content changes (%d changed lines)", editSize)
		}
		if conf := p.modifiedNeighbours(oldF, newF); len(conf) > 0 {
			dec.unres = unresolved(g, "compare API pairs "+oldF+" with "+newF+" (edited), but nearby tests were modified in the same roll (possible renumbering chain that git cannot pair); a human should decide", "modified: "+limitList(conf, 6))
			return dec
		}
		for _, e := range g.entries {
			if strings.Contains(e.Test, "?") && !p.policy.HoldEditedVariantRenames {
				dec.unres = unresolved(g, "test variants of a rewritten test ("+oldF+" -> "+newF+") need a human decision", "")
				return dec
			}
			if e.Label != "" {
				dec.unres = unresolved(g, "the label \""+e.Label+"\" is on a rewritten test ("+oldF+" -> "+newF+"); a human should decide whether it moves", "")
				return dec
			}
		}
	case moveHashOnly:
		tier, reason = TierHold, "move detected from identical content only (compare API did not report a rename)"
	}
	var newURL string
	if p.bijective(oldF, newF) {
		m, ok := mapURL(g.url, oldF, newF)
		if !ok {
			dec.unres = unresolved(g, "could not map the test URL from "+oldF+" to "+newF, "")
			return dec
		}
		newURL = m
		signals = append(signals, "S:variant-bijection")
	} else {
		dec.unres = unresolved(g, "the set of test URLs/variants changed in the move "+oldF+" -> "+newF+"; no provable 1:1 mapping",
			"new test URLs: "+limitList(p.new.File(newF).URLs, 12))
		return dec
	}
	if ok, err := p.new.ContainsTest(newURL); !ok || err != nil || !p.new.OwnedBy(newURL, newF) {
		dec.unres = unresolved(g, "mapped test URL "+newURL+" does not resolve (uniquely to "+newF+") in the new manifest", "")
		return dec
	}
	dDir, dName := splitTestURL(newURL)
	if dName == "" || strings.Contains(dName, "/") {
		dec.unres = unresolved(g, "mapped test name "+dName+" cannot be expressed in META.yml", "")
		return dec
	}
	if joinDir(dDir, dName) != newURL {
		dec.unres = unresolved(g, "mapped test URL "+newURL+" does not round-trip through META.yml", "")
		return dec
	}
	for _, e := range g.entries {
		dest := e.Tuple
		dest.Dir, dest.Test = dDir, dName
		t := tier
		r := reason
		if e.IsInterop() && kind != movePure {
			t = TierHold
			r = reason + "; Interop-labeled entry"
		}
		d := dest
		dec.ops = append(dec.ops, Op{Kind: OpMove, Source: e.Tuple, Dest: &d, Tier: t, Reason: r, Signals: append([]string(nil), signals...),
			srcFile: g.file.RelPath(), linkIdx: e.LinkIdx, resultIdx: e.ResultIdx, oldFile: oldF, newFile: newF})
	}
	return dec
}

// watchMovedContent finds CI-valid metadata whose test file was rewritten
// while its previous exact content appeared at a brand-new test path.
func (p *planner) watchMovedContent() []string {
	var out []string
	for _, f := range p.repo.All {
		seen := map[string]bool{}
		for _, e := range f.Entries {
			if e.Test == "" || e.Test == "*" || seen[e.Test] {
				continue
			}
			seen[e.Test] = true
			u := e.TestURL()
			if ok, err := p.new.ContainsTest(u); !ok || err != nil {
				continue // dangling: handled by the planner
			}
			src := p.old.OwnerOf(u)
			if src == "" || p.new.File(src) == nil {
				continue
			}
			oh := p.old.Hash(src)
			if oh == "" || oh == p.new.Hash(src) {
				continue
			}
			for _, a := range p.arrived[oh] {
				if a != src && !p.old.HasPath(a) && p.new.File(a) != nil {
					out = append(out, u+" (previous content of "+src+" now at "+a+")")
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// ReportOnlyPlan lists every dangling test as unresolved without mutating.
func ReportOnlyPlan(newM *Manifest, repo *MetaRepo, reason string) *Plan {
	groups := danglingGroupsOf(repo, newM)
	plan := &Plan{Dangling: len(groups)}
	for _, g := range groups {
		plan.Unresolved = append(plan.Unresolved, *unresolved(g, reason, ""))
	}
	sort.SliceStable(plan.Unresolved, func(i, j int) bool { return plan.Unresolved[i].TestURL < plan.Unresolved[j].TestURL })
	return plan
}

// BuildPlan computes the full plan. It never touches the filesystem.
func BuildPlan(old, new *Manifest, repo *MetaRepo, cmp *Comparison, policy Policy) *Plan {
	return BuildPlanWithHistory(old, new, repo, cmp, nil, "", "", policy)
}

// BuildPlanWithHistory is BuildPlan with optional real WPT git history.
func BuildPlanWithHistory(old, new *Manifest, repo *MetaRepo, cmp *Comparison, hist *GitRepo, oldSHA, newSHA string, policy Policy) *Plan {
	p := newPlanner(old, new, repo, newGIndex(cmp), policy)
	p.hist, p.oldSHA, p.newSHA = hist, oldSHA, newSHA
	groups := p.danglingGroups()
	plan := &Plan{Dangling: len(groups)}

	decs := make([]decision, len(groups))
	for i, g := range groups {
		decs[i] = p.classify(g)
		if decs[i].viaHistory {
			for j := range decs[i].ops {
				op := &decs[i].ops[j]
				op.Tier = TierHold
				op.Reason += "; past the compare API file cap: evidence from per-commit WPT history only"
				op.Signals = append(op.Signals, "H:per-commit-history")
			}
		}
	}

	// Destinations claimed by several sources (as originally classified) are
	// ambiguous for every claimant, whatever happens to the other claimants.
	claims0 := map[string]int{}
	for i := range decs {
		seen := map[string]bool{}
		for _, op := range decs[i].ops {
			if op.Kind == OpMove && !seen[op.Dest.TestURL()] {
				seen[op.Dest.TestURL()] = true
				claims0[op.Dest.TestURL()]++
			}
		}
	}
	for i := range decs {
		for _, op := range decs[i].ops {
			if op.Kind == OpMove && claims0[op.Dest.TestURL()] > 1 {
				decs[i].unres = unresolved(groups[i], "several dangling tests map to "+op.Dest.TestURL(), "")
				decs[i].ops = nil
				break
			}
		}
	}
	// Consistency passes, iterated to a fixpoint (each pass can only move
	// decisions to "unresolved"):
	//  - a destination claimed by several sources is unresolved for all;
	//  - per old source file atomicity: if any test generated by a source
	//    file is unresolved, every test of that file is left for the human;
	//  - source and destination META.yml files must be losslessly rewritable.
	for changed := true; changed; {
		changed = false
		setUnres := func(i int, reason string) {
			decs[i].unres = unresolved(groups[i], reason, "")
			decs[i].ops = nil
			changed = true
		}
		claims := map[string]int{}
		for i := range decs {
			if decs[i].unres != nil {
				continue
			}
			seen := map[string]bool{}
			for _, op := range decs[i].ops {
				if op.Kind == OpMove && !seen[op.Dest.TestURL()] {
					seen[op.Dest.TestURL()] = true
					claims[op.Dest.TestURL()]++
				}
			}
		}
		badSource := map[string]string{}
		for i, d := range decs {
			if d.unres != nil && d.oldFile != "" {
				if _, ok := badSource[d.oldFile]; !ok {
					badSource[d.oldFile] = groups[i].url
				}
			}
		}
		for i := range decs {
			d := &decs[i]
			g := groups[i]
			if d.unres != nil {
				continue
			}
			if why, ok := badSource[d.oldFile]; ok {
				setUnres(i, "another test of source file "+d.oldFile+" ("+why+") could not be resolved; leaving the whole file for a human")
				continue
			}
			if !g.file.IsRewritable() {
				setUnres(i, "source META.yml cannot be rewritten losslessly: "+g.file.Reason)
				continue
			}
			for _, op := range d.ops {
				if op.Kind != OpMove {
					continue
				}
				if claims[op.Dest.TestURL()] > 1 {
					setUnres(i, "several dangling tests map to "+op.Dest.TestURL())
					break
				}
				if !repo.Writable(op.Dest.Dir) {
					setUnres(i, "destination META.yml in "+op.Dest.Dir+" cannot be rewritten losslessly")
					break
				}
			}
		}
	}

	for i := range decs {
		if decs[i].unres != nil {
			plan.Unresolved = append(plan.Unresolved, *decs[i].unres)
			continue
		}
		plan.Ops = append(plan.Ops, decs[i].ops...)
	}
	sort.SliceStable(plan.Ops, func(i, j int) bool {
		a, b := plan.Ops[i], plan.Ops[j]
		if a.Source.Key() != b.Source.Key() {
			return a.Source.Key() < b.Source.Key()
		}
		return a.srcFile < b.srcFile
	})
	sort.SliceStable(plan.Unresolved, func(i, j int) bool { return plan.Unresolved[i].TestURL < plan.Unresolved[j].TestURL })

	// Hold decision.
	holdSet := map[string]bool{}
	interop := false
	deletes := 0
	for _, op := range plan.Ops {
		if op.Kind == OpDelete {
			deletes++
		}
		if op.Tier == TierHold {
			holdSet[op.Reason] = true
			if op.Source.IsInterop() {
				interop = true
			}
		}
	}
	if p.policy.HoldDeleteThreshold > 0 && deletes > p.policy.HoldDeleteThreshold {
		holdSet[fmt.Sprintf("mass deletion: %d metadata entries deleted (threshold %d)", deletes, p.policy.HoldDeleteThreshold)] = true
	}
	plan.Watch = p.watchMovedContent()
	if len(plan.Watch) > 0 {
		holdSet["metadata stays on test(s) whose previous content moved to a new path; it may need to follow (see Watch list)"] = true
	}
	for r := range holdSet {
		plan.HoldReasons = append(plan.HoldReasons, r)
	}
	sort.Strings(plan.HoldReasons)
	if len(plan.HoldReasons) > 0 {
		plan.Labels = append(plan.Labels, "do not merge yet")
		if interop {
			plan.Labels = append(plan.Labels, "interop")
		}
	}
	return plan
}
