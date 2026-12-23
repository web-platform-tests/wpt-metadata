// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/web-platform-tests/wpt.fyi/shared"
	"go.yaml.in/yaml/v4"
)

// Tuple is the semantic unit of wpt-metadata: one result filter of one link
// in one META.yml file.
type Tuple struct {
	Dir     string  `json:"dir"` // repo-relative META.yml directory ("" = root)
	Test    string  `json:"test"`
	Product string  `json:"product,omitempty"`
	URL     string  `json:"url,omitempty"`
	Label   string  `json:"label,omitempty"`
	Subtest *string `json:"subtest,omitempty"`
	Status  *string `json:"status,omitempty"`
}

// Key returns a canonical, unambiguous identity for the tuple.
func (t Tuple) Key() string {
	b, _ := json.Marshal([]interface{}{t.Dir, t.Test, t.Product, t.URL, t.Label, t.Subtest, t.Status})
	return string(b)
}

func unmarshalTupleKey(k string, t *Tuple) error {
	var parts []*string
	if err := json.Unmarshal([]byte(k), &parts); err != nil || len(parts) != 7 {
		return fmt.Errorf("internal: bad tuple key %q", k)
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	*t = Tuple{Dir: str(parts[0]), Test: str(parts[1]), Product: str(parts[2]), URL: str(parts[3]), Label: str(parts[4]), Subtest: parts[5], Status: parts[6]}
	return nil
}

// LinkKey identifies the link (within a file) a tuple belongs to.
func (t Tuple) LinkKey() string {
	b, _ := json.Marshal([]string{t.URL, t.Product, t.Label})
	return string(b)
}

// ResultKey identifies the result within a link.
func (t Tuple) ResultKey() string {
	b, _ := json.Marshal([]interface{}{t.Test, t.Subtest, t.Status})
	return string(b)
}

// TestURL returns the full WPT test URL (no leading slash) of the tuple.
func (t Tuple) TestURL() string { return joinDir(t.Dir, t.Test) }

// IsInterop reports whether the tuple carries an Interop focus-area label.
func (t Tuple) IsInterop() bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(t.Label)), "interop")
}

func (t Tuple) String() string {
	s := t.TestURL()
	if t.Product != "" {
		s += " product=" + t.Product
	}
	if t.URL != "" {
		s += " url=" + t.URL
	}
	if t.Label != "" {
		s += " label=" + t.Label
	}
	if t.Subtest != nil {
		s += fmt.Sprintf(" subtest=%q", *t.Subtest)
	}
	if t.Status != nil {
		s += " status=" + *t.Status
	}
	return s
}

func joinDir(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// Entry is one occurrence of a tuple inside a parsed META.yml file.
type Entry struct {
	Tuple
	LinkIdx   int
	ResultIdx int
}

// MetaFile is a parsed META.yml: a semantic view (shared.Metadata) plus a
// syntactic view (yaml.Node) whose link/result sequence items correspond 1:1.
type MetaFile struct {
	Dir     string // repo-relative directory ("" = root), forward slashes
	Name    string // file name (normally META.yml)
	Raw     []byte
	Meta    shared.Metadata
	Entries []Entry

	doc        *yaml.Node
	linksSeq   *yaml.Node
	resultSeqs []*yaml.Node

	// rewritable is true when the file can be edited and re-emitted with a
	// proven-lossless round trip. It is computed lazily (IsRewritable).
	checked    bool
	rewritable bool
	Reason     string
}

// IsRewritable reports (computing once, lazily) whether the file can be
// edited and re-emitted with a proven-lossless round trip.
func (f *MetaFile) IsRewritable() bool {
	if f.checked {
		return f.rewritable
	}
	f.checked = true
	if err := f.bindNodes(); err != nil {
		f.Reason = err.Error()
		return false
	}
	if err := f.checkLosslessRoundTrip(); err != nil {
		f.Reason = err.Error()
		return false
	}
	f.rewritable = true
	return true
}

func (f *MetaFile) markNotRewritable(reason string) {
	f.checked, f.rewritable, f.Reason = true, false, reason
}

// RelPath returns the repo-relative path of the file.
func (f *MetaFile) RelPath() string { return joinDir(f.Dir, f.Name) }

func tuplesOf(dir string, md shared.Metadata) []Entry {
	var out []Entry
	for li, link := range md.Links {
		product := link.Product.String()
		for ri, r := range link.Results {
			t := Tuple{Dir: dir, Test: r.TestPath, Product: product, URL: link.URL, Label: link.Label}
			if r.SubtestName != nil {
				s := *r.SubtestName
				t.Subtest = &s
			}
			if r.Status != nil {
				s := r.Status.String()
				t.Status = &s
			}
			out = append(out, Entry{Tuple: t, LinkIdx: li, ResultIdx: ri})
		}
	}
	return out
}

// ParseMetaFile parses META.yml bytes. Whether the file can be safely
// rewritten is determined lazily by IsRewritable.
func ParseMetaFile(dir, name string, raw []byte) (*MetaFile, error) {
	f := &MetaFile{Dir: dir, Name: name, Raw: raw}
	if err := yaml.Unmarshal(raw, &f.Meta); err != nil {
		return nil, fmt.Errorf("%s: %w", f.RelPath(), err)
	}
	f.Entries = tuplesOf(dir, f.Meta)
	return f, nil
}

var allowedLinkKeys = map[string]bool{"product": true, "url": true, "label": true, "results": true}
var allowedResultKeys = map[string]bool{"test": true, "subtest": true, "status": true}

func mappingValue(m *yaml.Node, key string) (*yaml.Node, int) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Kind == yaml.ScalarNode && m.Content[i].Value == key {
			return m.Content[i+1], i + 1
		}
	}
	return nil, -1
}

func checkNoAliases(n *yaml.Node) error {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return errors.New("YAML anchors/aliases are not supported for rewriting")
	}
	if n.Kind == yaml.ScalarNode && n.Tag == "!!merge" {
		return errors.New("YAML merge keys are not supported for rewriting")
	}
	for _, c := range n.Content {
		if err := checkNoAliases(c); err != nil {
			return err
		}
	}
	return nil
}

// bindNodes parses the syntactic tree and checks that it corresponds exactly
// to the semantic view.
func (f *MetaFile) bindNodes() error {
	var doc yaml.Node
	if err := yaml.Unmarshal(f.Raw, &doc); err != nil {
		return err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return errors.New("not a single YAML document")
	}
	if err := checkNoAliases(&doc); err != nil {
		return err
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || len(root.Content) != 2 || root.Content[0].Value != "links" {
		return errors.New("top level must be a mapping with exactly one key: links")
	}
	links := root.Content[1]
	if links.Kind != yaml.SequenceNode || len(links.Content) != len(f.Meta.Links) {
		return errors.New("links is not a sequence matching the parsed metadata")
	}
	f.resultSeqs = make([]*yaml.Node, len(links.Content))
	for i, ln := range links.Content {
		if ln.Kind != yaml.MappingNode {
			return fmt.Errorf("link %d is not a mapping", i)
		}
		seen := map[string]bool{}
		for k := 0; k+1 < len(ln.Content); k += 2 {
			key := ln.Content[k]
			if key.Kind != yaml.ScalarNode || !allowedLinkKeys[key.Value] || seen[key.Value] {
				return fmt.Errorf("link %d has unsupported/duplicate key %q", i, key.Value)
			}
			seen[key.Value] = true
		}
		res, _ := mappingValue(ln, "results")
		if res == nil || res.Kind != yaml.SequenceNode || len(res.Content) != len(f.Meta.Links[i].Results) {
			return fmt.Errorf("link %d results do not match the parsed metadata", i)
		}
		for j, rn := range res.Content {
			if rn.Kind != yaml.MappingNode {
				return fmt.Errorf("link %d result %d is not a mapping", i, j)
			}
			seenR := map[string]bool{}
			for k := 0; k+1 < len(rn.Content); k += 2 {
				key := rn.Content[k]
				if key.Kind != yaml.ScalarNode || !allowedResultKeys[key.Value] || seenR[key.Value] {
					return fmt.Errorf("link %d result %d has unsupported/duplicate key %q", i, j, key.Value)
				}
				seenR[key.Value] = true
			}
		}
		// Index-wise semantic correspondence.
		var one shared.MetadataLink
		if err := ln.Decode(&one); err != nil {
			return fmt.Errorf("link %d: %w", i, err)
		}
		a := tuplesOf(f.Dir, shared.Metadata{Links: []shared.MetadataLink{one}})
		b := tuplesOf(f.Dir, shared.Metadata{Links: []shared.MetadataLink{f.Meta.Links[i]}})
		if len(a) != len(b) {
			return fmt.Errorf("link %d: node/struct mismatch", i)
		}
		for k := range a {
			if a[k].Key() != b[k].Key() {
				return fmt.Errorf("link %d: node/struct mismatch", i)
			}
		}
		f.resultSeqs[i] = res
	}
	f.doc = &doc
	f.linksSeq = links
	return nil
}

// normalizeStyles forces double-quoted style for multi-line strings, which
// works around emitter bugs with leading whitespace in block scalars.
func normalizeStyles(n *yaml.Node) {
	if n == nil {
		return
	}
	if n.Kind == yaml.ScalarNode && (n.Tag == "!!str" || n.Tag == "") && strings.ContainsAny(n.Value, "\n\r\t") {
		n.Style = yaml.DoubleQuotedStyle
	}
	for _, c := range n.Content {
		normalizeStyles(c)
	}
}

func encodeDoc(doc *yaml.Node) ([]byte, error) {
	normalizeStyles(doc)
	var buf bytes.Buffer
	d, err := yaml.NewDumper(&buf, yaml.WithCompactSeqIndent(), yaml.WithIndent(2))
	if err != nil {
		return nil, err
	}
	if err := d.Dump(doc); err != nil {
		return nil, err
	}
	if err := d.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func genericDecode(b []byte) (interface{}, error) {
	var v interface{}
	if err := yaml.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}

func entryKeys(es []Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Key()
	}
	sort.Strings(out)
	return out
}

func (f *MetaFile) checkLosslessRoundTrip() error {
	clone := cloneNode(f.doc)
	out, err := encodeDoc(clone)
	if err != nil {
		return fmt.Errorf("re-encode failed: %w", err)
	}
	g1, err := genericDecode(f.Raw)
	if err != nil {
		return err
	}
	g2, err := genericDecode(out)
	if err != nil {
		return fmt.Errorf("re-encoded YAML does not parse: %w", err)
	}
	if !reflect.DeepEqual(g1, g2) {
		return errors.New("YAML round trip is not lossless")
	}
	var md shared.Metadata
	if err := yaml.Unmarshal(out, &md); err != nil {
		return fmt.Errorf("re-encoded metadata does not parse: %w", err)
	}
	if !reflect.DeepEqual(entryKeys(tuplesOf(f.Dir, md)), entryKeys(f.Entries)) {
		return errors.New("metadata round trip is not lossless")
	}
	return nil
}

func cloneNode(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	c := *n
	if len(n.Content) > 0 {
		c.Content = make([]*yaml.Node, len(n.Content))
		for i, ch := range n.Content {
			c.Content[i] = cloneNode(ch)
		}
	}
	return &c
}

// MetaRepo is an immutable snapshot of every META.yml file in the repository.
type MetaRepo struct {
	Root string
	// All lists every parsed metadata file, sorted by RelPath.
	All []*MetaFile
	// Files maps a directory to its metadata file. Directories containing
	// more than one metadata file (e.g. META.yml and meta.yml) are listed in
	// Dupes instead and are never rewritten.
	Files map[string]*MetaFile
	// ParseErrors lists files that could not be parsed at all.
	ParseErrors map[string]string
	Dupes       map[string]bool
}

// LoadMetaRepo walks root (mirroring go_test/test_paths_test.go, which matches
// META.yml case-insensitively) and parses every metadata file.
func LoadMetaRepo(root string) (*MetaRepo, error) {
	r := &MetaRepo{Root: root, Files: map[string]*MetaFile{}, ParseErrors: map[string]string{}, Dupes: map[string]bool{}}
	seenDirs := map[string]int{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.ToLower(info.Name()) != "meta.yml" {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		dir := path.Dir(rel)
		if dir == "." {
			dir = ""
		}
		seenDirs[dir]++
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		mf, perr := ParseMetaFile(dir, info.Name(), raw)
		if perr != nil {
			r.ParseErrors[rel] = perr.Error()
			return nil
		}
		r.All = append(r.All, mf)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(r.All, func(i, j int) bool { return r.All[i].RelPath() < r.All[j].RelPath() })
	for _, mf := range r.All {
		if seenDirs[mf.Dir] > 1 {
			r.Dupes[mf.Dir] = true
			mf.markNotRewritable("directory has more than one metadata file")
			continue
		}
		r.Files[mf.Dir] = mf
	}
	for rel := range r.ParseErrors {
		d := path.Dir(rel)
		if d == "." {
			d = ""
		}
		r.Dupes[d] = true // unparsable file: never write into this directory
		delete(r.Files, d)
	}
	return r, nil
}

// Writable reports whether new results may be written into dir.
func (r *MetaRepo) Writable(dir string) bool {
	if r.Dupes[dir] {
		return false
	}
	if f, ok := r.Files[dir]; ok {
		return f.IsRewritable()
	}
	return true // a new META.yml would be created
}

// AllTupleKeys returns the multiset of all tuple keys (as a count map).
func (r *MetaRepo) AllTupleKeys() map[string]int {
	out := map[string]int{}
	for _, f := range r.All {
		for _, e := range f.Entries {
			out[e.Key()]++
		}
	}
	return out
}
