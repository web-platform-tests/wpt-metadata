// Copyright 2026 The WPT Dashboard Project. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roll

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// maxBodyBytes keeps the PR body below GitHub's 65536-character limit.
const maxBodyBytes = 60000

func shortSHA(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

func mdEscape(s string) string {
	r := strings.NewReplacer("|", "\\|", "\n", "\\n", "\r", "\\r", "`", "'")
	return r.Replace(s)
}

// PRBody renders a human-auditable Markdown description of the roll.
func PRBody(res *Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This automated pull request updates `go_test/MANIFEST.json` to the latest WPT manifest "+
		"(web-platform-tests/wpt@%s → web-platform-tests/wpt@%s) and updates metadata for WPT tests that were renamed or removed.\n\n",
		shortSHA(res.OldSHA), shortSHA(res.NewSHA))
	fmt.Fprintf(&b, "Compare: https://github.com/web-platform-tests/wpt/compare/%s...%s\n\n", res.OldSHA, res.NewSHA)
	plan := res.Plan
	if plan == nil {
		plan = &Plan{}
	}
	nAuto, nHold := 0, 0
	for _, op := range plan.Ops {
		if op.Tier == TierAuto {
			nAuto++
		} else {
			nHold++
		}
	}
	if res.Hold() {
		b.WriteString("## ⚠️ Held for human review\n\nAuto-merge was **not** enabled for this PR. Please review the changes marked `hold` below, then merge (remove the `do not merge yet` label if present).\n\n")
		for _, r := range res.HoldReasons {
			fmt.Fprintf(&b, "- %s\n", r)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "## Summary\n\n| | |\n|---|---|\n| Compare API | %s |\n| WPT git history | %s |\n| Dangling tests (would fail CI) | %d |\n| Entries changed automatically (auto tier) | %d |\n| Entries changed, needs review (hold tier) | %d |\n| Tests left for a human (CI will fail) | %d |\n\n",
		mdEscape(res.Compare), mdEscape(res.History), plan.Dangling, nAuto, nHold, len(plan.Unresolved))
	if len(res.Notes) > 0 {
		b.WriteString("Notes:\n")
		for _, n := range res.Notes {
			fmt.Fprintf(&b, "- %s\n", mdEscape(n))
		}
		b.WriteString("\n")
	}
	if len(plan.Ops) > 0 {
		b.WriteString("## Metadata changes\n\n| Tier | Action | From | To | Product | Bug URL / Label | Subtest / Status | Evidence |\n|---|---|---|---|---|---|---|---|\n")
		for _, op := range plan.Ops {
			to := "—"
			if op.Dest != nil {
				to = "`" + mdEscape(op.Dest.TestURL()) + "`"
			}
			ref := op.Source.URL
			if op.Source.Label != "" {
				if ref != "" {
					ref += " "
				}
				ref += "label:" + op.Source.Label
			}
			st := ""
			if op.Source.Subtest != nil {
				st = fmt.Sprintf("%q", *op.Source.Subtest)
			}
			if op.Source.Status != nil {
				st += " " + *op.Source.Status
			}
			fmt.Fprintf(&b, "| %s | %s | `%s` | %s | %s | %s | %s | %s; %s |\n", op.Tier, op.Kind, mdEscape(op.Source.TestURL()), to,
				mdEscape(op.Source.Product), mdEscape(ref), mdEscape(st), mdEscape(op.Reason), mdEscape(strings.Join(op.Signals, ", ")))
		}
		b.WriteString("\n")
	}
	if len(plan.Unresolved) > 0 {
		b.WriteString("## Left for a human (CI will fail on these)\n\n| Test | Reason | Hint | Entries |\n|---|---|---|---|\n")
		for _, u := range plan.Unresolved {
			fmt.Fprintf(&b, "| `%s` | %s | %s | %d |\n", mdEscape(u.TestURL), mdEscape(u.Reason), mdEscape(u.Hint), len(u.Tuples))
		}
		b.WriteString("\n")
	}
	if len(plan.Watch) > 0 {
		b.WriteString("## Please check (CI passes, but the metadata may belong elsewhere)\n\n")
		for _, w := range plan.Watch {
			fmt.Fprintf(&b, "- `%s`\n", mdEscape(w))
		}
		b.WriteString("\n")
	}
	b.WriteString("If checks fail in this PR, the failing metadata should be either renamed or deleted according to the WPT repository.\n")
	s := b.String()
	if len(s) > maxBodyBytes {
		s = s[:maxBodyBytes] + "\n\n…(truncated; see the workflow log for the full report)\n"
	}
	return s
}

func heredoc(key, value string) string {
	sum := sha256.Sum256([]byte(value))
	delim := "WPT_ROLL_EOF_" + hex.EncodeToString(sum[:8])
	return fmt.Sprintf("%s<<%s\n%s\n%s\n", key, delim, value, delim)
}

// WriteOutputs writes GitHub Actions step outputs (hold, labels, body, ...)
// and an optional JSON outcome file.
func WriteOutputs(res *Result, githubOutput, outcomeFile, bodyFile, reportFile string) error {
	body := PRBody(res)
	labels := strings.Join(res.Labels, ",")
	hold := "false"
	if res.Hold() {
		hold = "true"
	}
	if githubOutput != "" {
		var b strings.Builder
		fmt.Fprintf(&b, "outcome=%s\n", res.Outcome)
		fmt.Fprintf(&b, "hold=%s\n", hold)
		fmt.Fprintf(&b, "labels=%s\n", labels)
		fmt.Fprintf(&b, "new_sha=%s\n", res.NewSHA)
		b.WriteString(heredoc("hold_reason", strings.Join(res.HoldReasons, "; ")))
		b.WriteString(heredoc("pr_body", body))
		f, err := os.OpenFile(githubOutput, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(b.String()); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	if outcomeFile != "" {
		held := res.Hold()
		data, err := json.MarshalIndent(map[string]interface{}{
			"held": held, "labels": res.Labels, "hold_reason": strings.Join(res.HoldReasons, "; "), "pr_body": body,
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(outcomeFile, data, 0o644); err != nil {
			return err
		}
	}
	if bodyFile != "" {
		if err := os.WriteFile(bodyFile, []byte(body), 0o644); err != nil {
			return err
		}
	}
	if reportFile != "" {
		data, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(reportFile, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Summary returns a one-line summary for logs.
func Summary(res *Result) string {
	if res.Plan == nil {
		return fmt.Sprintf("outcome=%s hold=%v", res.Outcome, res.Hold())
	}
	kinds := map[string]int{}
	for _, op := range res.Plan.Ops {
		kinds[string(op.Kind)+"/"+string(op.Tier)]++
	}
	var ks []string
	for k, v := range kinds {
		ks = append(ks, fmt.Sprintf("%s=%d", k, v))
	}
	sort.Strings(ks)
	return fmt.Sprintf("outcome=%s compare=%s history=%s dangling=%d ops[%s] unresolved=%d hold=%v labels=%v",
		res.Outcome, res.Compare, res.History, res.Plan.Dangling, strings.Join(ks, ","), len(res.Plan.Unresolved), res.Hold(), res.Labels)
}
