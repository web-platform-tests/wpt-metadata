// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/web-platform-tests/wpt.fyi/shared"
	"go.yaml.in/yaml/v4"
)

const (
	oldSHA = "1111111111111111111111111111111111111111"
	newSHA = "2222222222222222222222222222222222222222"
)

// mfile describes one manifest file for tests. A nil entry in urls means the
// base variant (url == null). typ defaults to testharness.
type mfile struct {
	path string
	hash string
	typ  string
	urls []*string
}

func s(v string) *string { return &v }

func plain(path, hash string) mfile { return mfile{path: path, hash: hash, urls: []*string{nil}} }

func multi(path, hash string, urls ...string) mfile {
	m := mfile{path: path, hash: hash}
	for _, u := range urls {
		m.urls = append(m.urls, s(u))
	}
	return m
}

func support(path, hash string) mfile { return mfile{path: path, hash: hash, typ: SupportType} }

func buildManifest(t *testing.T, files ...mfile) []byte {
	t.Helper()
	items := map[string]interface{}{}
	for _, f := range files {
		typ := f.typ
		if typ == "" {
			typ = "testharness"
		}
		trie, _ := items[typ].(map[string]interface{})
		if trie == nil {
			trie = map[string]interface{}{}
			items[typ] = trie
		}
		parts := strings.Split(f.path, "/")
		node := trie
		for _, p := range parts[:len(parts)-1] {
			next, _ := node[p].(map[string]interface{})
			if next == nil {
				next = map[string]interface{}{}
				node[p] = next
			}
			node = next
		}
		leaf := []interface{}{f.hash}
		if typ == SupportType {
			leaf = append(leaf, []interface{}{})
		}
		for _, u := range f.urls {
			if u == nil {
				leaf = append(leaf, []interface{}{nil, map[string]interface{}{}})
			} else {
				leaf = append(leaf, []interface{}{*u, map[string]interface{}{}})
			}
		}
		node[parts[len(parts)-1]] = leaf
	}
	b, err := json.Marshal(map[string]interface{}{"items": items, "url_base": "/", "version": 9})
	require.NoError(t, err)
	return b
}

type cmpFile struct {
	status, name, prev, sha string
	changes                 int
}

func buildCompare(t *testing.T, status string, files ...cmpFile) []byte {
	t.Helper()
	var fs []map[string]interface{}
	for _, f := range files {
		m := map[string]interface{}{"filename": f.name, "status": f.status, "sha": f.sha, "changes": f.changes}
		if f.prev != "" {
			m["previous_filename"] = f.prev
		}
		fs = append(fs, m)
	}
	ahead, behind := 3, 0
	if status == "behind" {
		ahead, behind = 0, 3
	}
	b, err := json.Marshal(map[string]interface{}{
		"status": status, "ahead_by": ahead, "behind_by": behind, "total_commits": ahead,
		"merge_base_commit": map[string]interface{}{"sha": oldSHA},
		"files":             fs,
	})
	require.NoError(t, err)
	return b
}

type fixture struct {
	t       *testing.T
	root    string
	newMan  string
	cmpPath string
}

func newFixture(t *testing.T, oldFiles []mfile, newFiles []mfile, meta map[string]string) *fixture {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "go_test"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "go_test/MANIFEST.json"), buildManifest(t, oldFiles...), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "go_test/WPT_SHA.json"), []byte(oldSHA), 0o644))
	for dir, content := range meta {
		p := filepath.Join(root, filepath.FromSlash(dir), "META.yml")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	aux := t.TempDir()
	f := &fixture{t: t, root: root, newMan: filepath.Join(aux, "new.json"), cmpPath: filepath.Join(aux, "cmp.json")}
	require.NoError(t, os.WriteFile(f.newMan, buildManifest(t, newFiles...), 0o644))
	return f
}

func (f *fixture) compare(status string, files ...cmpFile) *fixture {
	require.NoError(f.t, os.WriteFile(f.cmpPath, buildCompare(f.t, status, files...), 0o644))
	return f
}

type failingCompare struct{}

func (failingCompare) Compare(context.Context, string, string) (*Comparison, error) {
	return nil, errors.New("HTTP 403 rate limited")
}

func (f *fixture) config() Config {
	return Config{
		Root:      f.root,
		Manifests: FileManifestSource{Path: f.newMan, SHA: newSHA},
		Compare:   FileCompareSource{Path: f.cmpPath},
		Policy:    DefaultPolicy(),
	}
}

func (f *fixture) run() (*Result, error) {
	return Run(context.Background(), f.config())
}

// snapshot returns every file under root (relative path -> content).
func (f *fixture) snapshot() map[string]string {
	out := map[string]string{}
	filepath.Walk(f.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(f.root, p)
			b, _ := os.ReadFile(p)
			out[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	return out
}

func (f *fixture) tuples() []string {
	repo, err := LoadMetaRepo(f.root)
	require.NoError(f.t, err)
	var out []string
	for _, mf := range repo.All {
		for _, e := range mf.Entries {
			out = append(out, e.Tuple.String())
		}
	}
	sort.Strings(out)
	return out
}

func (f *fixture) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(rel)))
	return err == nil
}

// ciPasses mirrors go_test: every result must resolve in the rolled manifest
// using the real wpt.fyi shared.Manifest implementation.
func (f *fixture) ciPasses() []string {
	data, err := os.ReadFile(filepath.Join(f.root, "go_test/MANIFEST.json"))
	require.NoError(f.t, err)
	var m shared.Manifest
	require.NoError(f.t, json.Unmarshal(data, &m))
	repo, err := LoadMetaRepo(f.root)
	require.NoError(f.t, err)
	var failures []string
	for _, mf := range repo.All {
		var md shared.Metadata
		require.NoError(f.t, yaml.Unmarshal(mf.Raw, &md))
		for _, l := range md.Links {
			for _, r := range l.Results {
				var ok bool
				var err error
				if r.TestPath == "*" {
					ok, err = m.ContainsFile(mf.Dir)
				} else {
					ok, err = m.ContainsTest(joinDir(mf.Dir, r.TestPath))
				}
				if !ok || err != nil {
					failures = append(failures, joinDir(mf.Dir, r.TestPath))
				}
			}
		}
	}
	return failures
}

func TestPureRenameAutoMerges(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("t/a/x.html", "h1"), plain("t/a/keep.html", "h2")},
		[]mfile{plain("t/b/x.html", "h1"), plain("t/a/keep.html", "h2")},
		map[string]string{"t/a": `links:
  - product: chrome
    url: https://crbug.com/1
    results:
      - test: x.html
        subtest: "sub one"
        status: FAIL
      - test: keep.html
  - label: interop-2026-foo
    results:
      - test: x.html
`}).compare("ahead", cmpFile{"renamed", "t/b/x.html", "t/a/x.html", "h1", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.False(t, res.Hold(), res.HoldReasons)
	assert.Empty(t, res.Plan.Unresolved)
	assert.Len(t, res.Plan.Ops, 2)
	assert.Equal(t, []string{
		`t/a/keep.html product=chrome url=https://crbug.com/1`,
		`t/b/x.html label=interop-2026-foo`,
		`t/b/x.html product=chrome url=https://crbug.com/1 subtest="sub one" status=FAIL`,
	}, f.tuples())
	assert.Empty(t, f.ciPasses())
	sha, _ := os.ReadFile(filepath.Join(f.root, "go_test/WPT_SHA.json"))
	assert.Equal(t, newSHA, string(sha))
}

func TestRenameNeverMergesDifferentLabels(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("t/a/x.html", "h1"), plain("t/b/z.html", "h3")},
		[]mfile{plain("t/b/x.html", "h1"), plain("t/b/z.html", "h3")},
		map[string]string{
			"t/a": "links:\n  - label: interop-2026-bar\n    results:\n      - test: x.html\n  - product: chrome\n    url: https://crbug.com/9\n    label: other\n    results:\n      - test: x.html\n",
			"t/b": "links:\n  - label: interop-2025-foo\n    results:\n      - test: z.html\n  - product: chrome\n    url: https://crbug.com/9\n    results:\n      - test: z.html\n",
		}).compare("ahead", cmpFile{"renamed", "t/b/x.html", "t/a/x.html", "h1", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.False(t, res.Hold())
	assert.Equal(t, []string{
		`t/b/x.html label=interop-2026-bar`,
		`t/b/x.html product=chrome url=https://crbug.com/9 label=other`,
		`t/b/z.html label=interop-2025-foo`,
		`t/b/z.html product=chrome url=https://crbug.com/9`,
	}, f.tuples())
	assert.False(t, f.exists("t/a/META.yml"))
	assert.Empty(t, f.ciPasses())
}

func TestEditedRenameAutoMergesWhenProvenanceIsConsistent(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/scroll-start-target.html", "h1")},
		[]mfile{plain("a/scroll-initial-target.html", "h1-edited")},
		map[string]string{"a": "links:\n  - product: firefox\n    url: https://bugzil.la/1\n    results:\n      - test: scroll-start-target.html\n        subtest: s\n"}).
		compare("ahead", cmpFile{"renamed", "a/scroll-initial-target.html", "a/scroll-start-target.html", "h1-edited", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.False(t, res.Hold())
	assert.Equal(t, []string{`a/scroll-initial-target.html product=firefox url=https://bugzil.la/1 subtest="s"`}, f.tuples())
	assert.Empty(t, f.ciPasses())
}

func TestEditedRenameOfLabeledOrVariantEntryIsLeftForHuman(t *testing.T) {
	for name, meta := range map[string]string{
		"label":   "links:\n  - label: interop-2026-x\n    results:\n      - test: v.html?a\n",
		"variant": "links:\n  - product: firefox\n    url: https://bugzil.la/1\n    results:\n      - test: v.html?a\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t,
				[]mfile{multi("a/v.html", "h1", "a/v.html?a")},
				[]mfile{multi("a/w.html", "h2", "a/w.html?a")},
				map[string]string{"a": meta}).
				compare("ahead", cmpFile{"renamed", "a/w.html", "a/v.html", "h2", 0})
			before := f.snapshot()
			res, err := f.run()
			require.NoError(t, err)
			assert.Empty(t, res.Plan.Ops)
			require.Len(t, res.Plan.Unresolved, 1)
			assert.Equal(t, before["a/META.yml"], f.snapshot()["a/META.yml"])
		})
	}
}

func TestEditedRenameWithSplitSiblingsIsLeftForHuman(t *testing.T) {
	// base-url-detached-document.js was split into -blank and -srcdoc; git
	// pairs it with -blank, but a human may want -srcdoc (wpt-metadata#8269).
	f := newFixture(t,
		[]mfile{plain("h/doc.https.window.js", "h1")},
		[]mfile{plain("h/doc-blank.https.window.js", "h2"), plain("h/doc-srcdoc.https.window.js", "h3")},
		map[string]string{"h": "links:\n  - product: firefox\n    url: https://bugzil.la/1\n    results:\n      - test: doc.https.window.js\n"}).
		compare("ahead", cmpFile{"renamed", "h/doc-blank.https.window.js", "h/doc.https.window.js", "h2", 0},
			cmpFile{"added", "h/doc-srcdoc.https.window.js", "", "h3", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Contains(t, res.Plan.Unresolved[0].Reason, "possible split")
}

func TestEditedRenameContradictedByContentProvenance(t *testing.T) {
	// Renumbering chain t-002->t-003 then t-001->t-002 with templated
	// content: compare pairs t-001->t-003, but t-001's exact content now lives
	// at t-002.
	f := newFixture(t,
		[]mfile{plain("d/t-001.html", "h1"), plain("d/t-002.html", "h2")},
		[]mfile{plain("d/t-002.html", "h1"), plain("d/t-003.html", "h2")},
		map[string]string{"d": "links:\n  - product: firefox\n    url: https://bugzil.la/1\n    results:\n      - test: t-001.html\n  - product: chrome\n    url: https://crbug.com/2\n    results:\n      - test: t-002.html\n"}).
		compare("ahead", cmpFile{"renamed", "d/t-003.html", "d/t-001.html", "h2", 0}, cmpFile{"modified", "d/t-002.html", "", "h1", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Equal(t, before["d/META.yml"], f.snapshot()["d/META.yml"])
}

func TestRenumberingChainDeletionIsRefused(t *testing.T) {
	// Endpoint diff D t-001 / M t-002 / A t-003: the content of the "removed"
	// t-001 now lives at t-002, so never delete.
	f := newFixture(t,
		[]mfile{plain("d/t-001.html", "h1"), plain("d/t-002.html", "h2")},
		[]mfile{plain("d/t-002.html", "h1"), plain("d/t-003.html", "h2x")},
		map[string]string{"d": "links:\n  - product: firefox\n    url: https://bugzil.la/1\n    results:\n      - test: t-001.html\n"}).
		compare("ahead", cmpFile{"removed", "d/t-001.html", "", "h1", 0}, cmpFile{"modified", "d/t-002.html", "", "h1", 0}, cmpFile{"added", "d/t-003.html", "", "h2x", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Equal(t, before["d/META.yml"], f.snapshot()["d/META.yml"])
}

func TestCrossTreePureRenameIsHeld(t *testing.T) {
	// A tiny file deleted in one suite and an unrelated identical file added
	// in another looks like R100 at the endpoints.
	f := newFixture(t,
		[]mfile{plain("css/a/tiny-crash.html", "h1")},
		[]mfile{plain("dom/b/other-crash.html", "h1")},
		map[string]string{"css/a": "links:\n  - label: interop-2026-x\n    results:\n      - test: tiny-crash.html\n"}).
		compare("ahead", cmpFile{"renamed", "dom/b/other-crash.html", "css/a/tiny-crash.html", "h1", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.True(t, res.Hold())
	assert.Equal(t, []string{"do not merge yet", "interop"}, res.Labels)
}

func TestRemovedTestDeletedAutomatically(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/gone.html", "h1"), plain("a/keep.html", "h2")},
		[]mfile{plain("a/keep.html", "h2")},
		map[string]string{"a": "links:\n  - product: safari\n    url: https://webkit.org/b/1\n    results:\n      - test: gone.html\n      - test: keep.html\n"}).
		compare("ahead", cmpFile{"removed", "a/gone.html", "", "h1", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.False(t, res.Hold())
	assert.Equal(t, []string{`a/keep.html product=safari url=https://webkit.org/b/1`}, f.tuples())
}

func TestRemovedLabeledEntryIsLeftForHuman(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/gone.html", "h1"), plain("a/keep.html", "h2")},
		[]mfile{plain("a/keep.html", "h2")},
		map[string]string{"a": "links:\n  - label: interop-2026-x\n    results:\n      - test: gone.html\n      - test: keep.html\n"}).
		compare("ahead", cmpFile{"removed", "a/gone.html", "", "h1", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Equal(t, before["a/META.yml"], f.snapshot()["a/META.yml"])
}

func TestRemovalWithSuccessorOrRenumberingIsLeftForHuman(t *testing.T) {
	for name, tc := range map[string][2]string{
		"successor":   {"a/t.html", "a/t.any.js"},
		"moved":       {"a/t.html", "b/t.html"},
		"renumbering": {"a/t-001.html", "a/t-003.html"},
	} {
		t.Run(name, func(t *testing.T) {
			gone, added := tc[0], tc[1]
			f := newFixture(t,
				[]mfile{plain(gone, "h1")},
				[]mfile{plain(added, "h9")},
				map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/2\n    results:\n      - test: " + path.Base(gone) + "\n"}).
				compare("ahead", cmpFile{"removed", gone, "", "h1", 0}, cmpFile{"added", added, "", "h9", 0})
			res, err := f.run()
			require.NoError(t, err)
			assert.Empty(t, res.Plan.Ops)
			require.Len(t, res.Plan.Unresolved, 1)
		})
	}
}

func TestRemovalNextToUnrelatedAdditionIsDeleted(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/view-transition-is-anchor-auto.html", "h1")},
		[]mfile{plain("a/to-scale-zero.html", "h9")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/2\n    results:\n      - test: view-transition-is-anchor-auto.html\n"}).
		compare("ahead", cmpFile{"removed", "a/view-transition-is-anchor-auto.html", "", "h1", 0}, cmpFile{"added", "a/to-scale-zero.html", "", "h9", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.False(t, res.Hold())
	assert.Len(t, res.Plan.Ops, 1)
	assert.Empty(t, f.tuples())
}

func TestIdenticalContentWithoutCompareRenameIsLeftForHumanByDefault(t *testing.T) {
	mk := func() *fixture {
		return newFixture(t,
			[]mfile{plain("t/a/x.html", "h1")},
			[]mfile{plain("t/c/z.html", "h1")},
			map[string]string{"t/a": "links:\n  - product: chrome\n    url: https://crbug.com/3\n    results:\n      - test: x.html\n"}).
			compare("ahead", cmpFile{"removed", "t/a/x.html", "", "h1", 0}, cmpFile{"added", "t/c/z.html", "", "h1", 0})
	}
	f := mk()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Contains(t, res.Plan.Unresolved[0].Hint, "t/c/z.html")

	f = mk()
	cfg := f.config()
	cfg.Policy.HashOnlyMoves = true
	res, err = Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.True(t, res.Hold())
	assert.Equal(t, []string{`t/c/z.html product=chrome url=https://crbug.com/3`}, f.tuples())
	assert.Empty(t, f.ciPasses())
}

func TestBackwardsRollAbortsWithoutChanges(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1")},
		[]mfile{plain("b/y.html", "h1")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: x.html\n"}).
		compare("behind", cmpFile{"renamed", "b/y.html", "a/x.html", "h1", 0})
	before := f.snapshot()
	_, err := f.run()
	require.Error(t, err)
	assert.Equal(t, before, f.snapshot())
}

func TestTruncatedManifestAbortsWithoutChanges(t *testing.T) {
	var oldFiles, newFiles []mfile
	for i := 0; i < 20; i++ {
		p := "d/t" + string(rune('a'+i)) + ".html"
		oldFiles = append(oldFiles, plain(p, "h"+p))
		if i < 10 {
			newFiles = append(newFiles, plain(p, "h"+p))
		}
	}
	f := newFixture(t, oldFiles, newFiles, map[string]string{"d": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: tz.html\n"})
	f.compare("ahead")
	before := f.snapshot()
	cfg := f.config()
	cfg.TruncationFloor = 5
	_, err := Run(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "truncation")
	assert.Equal(t, before, f.snapshot())
}

func TestCompareUnavailableRollsWithoutMutations(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1")},
		[]mfile{plain("b/y.html", "h1")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: x.html\n"})
	cfg := f.config()
	cfg.Compare = failingCompare{}
	res, err := Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.False(t, res.Mutations)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Equal(t, []string{`a/x.html product=chrome url=https://crbug.com/1`}, f.tuples())
	assert.Equal(t, []string{"a/x.html"}, f.ciPasses())
}

func TestMultiGlobalAndVariantRename(t *testing.T) {
	f := newFixture(t,
		[]mfile{multi("w/a/t.any.js", "h1", "w/a/t.any.html?1-10", "w/a/t.any.html?11-20", "w/a/t.any.worker.html?1-10", "w/a/t.any.worker.html?11-20")},
		[]mfile{multi("w/b/t.any.js", "h1", "w/b/t.any.html?1-10", "w/b/t.any.html?11-20", "w/b/t.any.worker.html?1-10", "w/b/t.any.worker.html?11-20")},
		map[string]string{"w/a": "links:\n  - product: chrome\n    url: https://crbug.com/5\n    results:\n      - test: t.any.html?1-10\n      - test: t.any.worker.html?11-20\n        subtest: s\n"}).
		compare("ahead", cmpFile{"renamed", "w/b/t.any.js", "w/a/t.any.js", "h1", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.False(t, res.Hold())
	assert.Equal(t, []string{
		`w/b/t.any.html?1-10 product=chrome url=https://crbug.com/5`,
		`w/b/t.any.worker.html?11-20 product=chrome url=https://crbug.com/5 subtest="s"`,
	}, f.tuples())
	assert.Empty(t, f.ciPasses())
}

func TestVariantChangeIsLeftForHuman(t *testing.T) {
	f := newFixture(t,
		[]mfile{multi("a/v.html", "h1", "a/v.html?a", "a/v.html?b")},
		[]mfile{multi("a/v.html", "h2", "a/v.html?a", "a/v.html?c")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/6\n    results:\n      - test: v.html?b\n      - test: v.html?a\n"}).
		compare("ahead", cmpFile{"modified", "a/v.html", "", "h2", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Equal(t, before["a/META.yml"], f.snapshot()["a/META.yml"])
}

func TestRenameOntoExistingPathIsLeftForHuman(t *testing.T) {
	// Chain: x -> y while the old y was renamed to z. y existed before, so the
	// x -> y move is refused; y -> z (pure) proceeds.
	f := newFixture(t,
		[]mfile{plain("a/x.html", "hx"), plain("a/y.html", "hy")},
		[]mfile{plain("a/y.html", "hx"), plain("a/z.html", "hy")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/7\n    results:\n      - test: x.html\n      - test: y.html\n"}).
		compare("ahead", cmpFile{"renamed", "a/y.html", "a/x.html", "hx", 0}, cmpFile{"renamed", "a/z.html", "a/y.html", "hy", 0})
	res, err := f.run()
	require.NoError(t, err)
	// x.html is dangling; y.html still resolves (it is the new content of x), so
	// it is never touched; x.html cannot be moved onto a pre-existing path.
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Equal(t, "a/x.html", res.Plan.Unresolved[0].TestURL)
	assert.Empty(t, res.Plan.Ops)
}

func TestValidEntriesAreNeverTouched(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1")},
		[]mfile{plain("a/x.html", "h1"), plain("b/x.html", "h1")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/8\n    results:\n      - test: x.html\n"}).
		compare("ahead", cmpFile{"renamed", "b/x.html", "a/x.html", "h1", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	assert.Equal(t, before["a/META.yml"], f.snapshot()["a/META.yml"])
}

func TestStaleEntryIsLeftForHuman(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1")},
		[]mfile{plain("a/x.html", "h1")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/8\n    results:\n      - test: never.html\n"}).
		compare("ahead", cmpFile{"removed", "a/never.html", "", "h0", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
}

func TestSiblingAtomicity(t *testing.T) {
	f := newFixture(t,
		[]mfile{multi("a/t.any.js", "h1", "a/t.any.html", "a/t.any.serviceworker.html")},
		[]mfile{multi("b/t.any.js", "h2", "b/t.any.html")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/5\n    results:\n      - test: t.any.html\n      - test: t.any.serviceworker.html\n"}).
		compare("ahead", cmpFile{"renamed", "b/t.any.js", "a/t.any.js", "h2", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	assert.Len(t, res.Plan.Unresolved, 2)
	assert.Equal(t, before["a/META.yml"], f.snapshot()["a/META.yml"])
}

func TestDedupeAtDestination(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1")},
		[]mfile{plain("b/y.html", "h1")},
		map[string]string{
			"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: x.html\n",
			"b": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: y.html\n",
		}).compare("ahead", cmpFile{"renamed", "b/y.html", "a/x.html", "h1", 0})
	_, err := f.run()
	require.NoError(t, err)
	assert.Equal(t, []string{`b/y.html product=chrome url=https://crbug.com/1`}, f.tuples())
}

func TestManifestCompareMismatchDisablesMutations(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1")},
		[]mfile{plain("b/y.html", "h1")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: x.html\n"}).
		compare("ahead", cmpFile{"renamed", "b/y.html", "a/x.html", "OTHER", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.False(t, res.Mutations)
	assert.True(t, res.Hold())
	assert.Equal(t, []string{`a/x.html product=chrome url=https://crbug.com/1`}, f.tuples())
}

func TestMultilineSubtestPreservedOnMove(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1")},
		[]mfile{plain("b/y.html", "h1")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: x.html\n        subtest: \"\\n  View transitions\\u0085 x\"\n"}).
		compare("ahead", cmpFile{"renamed", "b/y.html", "a/x.html", "h1", 0})
	_, err := f.run()
	require.NoError(t, err)
	repo, err := LoadMetaRepo(f.root)
	require.NoError(t, err)
	require.Len(t, repo.All, 1)
	require.Len(t, repo.All[0].Entries, 1)
	assert.Equal(t, "\n  View transitions\u0085 x", *repo.All[0].Entries[0].Subtest)
}

func TestSameDirectoryRename(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("a/x.html", "h1"), plain("a/k.html", "h2")},
		[]mfile{plain("a/y.html", "h1"), plain("a/k.html", "h2")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: k.html\n      - test: x.html\n        status: TIMEOUT\n"}).
		compare("ahead", cmpFile{"renamed", "a/y.html", "a/x.html", "h1", 0})
	_, err := f.run()
	require.NoError(t, err)
	assert.Equal(t, []string{
		`a/k.html product=chrome url=https://crbug.com/1`,
		`a/y.html product=chrome url=https://crbug.com/1 status=TIMEOUT`,
	}, f.tuples())
}

func TestTruncatedCompareRefusesUnlistedDeletion(t *testing.T) {
	var cf []cmpFile
	for i := 0; i < CompareFileCap; i++ {
		cf = append(cf, cmpFile{"modified", "z/f" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + ".txt", "", "", 0})
	}
	f := newFixture(t,
		[]mfile{plain("a/gone.html", "h1"), plain("a/keep.html", "h2")},
		[]mfile{plain("a/keep.html", "h2")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: gone.html\n"}).
		compare("ahead", cf...)
	res, err := f.run()
	require.NoError(t, err)
	assert.Equal(t, "truncated", res.Compare)
	assert.Empty(t, res.Plan.Ops)
	assert.Len(t, res.Plan.Unresolved, 1)
}

func TestDeterministicOutput(t *testing.T) {
	mk := func() *fixture {
		return newFixture(t,
			[]mfile{plain("a/x1.html", "h1"), plain("a/x2.html", "h2"), plain("a/x3.html", "h3")},
			[]mfile{plain("c/y1.html", "h1"), plain("b/y2.html", "h2")},
			map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: x1.html\n      - test: x2.html\n      - test: x3.html\n  - label: interop-2026-q\n    results:\n      - test: x2.html\n"}).
			compare("ahead",
				cmpFile{"renamed", "b/y2.html", "a/x2.html", "h2", 0},
				cmpFile{"renamed", "c/y1.html", "a/x1.html", "h1", 0},
				cmpFile{"removed", "a/x3.html", "", "h3", 0})
	}
	f1, f2 := mk(), mk()
	_, err := f1.run()
	require.NoError(t, err)
	_, err = f2.run()
	require.NoError(t, err)
	assert.Equal(t, f1.snapshot(), f2.snapshot())
	assert.Empty(t, f1.ciPasses())
}

func TestGitHubOutputs(t *testing.T) {
	f := newFixture(t,
		[]mfile{plain("css/a/tiny-crash.html", "h1")},
		[]mfile{plain("dom/b/other-crash.html", "h1")},
		map[string]string{"css/a": "links:\n  - label: interop-2026-x\n    results:\n      - test: tiny-crash.html\n"}).
		compare("ahead", cmpFile{"renamed", "dom/b/other-crash.html", "css/a/tiny-crash.html", "h1", 0})
	res, err := f.run()
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "out")
	require.NoError(t, WriteOutputs(res, out, "", "", ""))
	b, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(b), "hold=true\n")
	assert.Contains(t, string(b), "labels=do not merge yet,interop\n")
	assert.Contains(t, string(b), "pr_body<<WPT_ROLL_EOF_")
}

func TestNoopWhenSHAUnchanged(t *testing.T) {
	f := newFixture(t, []mfile{plain("a/x.html", "h1")}, []mfile{plain("a/x.html", "h1")}, nil)
	cfg := f.config()
	cfg.Manifests = FileManifestSource{Path: f.newMan, SHA: oldSHA}
	before := f.snapshot()
	res, err := Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.Equal(t, OutcomeNoop, res.Outcome)
	assert.Equal(t, before, f.snapshot())
}

func TestSupportFilesAndJSShell(t *testing.T) {
	jsshell := mfile{path: "w/c.any.js", hash: "h1", urls: []*string{nil, s("w/c.any.html")}}
	m, err := ParseManifest(buildManifest(t, jsshell, support("w/resources/r.js", "h5")))
	require.NoError(t, err)
	var sm shared.Manifest
	require.NoError(t, json.Unmarshal(buildManifest(t, jsshell, support("w/resources/r.js", "h5")), &sm))
	for _, u := range []string{"w/c.any.js", "w/c.any.html", "w/c.any.worker.html", "w/resources/r.js", "w/nope.html", "w/c.any.html?x"} {
		got, gotErr := m.ContainsTest(u)
		want, wantErr := sm.ContainsTest(u)
		assert.Equal(t, want, got, u)
		assert.Equal(t, wantErr != nil, gotErr != nil, u)
	}
	assert.True(t, m.ContainsFile("w/resources"))
	assert.Equal(t, []string{"w/c.any.html", "w/c.any.js"}, m.File("w/c.any.js").URLs)
}

func TestWatchdogHoldsWhenValidEntryContentMovedAway(t *testing.T) {
	// Rename a->b, then an unrelated new a is added:
	// the metadata stays CI-valid on the new a.html, so it is never touched,
	// but the PR is held because a's previous content now lives at b.html.
	f := newFixture(t,
		[]mfile{plain("d/a.html", "h1")},
		[]mfile{plain("d/a.html", "h2"), plain("d/b.html", "h1")},
		map[string]string{"d": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: a.html\n"}).
		compare("ahead", cmpFile{"modified", "d/a.html", "", "h2", 0}, cmpFile{"added", "d/b.html", "", "h1", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	assert.True(t, res.Hold())
	require.Len(t, res.Plan.Watch, 1)
	assert.Equal(t, before["d/META.yml"], f.snapshot()["d/META.yml"])
}

func TestRemovedVariantWithoutReplacementIsDeletedAndHeld(t *testing.T) {
	mk := func(meta string, status string) *fixture {
		return newFixture(t,
			[]mfile{multi("f/i.window.js", "h1", "f/i.window.html?a", "f/i.window.html?b")},
			[]mfile{multi("f/i.window.js", "h2", "f/i.window.html?a")},
			map[string]string{"f": meta}).
			compare("ahead", cmpFile{status, "f/i.window.js", "", "h2", 0})
	}
	f := mk("links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: i.window.html?a\n      - test: i.window.html?b\n", "modified")
	res, err := f.run()
	require.NoError(t, err)
	assert.True(t, res.Hold(), "a removed variant may have been folded into a surviving one")
	assert.Len(t, res.Plan.Ops, 1)
	assert.Equal(t, []string{`f/i.window.html?a product=chrome url=https://crbug.com/1`}, f.tuples())
	assert.Empty(t, f.ciPasses())

	// Labeled entries are left for a human.
	f = mk("links:\n  - label: interop-2026-x\n    results:\n      - test: i.window.html?b\n", "modified")
	res, err = f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	assert.Len(t, res.Plan.Unresolved, 1)
}

func TestEditedRenameNextToModifiedTestIsLeftForHuman(t *testing.T) {
	// One-commit renumbering with 1-line edits:
	// compare pairs t-001->t-003 (edited) and reports t-002 as modified; no
	// blob provenance exists, so only the modified neighbour reveals it.
	f := newFixture(t,
		[]mfile{plain("d/t-001.html", "h1"), plain("d/t-002.html", "h2")},
		[]mfile{plain("d/t-002.html", "h1x"), plain("d/t-003.html", "h2x")},
		map[string]string{"d": "links:\n  - product: firefox\n    url: https://bugzil.la/1\n    results:\n      - test: t-001.html\n  - product: chrome\n    url: https://crbug.com/2\n    results:\n      - test: t-002.html\n"}).
		compare("ahead", cmpFile{"renamed", "d/t-003.html", "d/t-001.html", "h2x", 0}, cmpFile{"modified", "d/t-002.html", "", "h1x", 0})
	before := f.snapshot()
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Equal(t, before["d/META.yml"], f.snapshot()["d/META.yml"])
	// The modified-neighbour guard alone also refuses it (names related).
	p := &planner{modifiedTestsByDir: map[string][]string{"d": {"d/t-002.html"}}}
	assert.Equal(t, []string{"d/t-002.html"}, p.modifiedNeighbours("d/t-001.html", "d/t-003.html"))
}

func TestRemovalNextToModifiedTestIsHeld(t *testing.T) {
	// foo-a.html removed while foo.html was modified: its cases may have been
	// folded into foo.html, so the deletion is only proposed.
	f := newFixture(t,
		[]mfile{plain("a/foo-a.html", "h1"), plain("a/foo.html", "h2")},
		[]mfile{plain("a/foo.html", "h3")},
		map[string]string{"a": "links:\n  - product: chrome\n    url: https://crbug.com/2\n    results:\n      - test: foo-a.html\n"}).
		compare("ahead", cmpFile{"removed", "a/foo-a.html", "", "h1", 0}, cmpFile{"modified", "a/foo.html", "", "h3", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.True(t, res.Hold())
	assert.Len(t, res.Plan.Ops, 1)
	assert.Empty(t, f.tuples())
}

func TestEditedRenameBetweenUnrelatedNamesIsLeftForHuman(t *testing.T) {
	// A ~60% content-similarity pairing between unrelated names is not
	// evidence of the same test.
	f := newFixture(t,
		[]mfile{plain("d/alpha-feature.html", "h1")},
		[]mfile{plain("d/gamma-behaviour.html", "h2")},
		map[string]string{"d": "links:\n  - product: safari\n    url: https://webkit.org/b/1\n    results:\n      - test: alpha-feature.html\n"}).
		compare("ahead", cmpFile{"renamed", "d/gamma-behaviour.html", "d/alpha-feature.html", "h2", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.True(t, relatedNames("a/scroll-start-target-computed.html", "b/scroll-initial-target-computed.html"))
	assert.True(t, relatedNames("a/after-transition-uncancelable.html", "b/precommitHandler-uncancelable.html"))
	assert.False(t, relatedNames("a/t-001.html", "a/t-003.html"))
	assert.False(t, relatedNames("a/alpha-feature.html", "a/gamma-behaviour.html"))
	assert.False(t, relatedNames("a/test-alpha.html", "a/test-beta.html"))
	assert.False(t, relatedNames("a/foo-crash.html", "a/bar-crash.html"))
}

func TestLoneRelocationWithNewNameIsHeld(t *testing.T) {
	// Same suite, different directory AND name, no other rename between the
	// two directories: held, not auto-merged.
	f := newFixture(t,
		[]mfile{plain("css/a/tiny-crash.html", "h1")},
		[]mfile{plain("css/b/other-crash.html", "h1")},
		map[string]string{"css/a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: tiny-crash.html\n"}).
		compare("ahead", cmpFile{"renamed", "css/b/other-crash.html", "css/a/tiny-crash.html", "h1", 0})
	res, err := f.run()
	require.NoError(t, err)
	assert.True(t, res.Hold())

	// A batch move between the same directories is a coherent restructure.
	f = newFixture(t,
		[]mfile{plain("css/a/one-crash.html", "h1"), plain("css/a/two-crash.html", "h2")},
		[]mfile{plain("css/b/first-crash.html", "h1"), plain("css/b/second-crash.html", "h2")},
		map[string]string{"css/a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: one-crash.html\n"}).
		compare("ahead", cmpFile{"renamed", "css/b/first-crash.html", "css/a/one-crash.html", "h1", 0},
			cmpFile{"renamed", "css/b/second-crash.html", "css/a/two-crash.html", "h2", 0})
	res, err = f.run()
	require.NoError(t, err)
	assert.False(t, res.Hold())
	assert.Equal(t, []string{`css/b/first-crash.html product=chrome url=https://crbug.com/1`}, f.tuples())
}

func TestEditedRenameWithLargeEditIsHeld(t *testing.T) {
	// Weak pairing within a templated family:
	// related names but 28 changed lines -> proposed, never auto-merged.
	f := newFixture(t,
		[]mfile{plain("d/feature-basic.html", "h1")},
		[]mfile{plain("d/feature-advanced.html", "h2")},
		map[string]string{"d": "links:\n  - product: safari\n    url: https://webkit.org/b/1\n    results:\n      - test: feature-basic.html\n"}).
		compare("ahead", cmpFile{"renamed", "d/feature-advanced.html", "d/feature-basic.html", "h2", 28})
	res, err := f.run()
	require.NoError(t, err)
	assert.True(t, res.Hold())
	require.Len(t, res.Plan.Ops, 1)
	assert.Equal(t, TierHold, res.Plan.Ops[0].Tier)
}
