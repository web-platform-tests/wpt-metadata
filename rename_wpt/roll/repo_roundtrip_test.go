// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"os"
	"sort"
	"testing"
)

// TestRepoMetadataRoundTrip reports how many of the repository's META.yml
// files can be rewritten with a proven-lossless round trip. It is opt-in
// (ROLL_REPO_ROUNDTRIP=1) so that unrelated metadata PRs never fail on it.
func TestRepoMetadataRoundTrip(t *testing.T) {
	if os.Getenv("ROLL_REPO_ROUNDTRIP") == "" {
		t.Skip("set ROLL_REPO_ROUNDTRIP=1 to run")
	}
	repo, err := LoadMetaRepo("../..")
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string][]string{}
	ok := 0
	for _, f := range repo.All {
		if f.IsRewritable() {
			ok++
			continue
		}
		reasons[f.Reason] = append(reasons[f.Reason], f.RelPath())
	}
	t.Logf("files=%d rewritable=%d parseErrors=%d dupes=%d", len(repo.All), ok, len(repo.ParseErrors), len(repo.Dupes))
	var keys []string
	for k := range reasons {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("%d x %s: e.g. %v", len(reasons[k]), k, reasons[k][:min(3, len(reasons[k]))])
	}
	for rel, e := range repo.ParseErrors {
		t.Logf("parse error %s: %s", rel, e)
	}
}
