package live

import (
	"context"
	"strings"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/ui"
)

// branchPollEvery is how often the review-branch poller runs. Branches
// appear when a delegate --worktree worker stops; the poller is cheap git
// against the project repo, like the repo probe.
var branchPollEvery = 30 * time.Second

// reviewBranchState is one poll's parsed state. Comparable on purpose:
// the poller detects change with ==.
type reviewBranchState struct {
	count  int
	newest string
}

// parseReviewBranches turns `git for-each-ref` output into the review
// state: one branch per line, newest first (--sort=-committerdate). Pure:
// no git, no I/O — this is the parsing test seam.
func parseReviewBranches(out string) reviewBranchState {
	var st reviewBranchState
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if st.count == 0 {
			st.newest = name
		}
		st.count++
	}
	return st
}

// gitReviewBranches counts the local strawboss/* branches in dir. ok=false
// when dir is not inside a work tree, git is missing, or git fails — the
// poller then emits nothing and keeps trying.
func gitReviewBranches(dir string) (reviewBranchState, bool) {
	out, err := gitOut(dir, "for-each-ref", "--sort=-committerdate", "--format=%(refname:short)", "refs/heads/strawboss/")
	if err != nil {
		return reviewBranchState{}, false
	}
	return parseReviewBranches(out), true
}

// pollReviewBranches probes the review branches every branchPollEvery and
// emits ReviewBranchesMsg into the feed when the state changes — and once
// at start, so the sidebar's NEEDS YOU section knows the count without
// waiting a full interval. Not a git repo (or git missing) emits nothing
// and keeps polling. All git runs here, never in the UI.
func (o *Orchestrator) pollReviewBranches(ctx context.Context) {
	var last reviewBranchState
	have := false
	tick := time.NewTicker(branchPollEvery)
	defer tick.Stop()
	probe := func() {
		cur, ok := gitReviewBranches(o.repoDir())
		if !ok || (have && cur == last) {
			return
		}
		have, last = true, cur
		o.emit(ctx, ui.ReviewBranchesMsg{Count: cur.count, Newest: cur.newest})
	}
	probe() // once at start
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			probe()
		}
	}
}
