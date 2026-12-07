package live

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/joshgriffith1124/strawboss/internal/supervisor"
	"github.com/joshgriffith1124/strawboss/internal/ui"
)

// commitAt makes an empty commit with fixed author/committer dates, so
// for-each-ref's -committerdate ordering is deterministic across runs.
func commitAt(t *testing.T, dir, msg string, when time.Time) {
	t.Helper()
	cmd := exec.Command("git", "commit", "-m", msg, "--allow-empty")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_DATE="+when.Format(time.RFC3339),
		"GIT_COMMITTER_DATE="+when.Format(time.RFC3339))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit %q: %v: %s", msg, err, out)
	}
}

// TestParseReviewBranches: the for-each-ref output → state seam. Pure:
// strings in, struct out — no git, no I/O.
func TestParseReviewBranches(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want reviewBranchState
	}{
		{"empty", "", reviewBranchState{}},
		{"one", "strawboss/a\n", reviewBranchState{count: 1, newest: "strawboss/a"}},
		{"newest first wins", "strawboss/b\nstrawboss/a\n", reviewBranchState{count: 2, newest: "strawboss/b"}},
		{"no trailing newline", "strawboss/a", reviewBranchState{count: 1, newest: "strawboss/a"}},
		{"blank lines skipped", "\nstrawboss/a\n\nstrawboss/b\n\n", reviewBranchState{count: 2, newest: "strawboss/a"}},
		{"padded lines", "  strawboss/a  \n strawboss/b \n", reviewBranchState{count: 2, newest: "strawboss/a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseReviewBranches(tt.in); got != tt.want {
				t.Errorf("parseReviewBranches(%q) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}

// TestGitReviewBranches probes a real temp repo: counts only the
// strawboss/* branches, names the newest by committer date, and reports
// not-a-repo as ok=false.
func TestGitReviewBranches(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init")
	gitIn(t, dir, "config", "user.email", "t@t")
	gitIn(t, dir, "config", "user.name", "t")
	gitIn(t, dir, "commit", "-m", "init", "--allow-empty")

	// No strawboss/* branches yet: a valid empty state, not a failure.
	st, ok := gitReviewBranches(dir)
	if !ok || st.count != 0 || st.newest != "" {
		t.Fatalf("empty repo = %+v ok=%v", st, ok)
	}

	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	commitAt(t, dir, "older work", base.Add(-time.Hour))
	gitIn(t, dir, "branch", "strawboss/old")
	commitAt(t, dir, "newer work", base)
	gitIn(t, dir, "branch", "strawboss/new")
	// A branch outside the strawboss/ prefix does not count.
	gitIn(t, dir, "branch", "feature/x")

	st, ok = gitReviewBranches(dir)
	if !ok || st.count != 2 || st.newest != "strawboss/new" {
		t.Fatalf("two branches = %+v ok=%v, want 2/new", st, ok)
	}

	// Not a repo: ok=false, nothing to show.
	if _, ok := gitReviewBranches(t.TempDir()); ok {
		t.Error("empty dir reported as a repo")
	}
}

// TestPollReviewBranches: the poller emits once at start and again when
// the state changes, and keeps quiet in a non-repo.
func TestPollReviewBranches(t *testing.T) {
	old := branchPollEvery
	branchPollEvery = 20 * time.Millisecond
	t.Cleanup(func() { branchPollEvery = old })

	dir := t.TempDir()
	gitIn(t, dir, "init")
	gitIn(t, dir, "config", "user.email", "t@t")
	gitIn(t, dir, "config", "user.name", "t")
	gitIn(t, dir, "commit", "-m", "init", "--allow-empty")

	o := New(&supervisor.Driver{Dir: dir}, nil, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.pollReviewBranches(ctx)

	// Once at start: even zero branches is a state worth emitting.
	msgs := drainUntil(t, o.Feed(), 5*time.Second, func(m tea.Msg) bool {
		_, ok := m.(ui.ReviewBranchesMsg)
		return ok
	})
	if first := msgs[len(msgs)-1].(ui.ReviewBranchesMsg); first.Count != 0 || first.Newest != "" {
		t.Fatalf("first probe = %+v, want zero state", first)
	}

	// A new branch is the next distinct state → one new msg.
	gitIn(t, dir, "branch", "strawboss/w1")
	msgs = drainUntil(t, o.Feed(), 5*time.Second, func(m tea.Msg) bool {
		r, ok := m.(ui.ReviewBranchesMsg)
		return ok && r.Count == 1
	})
	if last := msgs[len(msgs)-1].(ui.ReviewBranchesMsg); last.Newest != "strawboss/w1" {
		t.Fatalf("after branch = %+v, want strawboss/w1", last)
	}
	cancel()

	// Not a repo: nothing is ever emitted. Bounded select, not drainUntil
	// (which fatals) — silence is the expected outcome.
	o = New(&supervisor.Driver{Dir: t.TempDir()}, nil, t.TempDir())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go o.pollReviewBranches(ctx2)
	select {
	case m := <-o.Feed():
		if _, ok := m.(ui.ReviewBranchesMsg); ok {
			t.Fatalf("non-repo emitted %+v", m)
		}
	case <-time.After(200 * time.Millisecond):
	}
}
