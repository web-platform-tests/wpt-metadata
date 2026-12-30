// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package roll implements the daily WPT manifest roll for wpt-metadata with a
// defense-in-depth, multi-signal design:
//
//  1. Inputs are validated before anything is written: the new manifest must
//     parse, be of the same format version, and not be truncated relative to
//     the old one; the new SHA must be strictly ahead of the old one.
//  2. Only metadata entries that would fail CI against the new manifest
//     ("dangling" entries) are ever touched.
//  3. A dangling entry is mutated only when independent signals agree: the
//     GitHub compare API (git rename/removal detection), the manifests' git
//     blob hashes (byte-identical content), and the manifests' generated test
//     URLs (exact variant/global bijection). Anything else is left for a human.
//  4. Operations are tiered: fully corroborated pure renames and deletions
//     auto-merge; everything weaker (edited renames, hash-only moves, Interop
//     or labeled deletions, deletions with plausible successors) is applied but
//     the PR is held for review.
//  5. The plan is computed from an immutable snapshot, applied in one pass per
//     file through a proven-lossless YAML round trip, and verified end to end
//     (tuple multiset conservation and CI-equivalent dangling check). Any
//     verification failure restores every file.
package roll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/web-platform-tests/wpt.fyi/shared"
)

// ManifestSource fetches the latest manifest and its WPT SHA.
type ManifestSource interface {
	Fetch(ctx context.Context) (data []byte, sha string, err error)
}

// HTTPManifestSource fetches https://wpt.fyi/api/manifest?sha=latest.
type HTTPManifestSource struct {
	URL    string
	Client *http.Client
}

// Fetch implements ManifestSource.
func (s HTTPManifestSource) Fetch(ctx context.Context) ([]byte, string, error) {
	url := s.URL
	if url == "" {
		url = "https://wpt.fyi/api/manifest?sha=latest"
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("manifest endpoint returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	if resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength {
		return nil, "", fmt.Errorf("manifest body truncated: got %d of %d bytes", len(data), resp.ContentLength)
	}
	return data, strings.TrimSpace(resp.Header.Get("x-wpt-sha")), nil
}

// FileManifestSource reads a manifest from disk (offline replay).
type FileManifestSource struct {
	Path string
	SHA  string
}

// Fetch implements ManifestSource.
func (s FileManifestSource) Fetch(ctx context.Context) ([]byte, string, error) {
	data, err := os.ReadFile(s.Path)
	return data, strings.TrimSpace(s.SHA), err
}

// Config configures a roll.
type Config struct {
	Root         string // repository root
	ManifestPath string // relative to Root
	SHAPath      string // relative to Root

	Manifests ManifestSource
	Compare   CompareSource
	Policy    Policy
	// Git is an optional local clone of web-platform-tests/wpt. When it has
	// both commits it adds a third, independent signal: strict ancestry,
	// blob-for-blob manifest verification, and per-commit rename history.
	Git *GitRepo

	// MinTestFileRatio rejects a new manifest whose test-file or test-URL
	// count drops below this fraction of the old manifest's (and by more than
	// TruncationFloor entries).
	MinTestFileRatio float64
	TruncationFloor  int
	// MinTestFiles rejects a new manifest with fewer test files (used when
	// the old manifest cannot be parsed).
	MinTestFiles int

	Log io.Writer
}

// Outcome of a roll.
const (
	OutcomeRolled = "rolled"
	OutcomeNoop   = "noop"
)

// Result describes a completed roll.
type Result struct {
	Outcome     string   `json:"outcome"`
	OldSHA      string   `json:"old_sha"`
	NewSHA      string   `json:"new_sha"`
	Compare     string   `json:"compare"` // complete | truncated | unavailable: ...
	History     string   `json:"history"` // verified | unavailable: ...
	Mutations   bool     `json:"mutations_enabled"`
	Notes       []string `json:"notes,omitempty"`
	HoldReasons []string `json:"hold_reasons,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Plan        *Plan    `json:"plan,omitempty"`
}

// Hold reports whether the PR must be held for human review.
func (r *Result) Hold() bool { return len(r.HoldReasons) > 0 }

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (c *Config) logf(format string, args ...interface{}) {
	if c.Log != nil {
		fmt.Fprintf(c.Log, format+"\n", args...)
	}
}

// Run performs the roll. On error nothing in the repository is modified.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if cfg.Root == "" {
		cfg.Root = "."
	}
	if cfg.ManifestPath == "" {
		cfg.ManifestPath = "go_test/MANIFEST.json"
	}
	if cfg.SHAPath == "" {
		cfg.SHAPath = "go_test/WPT_SHA.json"
	}
	if cfg.MinTestFileRatio == 0 {
		cfg.MinTestFileRatio = 0.9
	}
	if cfg.TruncationFloor == 0 {
		cfg.TruncationFloor = 1000
	}
	manifestPath := filepath.Join(cfg.Root, filepath.FromSlash(cfg.ManifestPath))
	shaPath := filepath.Join(cfg.Root, filepath.FromSlash(cfg.SHAPath))

	// 1. Old state.
	oldSHABytes, err := os.ReadFile(shaPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", cfg.SHAPath, err)
	}
	oldSHA := strings.ToLower(strings.TrimSpace(string(oldSHABytes)))
	if !shaRE.MatchString(oldSHA) {
		return nil, fmt.Errorf("%s does not contain a 40-hex SHA: %q", cfg.SHAPath, oldSHA)
	}
	res := &Result{OldSHA: oldSHA, Compare: "not-fetched", History: "not-configured", Mutations: true}
	note := func(format string, args ...interface{}) {
		s := fmt.Sprintf(format, args...)
		res.Notes = append(res.Notes, s)
		cfg.logf("NOTE: %s", s)
	}
	hold := func(reason string) { res.HoldReasons = append(res.HoldReasons, reason) }

	oldManifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", cfg.ManifestPath, err)
	}
	oldM, oldErr := ParseManifest(oldManifestBytes)
	if oldErr != nil {
		note("previous manifest could not be parsed (%v): metadata mutations disabled", oldErr)
		res.Mutations = false
	}

	// 2. New manifest (validated before anything is written).
	if cfg.Manifests == nil {
		return nil, errors.New("no manifest source configured")
	}
	newBytes, newSHA, err := cfg.Manifests.Fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching the new manifest: %w", err)
	}
	newSHA = strings.ToLower(newSHA)
	if !shaRE.MatchString(newSHA) {
		return nil, fmt.Errorf("new manifest has no valid x-wpt-sha (got %q)", newSHA)
	}
	res.NewSHA = newSHA
	if newSHA == oldSHA {
		res.Outcome = OutcomeNoop
		note("new WPT SHA equals the current one; nothing to do")
		return res, nil
	}
	newM, err := ParseManifest(newBytes)
	if err != nil {
		return nil, fmt.Errorf("new manifest is invalid: %w", err)
	}
	if err := checkManifestSanity(oldM, newM, cfg); err != nil {
		return nil, err
	}
	if oldM != nil && oldM.Version != newM.Version {
		note("manifest format version changed %d -> %d: metadata mutations disabled", oldM.Version, newM.Version)
		res.Mutations = false
		hold(fmt.Sprintf("manifest format version changed (%d -> %d)", oldM.Version, newM.Version))
	}

	// 3. Compare API evidence + ancestry.
	var cmp *Comparison
	if cfg.Compare != nil {
		c, err := cfg.Compare.Compare(ctx, oldSHA, newSHA)
		if err != nil {
			res.Compare = "unavailable: " + err.Error()
			note("compare API unavailable (%v): metadata mutations disabled; CI decides", err)
			res.Mutations = false
		} else {
			if err := c.CheckAncestry(oldSHA); err != nil {
				return nil, err
			}
			cmp = c
			res.Compare = "complete"
			if c.Truncated() {
				res.Compare = "truncated"
				note("compare API file list is truncated (%d files): renames/removals it does not list are left for a human unless proven by identical content", len(c.Files))
			}
		}
	} else {
		res.Compare = "unavailable: not configured"
		res.Mutations = false
	}
	if cmp != nil && oldM != nil {
		if bad := consistency(oldM, newM, cmp); len(bad) > 0 {
			note("manifests disagree with the compare API for %d file(s), e.g. %s: metadata mutations disabled", len(bad), limitList(bad, 5))
			res.Mutations = false
			hold("the manifests do not match the compare API (possible stale or mismatched manifest)")
		}
	}

	// 3b. Real WPT git history (optional third signal).
	var hist *GitRepo
	if cfg.Git != nil {
		switch {
		case !cfg.Git.HasCommit(oldSHA) || !cfg.Git.HasCommit(newSHA):
			res.History = "unavailable: the WPT clone lacks the old or new commit"
			note("WPT git history unavailable (clone lacks %s or %s)", shortSHA(oldSHA), shortSHA(newSHA))
		default:
			ok, err := cfg.Git.IsAncestor(oldSHA, newSHA)
			if err != nil {
				res.History = "unavailable: " + err.Error()
				note("WPT git ancestry check failed (%v); history not used", err)
				break
			}
			if !ok {
				return nil, fmt.Errorf("WPT git: %s is not an ancestor of %s (backwards or diverged roll)", oldSHA, newSHA)
			}
			newTree, err := cfg.Git.Tree(newSHA)
			if err != nil {
				res.History = "unavailable: " + err.Error()
				note("WPT git tree unavailable (%v); history not used", err)
				break
			}
			if bad := treeMismatches(newM, newTree); len(bad) > 0 {
				return nil, fmt.Errorf("new manifest does not match the WPT tree at %s blob-for-blob (%d paths, e.g. %s)", shortSHA(newSHA), len(bad), limitList(bad, 5))
			}
			if oldM != nil {
				oldTree, err := cfg.Git.Tree(oldSHA)
				if err != nil {
					res.History = "unavailable: " + err.Error()
					note("WPT git tree unavailable (%v); history not used", err)
					break
				}
				if bad := treeMismatches(oldM, oldTree); len(bad) > 0 {
					note("previous manifest does not match the WPT tree at %s (%d paths, e.g. %s): metadata mutations disabled", shortSHA(oldSHA), len(bad), limitList(bad, 5))
					res.Mutations = false
					hold("the previous manifest does not match its WPT commit")
				}
			}
			hist = cfg.Git
			res.History = "verified"
		}
	}

	// 4. Plan.
	repo, err := LoadMetaRepo(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("loading metadata: %w", err)
	}
	var plan *Plan
	if res.Mutations {
		plan = BuildPlanWithHistory(oldM, newM, repo, cmp, hist, oldSHA, newSHA, cfg.Policy)
	} else {
		plan = ReportOnlyPlan(newM, repo, "metadata mutations disabled for this roll (see notes)")
	}
	res.Plan = plan
	res.HoldReasons = append(res.HoldReasons, plan.HoldReasons...)

	// 5. Apply with verification; restore everything on failure.
	edits, err := computeEdits(repo, plan)
	if err != nil {
		return nil, fmt.Errorf("planning edits: %w", err)
	}
	all := append([]fileEdit(nil), edits...)
	all = append(all,
		fileEdit{rel: cfg.ManifestPath, orig: oldManifestBytes, content: newBytes},
		fileEdit{rel: cfg.SHAPath, orig: oldSHABytes, content: []byte(newSHA)},
	)
	if err := writeEdits(cfg.Root, all); err != nil {
		return nil, fmt.Errorf("writing: %w", err)
	}
	if err := verifyApplied(cfg.Root, repo, plan, newM, newBytes); err != nil {
		restoreEdits(cfg.Root, all)
		return nil, fmt.Errorf("post-write verification failed (all changes reverted): %w", err)
	}

	res.Outcome = OutcomeRolled
	if n := len(plan.Unresolved); n > 0 {
		// CI is expected to fail; never let the live-manifest fallback
		// (CI=true) auto-merge a roll whose metadata does not resolve
		// against the committed manifest.
		res.HoldReasons = append(res.HoldReasons, fmt.Sprintf("%d test(s) left for a human (see below); the roll must not auto-merge until they are fixed", n))
	}
	res.HoldReasons = uniqueSorted(res.HoldReasons)
	if res.Hold() {
		res.Labels = append(res.Labels, "do not merge yet")
		for _, l := range plan.Labels {
			if l == "interop" {
				res.Labels = append(res.Labels, "interop")
			}
		}
	}
	return res, nil
}

// treeMismatches lists manifest paths whose blob hash is missing from, or
// different in, the git tree (the manifest was not built from that commit).
func treeMismatches(m *Manifest, tree map[string]string) []string {
	var bad []string
	for p, h := range m.hashes {
		if h == "" {
			continue
		}
		if tree[p] != h {
			bad = append(bad, p)
		}
	}
	sort.Strings(bad)
	return bad
}

// checkManifestSanity rejects truncated or structurally regressed manifests.
func checkManifestSanity(oldM, newM *Manifest, cfg Config) error {
	if newM.TestFileCount() == 0 {
		return errors.New("new manifest has no test files")
	}
	if cfg.MinTestFiles > 0 && newM.TestFileCount() < cfg.MinTestFiles {
		return fmt.Errorf("new manifest has only %d test files (minimum %d)", newM.TestFileCount(), cfg.MinTestFiles)
	}
	if oldM == nil {
		return nil
	}
	oldTypes, newTypes := oldM.Types(), newM.Types()
	var missing []string
	for typ, n := range oldTypes {
		if n > 0 && newTypes[typ] == 0 {
			missing = append(missing, typ)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		return fmt.Errorf("new manifest lost item type(s) %v", missing)
	}
	r := cfg.MinTestFileRatio
	dropF := oldM.TestFileCount() - newM.TestFileCount()
	if float64(newM.TestFileCount()) < r*float64(oldM.TestFileCount()) && dropF >= cfg.TruncationFloor {
		return fmt.Errorf("new manifest has %d test files vs %d before (possible truncation)", newM.TestFileCount(), oldM.TestFileCount())
	}
	dropU := oldM.TestURLCount() - newM.TestURLCount()
	if float64(newM.TestURLCount()) < r*float64(oldM.TestURLCount()) && dropU >= cfg.TruncationFloor {
		return fmt.Errorf("new manifest has %d test URLs vs %d before (possible truncation)", newM.TestURLCount(), oldM.TestURLCount())
	}
	return nil
}

// consistency cross-checks the manifests against the compare API: blob SHAs
// of added/modified/renamed files must match the new manifest, removed and
// renamed-away files must be gone from it, added files must not have existed
// before, and modified files must not already carry their new content in the
// old manifest.
func consistency(oldM, newM *Manifest, c *Comparison) []string {
	var bad []string
	for _, f := range c.Files {
		switch f.Status {
		case "added", "modified", "renamed", "changed", "copied":
			if h := newM.Hash(f.Filename); h != "" && f.SHA != "" && !strings.EqualFold(h, f.SHA) {
				bad = append(bad, f.Filename+" (blob mismatch with new manifest)")
			}
		}
		switch f.Status {
		case "added":
			if oldM.HasPath(f.Filename) {
				bad = append(bad, f.Filename+" (added, but already in old manifest)")
			}
		case "modified":
			if h := oldM.Hash(f.Filename); h != "" && f.SHA != "" && strings.EqualFold(h, f.SHA) {
				bad = append(bad, f.Filename+" (modified, but old manifest already has the new blob)")
			}
		case "renamed":
			if f.PreviousFilename != "" && newM.HasPath(f.PreviousFilename) {
				bad = append(bad, f.PreviousFilename+" (renamed away, but still in new manifest)")
			}
		case "removed":
			if newM.HasPath(f.Filename) {
				bad = append(bad, f.Filename+" (removed, but still in new manifest)")
			}
		}
	}
	sort.Strings(bad)
	return bad
}

// verifyApplied re-reads the repository and checks that the result is
// exactly the planned one and that only unresolved entries still dangle.
func verifyApplied(root string, before *MetaRepo, plan *Plan, newM *Manifest, newManifest []byte) error {
	after, err := LoadMetaRepo(root)
	if err != nil {
		return err
	}
	if len(after.ParseErrors) > len(before.ParseErrors) {
		return fmt.Errorf("new YAML parse errors: %v", after.ParseErrors)
	}
	want, _ := expectedMultiset(before.AllTupleKeys(), plan)
	got := after.AllTupleKeys()
	if len(want) != len(got) {
		return fmt.Errorf("tuple multiset mismatch: %d distinct tuples, want %d", len(got), len(want))
	}
	for k, n := range want {
		if got[k] != n {
			return fmt.Errorf("tuple multiset mismatch at %s: %d, want %d", k, got[k], n)
		}
	}
	// Every remaining dangling test must be one we deliberately left.
	left := map[string]bool{}
	for _, u := range plan.Unresolved {
		left[u.TestURL] = true
	}
	for _, g := range danglingGroupsOf(after, newM) {
		if !left[g.url] {
			return fmt.Errorf("test %s still dangles but was not reported as unresolved", g.url)
		}
	}
	// Independent cross-check with the real wpt.fyi implementation used by
	// go_test (guards against any divergence in our ContainsTest mirror):
	// every entry we added must resolve.
	var sm shared.Manifest
	if err := json.Unmarshal(newManifest, &sm); err != nil {
		return fmt.Errorf("shared.Manifest cannot parse the new manifest: %w", err)
	}
	for _, op := range plan.Ops {
		if op.Kind != OpMove {
			continue
		}
		if ok, err := sm.ContainsTest(op.Dest.TestURL()); !ok || err != nil {
			return fmt.Errorf("moved entry %s does not resolve with wpt.fyi/shared (err=%v)", op.Dest.TestURL(), err)
		}
	}
	return nil
}
