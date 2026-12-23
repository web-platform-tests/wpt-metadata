// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/web-platform-tests/wpt.fyi/shared"
	"go.yaml.in/yaml/v4"
)

// fileEdit is the computed new content of one metadata file.
type fileEdit struct {
	dir     string
	rel     string // repo-relative path of the file
	orig    []byte // nil if the file did not exist
	content []byte // nil if the file must be deleted
}

// expectedMultiset simulates the plan on tuple keys: removals first, then
// additions in plan order, skipping additions already present.
func expectedMultiset(initial map[string]int, plan *Plan) (map[string]int, map[string]bool) {
	out := make(map[string]int, len(initial))
	for k, v := range initial {
		out[k] = v
	}
	for _, op := range plan.Ops {
		k := op.Source.Key()
		out[k]--
		if out[k] == 0 {
			delete(out, k)
		}
	}
	added := map[string]bool{}
	for _, op := range plan.Ops {
		if op.Kind != OpMove {
			continue
		}
		k := op.Dest.Key()
		if out[k] > 0 {
			continue // already present at the destination: dedupe
		}
		out[k]++
		added[k] = true
	}
	return out, added
}

func linkSemKey(n *yaml.Node) (string, error) {
	var l shared.MetadataLink
	if err := n.Decode(&l); err != nil {
		return "", err
	}
	return Tuple{URL: l.URL, Product: l.Product.String(), Label: l.Label}.LinkKey(), nil
}

func resultSemKey(n *yaml.Node) (string, error) {
	var r shared.MetadataTestResult
	if err := n.Decode(&r); err != nil {
		return "", err
	}
	t := Tuple{Test: r.TestPath}
	if r.SubtestName != nil {
		s := *r.SubtestName
		t.Subtest = &s
	}
	if r.Status != nil {
		s := r.Status.String()
		t.Status = &s
	}
	return t.ResultKey(), nil
}

// sourceNodes returns the original link and result nodes of an entry.
func sourceNodes(f *MetaFile, linkIdx, resultIdx int) (*yaml.Node, *yaml.Node, error) {
	if f == nil || f.linksSeq == nil || linkIdx >= len(f.linksSeq.Content) || linkIdx >= len(f.resultSeqs) ||
		resultIdx >= len(f.resultSeqs[linkIdx].Content) {
		return nil, nil, errors.New("source entry not found in syntax tree")
	}
	return f.linksSeq.Content[linkIdx], f.resultSeqs[linkIdx].Content[resultIdx], nil
}

func setTestName(result *yaml.Node, name string) error {
	v, _ := mappingValue(result, "test")
	if v == nil || v.Kind != yaml.ScalarNode {
		return errors.New("result has no scalar test key")
	}
	v.Value = name
	v.Tag = "!!str"
	v.Style = 0
	return nil
}

func newDoc() *yaml.Node {
	return &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{
		Kind: yaml.MappingNode, Tag: "!!map",
		Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "links"},
			{Kind: yaml.SequenceNode, Tag: "!!seq"},
		},
	}}}
}

// computeEdits builds the new content of every touched file and verifies each
// one against the simulated tuple multiset.
func computeEdits(repo *MetaRepo, plan *Plan) ([]fileEdit, error) {
	byRel := map[string]*MetaFile{}
	for _, f := range repo.All {
		byRel[f.RelPath()] = f
	}
	removals := map[string]map[[2]int]bool{} // dir -> (link, result)
	additions := map[string][]Op{}           // dest dir -> ops
	touched := map[string]bool{}
	for _, op := range plan.Ops {
		src := byRel[op.srcFile]
		if src == nil || src.Dir != op.Source.Dir {
			return nil, fmt.Errorf("internal: source file %s not found", op.srcFile)
		}
		if repo.Files[src.Dir] != src {
			return nil, fmt.Errorf("internal: source file %s is not the directory's metadata file", op.srcFile)
		}
		if removals[src.Dir] == nil {
			removals[src.Dir] = map[[2]int]bool{}
		}
		key := [2]int{op.linkIdx, op.resultIdx}
		if removals[src.Dir][key] {
			return nil, fmt.Errorf("internal: duplicate removal of %s", op.Source)
		}
		removals[src.Dir][key] = true
		touched[src.Dir] = true
		if op.Kind == OpMove {
			additions[op.Dest.Dir] = append(additions[op.Dest.Dir], op)
			touched[op.Dest.Dir] = true
		}
	}
	dirs := make([]string, 0, len(touched))
	for d := range touched {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	initial := repo.AllTupleKeys()
	expected, _ := expectedMultiset(initial, plan)

	var edits []fileEdit
	for _, dir := range dirs {
		f := repo.Files[dir]
		if repo.Dupes[dir] || (f != nil && !f.IsRewritable()) {
			return nil, fmt.Errorf("refusing to rewrite metadata in %q", dir)
		}
		var doc *yaml.Node
		edit := fileEdit{dir: dir}
		if f != nil {
			doc = cloneNode(f.doc)
			edit.rel = f.RelPath()
			edit.orig = f.Raw
		} else {
			doc = newDoc()
			edit.rel = joinDir(dir, shared.MetadataFileName)
		}
		links := doc.Content[0].Content[1]

		// 1. Removals.
		if rm := removals[dir]; len(rm) > 0 {
			var kept []*yaml.Node
			for li, ln := range links.Content {
				res, _ := mappingValue(ln, "results")
				if res == nil {
					return nil, fmt.Errorf("%s: link %d has no results", edit.rel, li)
				}
				var keptRes []*yaml.Node
				for ri, rn := range res.Content {
					if !rm[[2]int{li, ri}] {
						keptRes = append(keptRes, rn)
					}
				}
				res.Content = keptRes
				if len(keptRes) > 0 {
					kept = append(kept, ln)
				}
			}
			links.Content = kept
		}

		// 2. Additions.
		adds := additions[dir]
		sort.SliceStable(adds, func(i, j int) bool { return adds[i].Dest.Key() < adds[j].Dest.Key() })
		linkKeys := make([]string, len(links.Content))
		for i, ln := range links.Content {
			k, err := linkSemKey(ln)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", edit.rel, err)
			}
			linkKeys[i] = k
		}
		for _, op := range adds {
			src := byRel[op.srcFile]
			srcLink, srcResult, err := sourceNodes(src, op.linkIdx, op.resultIdx)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", op.srcFile, err)
			}
			newResult := cloneNode(srcResult)
			if err := setTestName(newResult, op.Dest.Test); err != nil {
				return nil, fmt.Errorf("%s: %w", op.srcFile, err)
			}
			want := op.Dest.LinkKey()
			idx := -1
			for i, k := range linkKeys {
				if k == want {
					idx = i
					break
				}
			}
			if idx >= 0 {
				res, _ := mappingValue(links.Content[idx], "results")
				dup := false
				rk := op.Dest.ResultKey()
				for _, rn := range res.Content {
					k, err := resultSemKey(rn)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", edit.rel, err)
					}
					if k == rk {
						dup = true
						break
					}
				}
				if !dup {
					res.Content = append(res.Content, newResult)
				}
				continue
			}
			nl := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			for k := 0; k+1 < len(srcLink.Content); k += 2 {
				if srcLink.Content[k].Value == "results" {
					continue
				}
				nl.Content = append(nl.Content, cloneNode(srcLink.Content[k]), cloneNode(srcLink.Content[k+1]))
			}
			nl.Content = append(nl.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "results"},
				&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{newResult}})
			k, err := linkSemKey(nl)
			if err != nil {
				return nil, err
			}
			if k != want {
				return nil, fmt.Errorf("internal: new link key %s != %s", k, want)
			}
			links.Content = append(links.Content, nl)
			linkKeys = append(linkKeys, k)
		}

		// 3. Encode and verify this file against the simulation.
		var gotKeys []string
		if len(links.Content) > 0 {
			out, err := encodeDoc(doc)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", edit.rel, err)
			}
			mf, err := ParseMetaFile(dir, filepath.Base(edit.rel), out)
			if err != nil {
				return nil, fmt.Errorf("%s: re-parse failed: %w", edit.rel, err)
			}
			if !mf.IsRewritable() {
				return nil, fmt.Errorf("%s: rewritten file fails the lossless check: %s", edit.rel, mf.Reason)
			}
			gotKeys = entryKeys(mf.Entries)
			edit.content = out
		}
		var wantKeys []string
		for k, n := range expected {
			var t Tuple
			if err := unmarshalTupleKey(k, &t); err != nil {
				return nil, err
			}
			if t.Dir != dir {
				continue
			}
			for i := 0; i < n; i++ {
				wantKeys = append(wantKeys, k)
			}
		}
		sort.Strings(wantKeys)
		if !equalStrings(gotKeys, wantKeys) {
			return nil, fmt.Errorf("%s: rewritten content does not match the plan (got %d tuples, want %d)", edit.rel, len(gotKeys), len(wantKeys))
		}
		edits = append(edits, edit)
	}
	return edits, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// writeEdits writes all edits; on error it restores every file.
func writeEdits(root string, edits []fileEdit) (err error) {
	var done []fileEdit
	defer func() {
		if err != nil {
			restoreEdits(root, done)
		}
	}()
	for _, e := range edits {
		p := filepath.Join(root, filepath.FromSlash(e.rel))
		done = append(done, e)
		if e.content == nil {
			if e.orig != nil {
				if err = os.Remove(p); err != nil {
					return err
				}
			}
			continue
		}
		if err = os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		tmp := p + ".rename_wpt.tmp"
		if err = os.WriteFile(tmp, e.content, 0o644); err != nil {
			return err
		}
		if err = os.Rename(tmp, p); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

func restoreEdits(root string, edits []fileEdit) {
	for i := len(edits) - 1; i >= 0; i-- {
		e := edits[i]
		p := filepath.Join(root, filepath.FromSlash(e.rel))
		if e.orig == nil {
			os.Remove(p)
			// Remove directories we may have created (only if empty).
			for d := filepath.Dir(p); d != root && len(d) > len(root); d = filepath.Dir(d) {
				if os.Remove(d) != nil {
					break
				}
			}
			continue
		}
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, e.orig, 0o644)
	}
}
