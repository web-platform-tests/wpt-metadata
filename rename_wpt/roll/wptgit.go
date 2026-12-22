// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultGitCmdTimeout  = 30 * time.Second
	defaultGitTreeTimeout = 2 * time.Minute
)

// GitRepo reads history from a local (typically blobless, bare) clone of
// web-platform-tests/wpt. Commits and trees are always present in a blobless
// clone; the few blobs needed for inexact rename detection are fetched
// lazily by git (or must be present when running offline).
type GitRepo struct {
	Dir string
	// CmdTimeout caps individual git commands (cat-file, merge-base, log,
	// diff-tree). Defaults to defaultGitCmdTimeout when <= 0.
	CmdTimeout time.Duration
	// TreeTimeout caps full-tree ls-tree scans. Defaults to
	// defaultGitTreeTimeout when <= 0.
	TreeTimeout time.Duration

	mu       sync.Mutex
	diffs    map[string]map[string]historyOp // commit -> old path -> op
	removals map[string][]string             // path + "\x00" + range -> removing commits
}

// historyOp is what one first-parent commit did to one path.
type historyOp struct {
	status string // R (renamed), D (deleted), M (modified)
	target string // rename target
	score  int    // rename similarity
}

func (r *GitRepo) cmdTimeout() time.Duration {
	if r.CmdTimeout > 0 {
		return r.CmdTimeout
	}
	return defaultGitCmdTimeout
}

func (r *GitRepo) treeTimeout() time.Duration {
	if r.TreeTimeout > 0 {
		return r.TreeTimeout
	}
	return defaultGitTreeTimeout
}

func (r *GitRepo) cmd(ctx context.Context, args ...string) *exec.Cmd {
	base := []string{
		"--git-dir=" + r.Dir,
		"-c", "core.quotepath=off",
		"-c", "diff.renames=false",
		"-c", "diff.renameLimit=20000",
		"-c", "log.showSignature=false",
	}
	c := exec.CommandContext(ctx, "git", append(base, args...)...)
	c.Env = append(os.Environ(), "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	return c
}

func (r *GitRepo) runWithTimeout(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := r.cmd(ctx, args...)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("git %s timed out after %s: %w", strings.Join(args, " "), timeout, ctx.Err())
		}
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (r *GitRepo) run(args ...string) ([]byte, error) {
	return r.runWithTimeout(r.cmdTimeout(), args...)
}

// HasCommit reports whether sha is a commit in the repository.
func (r *GitRepo) HasCommit(sha string) bool {
	if r == nil || r.Dir == "" || !shaRE.MatchString(sha) {
		return false
	}
	out, err := r.run("cat-file", "-t", sha)
	return err == nil && strings.TrimSpace(string(out)) == "commit"
}

// IsAncestor reports whether a is an ancestor of (or equal to) b.
func (r *GitRepo) IsAncestor(a, b string) (bool, error) {
	timeout := r.cmdTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := r.cmd(ctx, "merge-base", "--is-ancestor", a, b)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	err := c.Run()
	if err == nil {
		return true, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return false, fmt.Errorf("git merge-base --is-ancestor timed out after %s: %w", timeout, ctx.Err())
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor: %w: %s", err, stderr.String())
}

// Tree returns path -> blob id for every blob in the tree of commit.
func (r *GitRepo) Tree(commit string) (map[string]string, error) {
	out, err := r.runWithTimeout(r.treeTimeout(), "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	tree := make(map[string]string, 200000)
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// "<mode> <type> <oid>\t<path>"
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			return nil, fmt.Errorf("unexpected ls-tree record %q", rec)
		}
		meta := strings.Fields(string(rec[:tab]))
		if len(meta) != 3 {
			return nil, fmt.Errorf("unexpected ls-tree record %q", rec)
		}
		if meta[1] == "blob" {
			tree[string(rec[tab+1:])] = meta[2]
		}
	}
	return tree, nil
}

// removingCommits lists the first-parent commits in (from, to] whose diff
// against their first parent deletes or renames away path, oldest first.
func (r *GitRepo) removingCommits(from, to, path string) ([]string, error) {
	key := path + "\x00" + from + ".." + to
	r.mu.Lock()
	if v, ok := r.removals[key]; ok {
		r.mu.Unlock()
		return v, nil
	}
	r.mu.Unlock()
	out, err := r.run("log", "--first-parent", "--diff-merges=first-parent", "--no-patch", "--reverse", "--diff-filter=D",
		"--format=%H", from+".."+to, "--", path)
	if err != nil {
		return nil, err
	}
	commits := strings.Fields(string(out))
	r.mu.Lock()
	if r.removals == nil {
		r.removals = map[string][]string{}
	}
	r.removals[key] = commits
	r.mu.Unlock()
	return commits, nil
}

// commitDiff returns what commit did to each path relative to its first
// parent, with rename detection (similarity >= 50%).
func (r *GitRepo) commitDiff(commit string) (map[string]historyOp, error) {
	r.mu.Lock()
	if v, ok := r.diffs[commit]; ok {
		r.mu.Unlock()
		return v, nil
	}
	r.mu.Unlock()
	out, err := r.run("diff-tree", "-r", "-z", "--no-commit-id", "--name-status", "-M50%", commit+"^1", commit)
	if err != nil {
		return nil, err
	}
	ops := map[string]historyOp{}
	fields := bytes.Split(out, []byte{0})
	for i := 0; i < len(fields); i++ {
		st := string(fields[i])
		if st == "" {
			continue
		}
		switch {
		case strings.HasPrefix(st, "R") && i+2 < len(fields):
			score, _ := strconv.Atoi(st[1:])
			ops[string(fields[i+1])] = historyOp{status: "R", target: string(fields[i+2]), score: score}
			i += 2
		case strings.HasPrefix(st, "C") && i+2 < len(fields):
			i += 2 // copies are not used
		case i+1 < len(fields):
			ops[string(fields[i+1])] = historyOp{status: st[:1]}
			i++
		}
	}
	r.mu.Lock()
	if r.diffs == nil {
		r.diffs = map[string]map[string]historyOp{}
	}
	r.diffs[commit] = ops
	r.mu.Unlock()
	return ops, nil
}

// Trace is the fate of an old path across the window, from real per-commit
// history.
type Trace struct {
	Kind     string   // renamed | removed | unknown
	Target   string   // final path for renamed
	MinScore int      // lowest rename similarity along the hops
	Hops     []string // commits involved
	Reason   string   // for unknown
	// For removals: what else the removing commit did. A commit that deletes
	// tests while adding others (or renaming with edits) may be a
	// consolidation or a heavy rewrite rather than a removal.
	CommitAdded         []string
	CommitEditedRenames int
}

// TracePath follows path from oldSHA to newSHA hop by hop through the commits
// that removed or renamed it.
func (r *GitRepo) TracePath(oldSHA, newSHA, path string) Trace {
	cur, from := path, oldSHA
	t := Trace{MinScore: 100}
	for hop := 0; hop < 20; hop++ {
		commits, err := r.removingCommits(from, newSHA, cur)
		if err != nil {
			return Trace{Kind: "unknown", Reason: err.Error()}
		}
		if len(commits) == 0 {
			if hop == 0 {
				return Trace{Kind: "unknown", Reason: "no commit in the window removes " + path}
			}
			t.Kind, t.Target = "renamed", cur
			return t
		}
		if len(commits) > 1 {
			return Trace{Kind: "unknown", Reason: cur + " is removed by several commits (re-added in between)"}
		}
		c := commits[0]
		ops, err := r.commitDiff(c)
		if err != nil {
			return Trace{Kind: "unknown", Reason: err.Error()}
		}
		op, ok := ops[cur]
		if !ok {
			return Trace{Kind: "unknown", Reason: "commit " + c + " does not report " + cur}
		}
		t.Hops = append(t.Hops, c)
		switch op.status {
		case "D":
			t.Kind = "removed"
			for p, o := range ops {
				switch {
				case o.status == "A":
					t.CommitAdded = append(t.CommitAdded, p)
				case o.status == "R" && o.score < 100:
					t.CommitEditedRenames++
				}
			}
			sort.Strings(t.CommitAdded)
			return t
		case "R":
			if op.score < t.MinScore {
				t.MinScore = op.score
			}
			cur, from = op.target, c
		default:
			return Trace{Kind: "unknown", Reason: "commit " + c + " reports " + op.status + " for " + cur}
		}
	}
	return Trace{Kind: "unknown", Reason: "too many rename hops for " + path}
}
