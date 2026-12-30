// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wptRepo is a throwaway git repository standing in for a WPT clone.
type wptRepo struct {
	t   *testing.T
	dir string
}

func newWPTRepo(t *testing.T) *wptRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	r := &wptRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "master")
	return r
}

func (r *wptRepo) git(args ...string) string {
	r.t.Helper()
	c := exec.Command("git", args...)
	c.Dir = r.dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_NOSYSTEM=1", "HOME="+r.dir)
	out, err := c.CombinedOutput()
	require.NoError(r.t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func (r *wptRepo) write(p, content string) {
	r.t.Helper()
	full := filepath.Join(r.dir, filepath.FromSlash(p))
	require.NoError(r.t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(r.t, os.WriteFile(full, []byte(content), 0o644))
}

func (r *wptRepo) commit(msg string) string {
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

// manifestAt lists every blob at sha as a plain test file.
func (r *wptRepo) manifestAt(sha string) []mfile {
	tree, err := (&GitRepo{Dir: filepath.Join(r.dir, ".git")}).Tree(sha)
	require.NoError(r.t, err)
	var out []mfile
	for p, h := range tree {
		out = append(out, plain(p, h))
	}
	return out
}

func (r *wptRepo) fixture(t *testing.T, oldSHA, newSHA string, meta map[string]string) (*fixture, Config) {
	f := newFixture(t, r.manifestAt(oldSHA), r.manifestAt(newSHA), meta)
	require.NoError(t, os.WriteFile(filepath.Join(f.root, "go_test/WPT_SHA.json"), []byte(oldSHA), 0o644))
	cfg := f.config()
	cfg.Manifests = FileManifestSource{Path: f.newMan, SHA: newSHA}
	cfg.Git = &GitRepo{Dir: filepath.Join(r.dir, ".git")}
	return f, cfg
}

func writeCompare(t *testing.T, f *fixture, oldSHA string, files ...cmpFile) {
	t.Helper()
	b := buildCompare(t, "ahead", files...)
	b = []byte(strings.Replace(string(b), "1111111111111111111111111111111111111111", oldSHA, 1))
	require.NoError(t, os.WriteFile(f.cmpPath, b, 0o644))
}

func TestHistoryVetoesEndpointRenameOfUnrelatedIdenticalFile(t *testing.T) {
	// s41b: a tiny test is deleted in one commit and an unrelated identical
	// file is added by another; the endpoint compare reports R100.
	r := newWPTRepo(t)
	r.write("css/a/tiny-crash.html", "<!doctype html><div></div>\n")
	r.write("css/a/keep.html", "keep\n")
	old := r.commit("base")
	require.NoError(t, os.Remove(filepath.Join(r.dir, "css/a/tiny-crash.html")))
	r.commit("remove tiny")
	r.write("css/b/other-crash.html", "<!doctype html><div></div>\n")
	newSHA := r.commit("add other")
	blob := r.git("rev-parse", newSHA+":css/b/other-crash.html")

	f, cfg := r.fixture(t, old, newSHA, map[string]string{"css/a": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: tiny-crash.html\n"})
	writeCompare(t, f, old, cmpFile{"renamed", "css/b/other-crash.html", "css/a/tiny-crash.html", blob, 0})
	res, err := Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.Equal(t, "verified", res.History)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Contains(t, res.Plan.Unresolved[0].Reason, "per-commit WPT history disagrees")
}

func TestHistorySuppliesPastCapEvidenceButOnlyHolds(t *testing.T) {
	r := newWPTRepo(t)
	r.write("fenced/gone.https.html", "gone\n")
	r.write("fenced/keep.https.html", "keep\n")
	r.write("css/x/a-move.html", "move me\n")
	old := r.commit("base")
	require.NoError(t, os.Remove(filepath.Join(r.dir, "fenced/gone.https.html")))
	require.NoError(t, os.MkdirAll(filepath.Join(r.dir, "css/y"), 0o755))
	r.git("mv", "css/x/a-move.html", "css/y/a-move.html")
	newSHA := r.commit("remove + move")

	f, cfg := r.fixture(t, old, newSHA, map[string]string{
		"fenced": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: gone.https.html\n",
		"css/x":  "links:\n  - product: firefox\n    url: https://bugzil.la/2\n    results:\n      - test: a-move.html\n",
	})
	// A truncated compare (300 unrelated files) that lists neither change.
	var cf []cmpFile
	for i := 0; i < CompareFileCap; i++ {
		cf = append(cf, cmpFile{"modified", "zz/f" + strings.Repeat("y", i/26) + string(rune('a'+i%26)) + ".txt", "", "", 0})
	}
	writeCompare(t, f, old, cf...)
	res, err := Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.Equal(t, "truncated", res.Compare)
	assert.True(t, res.Hold())
	require.Len(t, res.Plan.Ops, 2)
	for _, op := range res.Plan.Ops {
		assert.Equal(t, TierHold, op.Tier, op.Reason)
		assert.Contains(t, op.Signals, "H:per-commit-history")
	}
	assert.Equal(t, []string{`css/y/a-move.html product=firefox url=https://bugzil.la/2`}, f.tuples())
	assert.Empty(t, f.ciPasses())
}

func TestHistoryRejectsManifestNotMatchingTree(t *testing.T) {
	r := newWPTRepo(t)
	r.write("a/x.html", "x\n")
	old := r.commit("base")
	r.write("a/y.html", "y\n")
	newSHA := r.commit("add y")
	f, cfg := r.fixture(t, old, newSHA, nil)
	// Serve a manifest whose blob for a/y.html is wrong (stale/other commit).
	require.NoError(t, os.WriteFile(f.newMan, buildManifest(t, plain("a/x.html", r.git("rev-parse", old+":a/x.html")), plain("a/y.html", "0000000000000000000000000000000000000000")), 0o644))
	writeCompare(t, f, old, cmpFile{"added", "a/y.html", "", r.git("rev-parse", newSHA+":a/y.html"), 0})
	before := f.snapshot()
	_, err := Run(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "blob-for-blob")
	assert.Equal(t, before, f.snapshot())
}

func TestHistoryRejectsBackwardsRoll(t *testing.T) {
	r := newWPTRepo(t)
	r.write("a/x.html", "x\n")
	first := r.commit("base")
	r.write("a/y.html", "y\n")
	second := r.commit("add y")
	// Roll "from" the newer commit "to" the older one; the compare fixture
	// lies (says ahead), git history must still refuse.
	f, cfg := r.fixture(t, second, first, nil)
	writeCompare(t, f, second)
	before := f.snapshot()
	_, err := Run(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not an ancestor")
	assert.Equal(t, before, f.snapshot())
}

func TestHistoryOnlyRemovalInConsolidatingCommitIsLeftForHuman(t *testing.T) {
	// html5lib_*.html tests folded into a new html5lib_url.html?file=... test
	// in one commit (wpt-metadata#9029): history sees D + A, not a removal.
	r := newWPTRepo(t)
	r.write("p/html5lib_adoption01.html", "adoption\n")
	r.write("p/keep.html", "keep\n")
	old := r.commit("base")
	require.NoError(t, os.Remove(filepath.Join(r.dir, "p/html5lib_adoption01.html")))
	r.write("p/html5lib_url.html", "consolidated runner\n")
	newSHA := r.commit("consolidate")
	f, cfg := r.fixture(t, old, newSHA, map[string]string{"p": "links:\n  - product: chrome\n    url: https://crbug.com/1\n    results:\n      - test: html5lib_adoption01.html\n"})
	var cf []cmpFile
	for i := 0; i < CompareFileCap; i++ {
		cf = append(cf, cmpFile{"modified", "zz/f" + strings.Repeat("y", i/26) + string(rune('a'+i%26)) + ".txt", "", "", 0})
	}
	writeCompare(t, f, old, cf...)
	res, err := Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Ops)
	require.Len(t, res.Plan.Unresolved, 1)
	assert.Contains(t, res.Plan.Unresolved[0].Reason, "consolidation")
}

func TestGitRepoTimeoutReturnsUnknownTrace(t *testing.T) {
	r := newWPTRepo(t)
	r.write("a/old.html", "x\n")
	old := r.commit("base")
	r.git("mv", "a/old.html", "a/new.html")
	newSHA := r.commit("rename")

	repo := &GitRepo{Dir: filepath.Join(r.dir, ".git"), CmdTimeout: time.Nanosecond}
	tr := repo.TracePath(old, newSHA, "a/old.html")
	assert.Equal(t, "unknown", tr.Kind)
	assert.NotEmpty(t, tr.Reason)
}
