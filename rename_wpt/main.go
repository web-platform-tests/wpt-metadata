package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/web-platform-tests/wpt-metadata/rename_wpt/roll"
)

// This main() rolls go_test/MANIFEST.json and go_test/WPT_SHA.json to the
// latest WPT revision and renames/deletes metadata for WPT tests that were
// renamed or removed, using a multi-signal, verify-before-write design (see
// package roll). It runs daily from .github/workflows/update_wpt_manifest.yml.
//
// Environment:
//
//	WPT_MANIFEST_URL   manifest endpoint (default https://wpt.fyi/api/manifest?sha=latest)
//	GITHUB_API_URL     GitHub REST API base (default https://api.github.com)
//	GITHUB_TOKEN       optional token for the compare API (avoids rate limits)
//	GITHUB_OUTPUT      GitHub Actions step outputs (hold, labels, pr_body, ...)
//	RUNNER_TEMP        where the PR body and JSON report are written
//	RENAME_WPT_NEW_MANIFEST / RENAME_WPT_NEW_SHA / RENAME_WPT_COMPARE_JSON
//	                   optional offline inputs (replay/testing)
func main() {
	log.SetFlags(0)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	cfg := roll.Config{
		Root:         ".",
		Policy:       roll.DefaultPolicy(),
		MinTestFiles: 10000,
		Log:          os.Stdout,
	}
	if p := os.Getenv("RENAME_WPT_NEW_MANIFEST"); p != "" {
		cfg.Manifests = roll.FileManifestSource{Path: p, SHA: os.Getenv("RENAME_WPT_NEW_SHA")}
	} else {
		cfg.Manifests = roll.HTTPManifestSource{URL: os.Getenv("WPT_MANIFEST_URL")}
	}
	if p := os.Getenv("RENAME_WPT_COMPARE_JSON"); p != "" {
		cfg.Compare = roll.FileCompareSource{Path: p}
	} else {
		cfg.Compare = roll.GitHubCompareSource{BaseURL: os.Getenv("GITHUB_API_URL"), Token: os.Getenv("GITHUB_TOKEN")}
	}

	// Optional local clone of web-platform-tests/wpt (blobless is enough):
	// strict ancestry, blob-for-blob manifest verification and per-commit
	// rename history. WPT_REPO_DIR is also honored for offline replays.
	for _, k := range []string{"RENAME_WPT_GIT_DIR", "WPT_REPO_DIR"} {
		if d := os.Getenv(k); d != "" {
			cfg.Git = &roll.GitRepo{Dir: d}
			break
		}
	}

	res, err := roll.Run(ctx, cfg)
	if err != nil {
		log.Fatalf("ERROR: aborting the roll without modifying the repository: %v", err)
	}
	fmt.Println(roll.Summary(res))

	var bodyFile, reportFile string
	if tmp := os.Getenv("RUNNER_TEMP"); tmp != "" {
		bodyFile = filepath.Join(tmp, "rename_wpt_pr_body.md")
		reportFile = filepath.Join(tmp, "rename_wpt_report.json")
	}
	if p := os.Getenv("RENAME_WPT_PR_BODY"); p != "" {
		bodyFile = p
	}
	if p := os.Getenv("RENAME_WPT_REPORT"); p != "" {
		reportFile = p
	}
	if err := roll.WriteOutputs(res, os.Getenv("GITHUB_OUTPUT"), os.Getenv("WPT_HARNESS_OUTCOME_FILE"), bodyFile, reportFile); err != nil {
		log.Fatalf("ERROR: writing outputs: %v", err)
	}
	if res.Plan != nil {
		for _, op := range res.Plan.Ops {
			to := ""
			if op.Dest != nil {
				to = " -> " + op.Dest.TestURL()
			}
			fmt.Printf("%s [%s] %s%s (%s)\n", op.Kind, op.Tier, op.Source, to, op.Reason)
		}
		for _, u := range res.Plan.Unresolved {
			fmt.Printf("UNRESOLVED %s: %s\n", u.TestURL, u.Reason)
		}
	}
}
