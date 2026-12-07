package ui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// failedModel builds a model whose worker w1 failed at `ended`.
func failedModel(t *testing.T, ended time.Time) Model {
	t.Helper()
	m := New(make(chan tea.Msg))
	return apply(t, m,
		tea.WindowSizeMsg{Width: 100, Height: 40},
		WorkerUpsertMsg{ID: "w1", Model: "qwen-coder", Task: "t", Status: "running", Started: time.Now()},
		WorkerUpsertMsg{ID: "w1", Status: "failed", Ended: ended, Summary: "boom"},
	)
}

// TestNeedsYouLinesEmpty: nothing pending → nil (no header, no rows).
func TestNeedsYouLinesEmpty(t *testing.T) {
	m := New(make(chan tea.Msg))
	if lines := m.needsYouLines(30); lines != nil {
		t.Errorf("needsYouLines = %q, want nil", lines)
	}
	// A running worker is not a failure.
	m = failedModel(t, time.Time{})
	m = apply(t, m, WorkerUpsertMsg{ID: "w1", Status: "running"})
	if lines := m.needsYouLines(30); lines != nil {
		t.Errorf("running worker: needsYouLines = %q, want nil", lines)
	}
}

// TestNeedsYouLinesFailures: a recent unacknowledged failure yields the
// header plus the failure row, each exactly inner cells.
func TestNeedsYouLinesFailures(t *testing.T) {
	m := failedModel(t, time.Now().Add(-time.Minute))
	lines := m.needsYouLines(40)
	if len(lines) != 2 {
		t.Fatalf("lines = %q, want header + 1 item", lines)
	}
	if !strings.Contains(lines[0], "NEEDS YOU") {
		t.Errorf("header = %q", lines[0])
	}
	if !strings.Contains(lines[1], "1 failed") || !strings.Contains(lines[1], "r retry") {
		t.Errorf("item = %q, want '1 failed' + 'r retry'", lines[1])
	}
	for _, ln := range lines {
		if got := lipgloss.Width(ln); got != 40 {
			t.Errorf("width = %d, want 40: %q", got, ln)
		}
	}
}

// TestNeedsYouLinesFailSeenWindow: failures count only when they ended
// after the last failSeen mark and within the 30-minute window.
func TestNeedsYouLinesFailSeenWindow(t *testing.T) {
	now := time.Now()

	// Older than the window: no longer demanding attention.
	m := failedModel(t, now.Add(-40*time.Minute))
	if lines := m.needsYouLines(40); lines != nil {
		t.Errorf("stale failure: needsYouLines = %q, want nil", lines)
	}

	// Ended before the operator last looked: acknowledged.
	m = failedModel(t, now.Add(-10*time.Minute))
	m.failSeen = now.Add(-5 * time.Minute)
	if lines := m.needsYouLines(40); lines != nil {
		t.Errorf("seen failure: needsYouLines = %q, want nil", lines)
	}

	// Ended after the mark, inside the window: counted.
	m.failSeen = now.Add(-20 * time.Minute)
	if lines := m.needsYouLines(40); len(lines) != 2 {
		t.Errorf("unseen failure: lines = %q, want header + 1 item", lines)
	}
}

// TestNeedsYouLinesReview: the review row shows the branch count.
func TestNeedsYouLinesReview(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 40},
		ReviewBranchesMsg{Count: 3, Newest: "strawboss/x"})
	lines := m.needsYouLines(40)
	if len(lines) != 2 {
		t.Fatalf("lines = %q, want header + 1 item", lines)
	}
	if !strings.Contains(lines[1], "3 branch(es) to review") || !strings.Contains(lines[1], "b") {
		t.Errorf("item = %q, want '3 branch(es) to review' + 'b'", lines[1])
	}
	for _, ln := range lines {
		if got := lipgloss.Width(ln); got != 40 {
			t.Errorf("width = %d, want 40: %q", got, ln)
		}
	}
	// Zero branches: nothing.
	m.reviewBranches = 0
	if lines := m.needsYouLines(40); lines != nil {
		t.Errorf("zero branches: needsYouLines = %q, want nil", lines)
	}
}

// TestNeedsYouLinesWarnings: down models and a hot plan window warn.
func TestNeedsYouLinesWarnings(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 40},
		ModelStatMsg{Name: "glm-dsh", Note: "endpoint unreachable"},
		ModelStatMsg{Name: "qwen-coder", Note: "sglang · GX10"},
		ModelStatMsg{Name: "ds-miss", Note: "model not loaded"},
	)
	lines := m.needsYouLines(60)
	if len(lines) != 3 {
		t.Fatalf("lines = %q, want header + 2 down models", lines)
	}
	// Models are kept sorted by name: ds-miss before glm-dsh.
	if !strings.Contains(lines[1], "ds-miss down") || !strings.Contains(lines[2], "glm-dsh down") {
		t.Errorf("lines = %q, want down rows", lines)
	}
	for _, ln := range lines {
		if got := lipgloss.Width(ln); got != 60 {
			t.Errorf("width = %d, want 60: %q", got, ln)
		}
	}

	// A plan window over 90% warns; at or below it does not.
	m = apply(t, m, SupRateLimitMsg{FiveHour: 0.93, SevenDay: 0.5})
	lines = m.needsYouLines(60)
	if len(lines) != 4 || !strings.Contains(lines[3], "plan window 93%") {
		t.Fatalf("hot window: lines = %q, want plan window 93%%", lines)
	}
	m = apply(t, m, SupRateLimitMsg{FiveHour: 0.5, SevenDay: 0.9})
	lines = m.needsYouLines(60)
	if len(lines) != 3 {
		t.Errorf("7d exactly 0.9 should not warn: lines = %q", lines)
	}
	m = apply(t, m, SupRateLimitMsg{FiveHour: 0.2, SevenDay: 0.95})
	lines = m.needsYouLines(60)
	if len(lines) != 4 || !strings.Contains(lines[3], "plan window 95%") {
		t.Errorf("7d window: lines = %q, want plan window 95%%", lines)
	}
}

// TestNeedsYouLinesCap: at most 4 item lines under the header.
func TestNeedsYouLinesCap(t *testing.T) {
	m := failedModel(t, time.Now())
	m = apply(t, m,
		ReviewBranchesMsg{Count: 1, Newest: "strawboss/a"},
		ModelStatMsg{Name: "m1", Note: "endpoint unreachable"},
		ModelStatMsg{Name: "m2", Note: "model not loaded"},
		SupRateLimitMsg{FiveHour: 0.95},
	)
	lines := m.needsYouLines(60)
	if len(lines) != 1+maxNeedsItems {
		t.Fatalf("lines = %d, want %d (header + cap): %q", len(lines), 1+maxNeedsItems, lines)
	}
	for _, ln := range lines {
		if got := lipgloss.Width(ln); got != 60 {
			t.Errorf("width = %d, want 60: %q", got, ln)
		}
	}
}

// TestFailSeenSetByLooking: the Tasks tab, the bottom panel's Tasks view,
// and a retry each mark failures seen.
func TestFailSeenSetByLooking(t *testing.T) {
	// Tasks tab via the tab key (Agents screen).
	m := New(make(chan tea.Msg))
	m = apply(t, m, tea.WindowSizeMsg{Width: 132, Height: 40})
	if !m.failSeen.IsZero() {
		t.Fatal("failSeen set before any switch")
	}
	before := time.Now()
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabDashboard {
		t.Fatalf("tab = %d, want dashboard", m.tab)
	}
	if !m.failSeen.After(before) {
		t.Errorf("failSeen = %v, want after %v", m.failSeen, before)
	}

	// Bottom panel cycled onto its Tasks view.
	m = New(make(chan tea.Msg))
	m = apply(t, m, tea.WindowSizeMsg{Width: 132, Height: 40})
	m.focus = focusWork
	m.bottomTab = bottomMetrics
	before = time.Now()
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	if m.bottomTab != bottomTasks {
		t.Fatalf("bottomTab = %d, want tasks", m.bottomTab)
	}
	if !m.failSeen.After(before) {
		t.Errorf("failSeen = %v, want after %v", m.failSeen, before)
	}
	// Cycling on past Tasks does not re-mark; cycling back does.
	m.bottomTab = bottomLogs
	m.failSeen = time.Time{}
	before = time.Now()
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	if m.bottomTab != bottomMetrics || !m.failSeen.IsZero() {
		t.Errorf("bottomTab = %d failSeen = %v, want metrics/zero", m.bottomTab, m.failSeen)
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	if m.bottomTab != bottomTasks || m.failSeen.Before(before) {
		t.Errorf("bottomTab = %d failSeen = %v, want tasks/marked", m.bottomTab, m.failSeen)
	}

	// A retry marks failures seen (covers both r and R, which both emit
	// RetryWorkerMsg).
	m = failedModel(t, time.Now())
	before = time.Now()
	m = apply(t, m, RetryWorkerMsg{ID: "w1"})
	if !m.failSeen.After(before) {
		t.Errorf("failSeen = %v, want after %v", m.failSeen, before)
	}
}
