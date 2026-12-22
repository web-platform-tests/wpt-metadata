// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

// CompareFileCap is the maximum number of files the GitHub compare API
// returns for an entire comparison. A response with this many files is
// treated as truncated: listed entries remain valid evidence, but the absence
// of a file proves nothing.
const CompareFileCap = 300

// CompareFile is one entry of the GitHub compare API "files" list.
type CompareFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename,omitempty"`
	Status           string `json:"status"`
	SHA              string `json:"sha,omitempty"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
}

// Comparison is the subset of the GitHub compare API response we rely on.
type Comparison struct {
	Status          string        `json:"status"`
	AheadBy         int           `json:"ahead_by"`
	BehindBy        int           `json:"behind_by"`
	TotalCommits    int           `json:"total_commits"`
	Files           []CompareFile `json:"files"`
	MergeBaseCommit struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	BaseCommit struct {
		SHA string `json:"sha"`
	} `json:"base_commit"`
}

// Truncated reports whether the files list may be incomplete.
func (c *Comparison) Truncated() bool { return len(c.Files) >= CompareFileCap }

// ParseComparison parses a GitHub compare API JSON response.
func ParseComparison(data []byte) (*Comparison, error) {
	var c Comparison
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("compare: %w", err)
	}
	if c.Status == "" {
		return nil, errors.New("compare: response has no status")
	}
	return &c, nil
}

// CheckAncestry verifies that newSHA is strictly ahead of oldSHA (i.e. the
// roll moves forward along WPT history). Backwards or diverged rolls must
// never mutate metadata.
func (c *Comparison) CheckAncestry(oldSHA string) error {
	if c.Status != "ahead" || c.BehindBy != 0 || c.AheadBy <= 0 {
		return fmt.Errorf("WPT roll is not strictly forward: compare status=%q ahead_by=%d behind_by=%d", c.Status, c.AheadBy, c.BehindBy)
	}
	if mb := c.MergeBaseCommit.SHA; mb != "" && !strings.EqualFold(mb, oldSHA) {
		return fmt.Errorf("WPT roll merge base %s != old SHA %s", mb, oldSHA)
	}
	return nil
}

// CompareSource fetches the comparison between two WPT SHAs.
type CompareSource interface {
	Compare(ctx context.Context, oldSHA, newSHA string) (*Comparison, error)
}

// FileCompareSource reads a cached compare API response from disk.
type FileCompareSource struct{ Path string }

// Compare implements CompareSource.
func (s FileCompareSource) Compare(ctx context.Context, oldSHA, newSHA string) (*Comparison, error) {
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return nil, err
	}
	return ParseComparison(data)
}

// GitHubCompareSource queries the GitHub REST API.
type GitHubCompareSource struct {
	BaseURL string // e.g. https://api.github.com
	Token   string
	Repo    string // owner/name, default web-platform-tests/wpt
	Client  *http.Client
	Retries int
}

// Compare implements CompareSource.
func (s GitHubCompareSource) Compare(ctx context.Context, oldSHA, newSHA string) (*Comparison, error) {
	base := strings.TrimRight(s.BaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	repo := s.Repo
	if repo == "" {
		repo = "web-platform-tests/wpt"
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	retries := s.Retries
	if retries <= 0 {
		retries = 3
	}
	url := fmt.Sprintf("%s/repos/%s/compare/%s...%s", base, repo, oldSHA, newSHA)
	var lastErr error
	for attempt := 0; attempt < retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 5 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if s.Token != "" {
			req.Header.Set("Authorization", "Bearer "+s.Token)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("compare API returned HTTP %d", resp.StatusCode)
			if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				continue
			}
			return nil, lastErr
		}
		return ParseComparison(body)
	}
	return nil, lastErr
}

// gIndex indexes compare API evidence by path.
type gIndex struct {
	available bool
	truncated bool
	byPrev    map[string]CompareFile // previous filename (renames) -> entry
	byName    map[string]CompareFile // filename -> entry
	// dirRenames counts renames per (old dir, new dir).
	dirRenames map[[2]string]int
}

func newGIndex(c *Comparison) gIndex {
	g := gIndex{byPrev: map[string]CompareFile{}, byName: map[string]CompareFile{}, dirRenames: map[[2]string]int{}}
	if c == nil {
		return g
	}
	g.available = true
	g.truncated = c.Truncated()
	for _, f := range c.Files {
		g.byName[f.Filename] = f
		if f.Status == "renamed" && f.PreviousFilename != "" {
			g.byPrev[f.PreviousFilename] = f
			g.dirRenames[[2]string{path.Dir(f.PreviousFilename), path.Dir(f.Filename)}]++
		}
	}
	return g
}

// gStatus describes what the compare API says happened to old path p.
type gStatus struct {
	kind   string // renamed | removed | other | absent | unavailable
	target string // rename target
	entry  CompareFile
}

func (g gIndex) statusOf(p string) gStatus {
	if !g.available {
		return gStatus{kind: "unavailable"}
	}
	if f, ok := g.byPrev[p]; ok {
		return gStatus{kind: "renamed", target: f.Filename, entry: f}
	}
	if f, ok := g.byName[p]; ok {
		if f.Status == "removed" {
			return gStatus{kind: "removed", entry: f}
		}
		return gStatus{kind: "other", entry: f}
	}
	return gStatus{kind: "absent"}
}
