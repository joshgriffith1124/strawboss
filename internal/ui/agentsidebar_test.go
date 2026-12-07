package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// rosterTestModel seeds a model directly: the roster is a pure function of
// the model's configured models and its worker rows.
func rosterTestModel(models []modelStat, workers []workerRow) Model {
	m := New(nil)
	m.models = models
	m.workers = workers
	return m
}

func plainANSI(s string) string { return ansiSeq.ReplaceAllString(s, "") }

// TestListedWorkersOnlyLiveRows: the roster lists running and queued
// workers only. Failed workers belong to NEEDS YOU, and done workers sink
// into the Tasks tab and the header's done count.
func TestListedWorkersOnlyLiveRows(t *testing.T) {
	tests := []struct {
		name    string
		workers []workerRow
		want    []string
	}{
		{
			name: "running and queued are listed",
			workers: []workerRow{
				{ID: "w1", Status: "running"},
				{ID: "w2", Status: "queued"},
				{ID: "w3", Status: "failed"},
				{ID: "w4", Status: "done"},
			},
			want: []string{"w2", "w1"}, // display order: queued before running
		},
		{
			name: "failed workers alone get no rows",
			workers: []workerRow{
				{ID: "w1", Status: "failed"},
				{ID: "w2", Status: "failed"},
			},
			want: nil,
		},
		{
			name: "done workers alone get no rows",
			workers: []workerRow{
				{ID: "w1", Status: "done"},
			},
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := rosterTestModel(nil, tc.workers)
			var got []string
			for _, wk := range m.listedWorkers() {
				got = append(got, wk.ID)
			}
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("listed = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAgentRosterModelHeaders: every configured model keeps a capacity
// header (idle capacity stays visible), the header carries a slot meter
// and live rate when they fit, and failed workers never get roster rows.
func TestAgentRosterModelHeaders(t *testing.T) {
	tests := []struct {
		name    string
		inner   int
		budget  int
		models  []modelStat
		workers []workerRow
		want    []string
		lacks   []string
	}{
		{
			name:   "failed workers are not listed",
			inner:  30,
			budget: 100,
			models: []modelStat{{Name: "m1", Slots: 2}},
			workers: []workerRow{
				{ID: "w1", Model: "m1", Task: "live task", Status: "running"},
				{ID: "w2", Model: "m1", Task: "failed task", Status: "failed"},
				{ID: "w3", Model: "m1", Task: "done task", Status: "done"},
			},
			want:  []string{"● m1", "▮▯ 1/2", "w1", "1✓"},
			lacks: []string{"w2", "failed task", "failed", "✗"},
		},
		{
			name:   "idle configured models still get headers",
			inner:  30,
			budget: 100,
			models: []modelStat{{Name: "idle", Slots: 2}, {Name: "also-idle", Slots: 2}},
			want:   []string{"● idle", "▯▯ 0/2", "● also-idle", "▯▯ 0/2"},
		},
		{
			name:   "full meter at capacity",
			inner:  30,
			budget: 100,
			models: []modelStat{{Name: "m1", Slots: 2}},
			workers: []workerRow{
				{ID: "w1", Model: "m1", Task: "one", Status: "running"},
				{ID: "w2", Model: "m1", Task: "two", Status: "running"},
			},
			want: []string{"● m1", "▮▮ 2/2"},
		},
		{
			name:   "rate shown when TokSec is positive",
			inner:  30,
			budget: 100,
			models: []modelStat{{Name: "m1", Slots: 2, TokSec: 312}},
			workers: []workerRow{
				{ID: "w1", Model: "m1", Task: "one", Status: "running"},
			},
			want: []string{"▮▯ 1/2 312t/s"},
		},
		{
			name:   "rate dropped first at narrow width",
			inner:  14,
			budget: 100,
			models: []modelStat{{Name: "m1", Slots: 2, TokSec: 312}},
			workers: []workerRow{
				{ID: "w1", Model: "m1", Task: "one", Status: "running"},
			},
			want:  []string{"▮▯ 1/2"},
			lacks: []string{"t/s"},
		},
		{
			name:   "busy/slots number yields before the meter",
			inner:  10,
			budget: 100,
			models: []modelStat{{Name: "m1", Slots: 2, TokSec: 312}},
			workers: []workerRow{
				{ID: "w1", Model: "m1", Task: "one", Status: "running"},
			},
			want:  []string{"● m1", "▮▯"},
			lacks: []string{"t/s", "1/2"},
		},
		{
			// The live case: a long model name plus its meter and count
			// overflow the rail ("● deepseek-flash ▮▮▮▯ 3/4" is 25 cells,
			// more once a done count joins the name) — the bar must
			// survive, the number goes.
			name:   "long name keeps the bar",
			inner:  24,
			budget: 100,
			models: []modelStat{{Name: "deepseek-flash", Slots: 4}},
			workers: []workerRow{
				{ID: "w1", Model: "deepseek-flash", Task: "one", Status: "running"},
				{ID: "w2", Model: "deepseek-flash", Task: "two", Status: "running"},
				{ID: "w3", Model: "deepseek-flash", Task: "three", Status: "running"},
			},
			want:  []string{"● deepseek-flash", "▮▮▮▯"},
			lacks: []string{"3/4"},
		},
		{
			name:   "number is the last resort when no meter fits",
			inner:  7,
			budget: 100,
			models: []modelStat{{Name: "m1", Slots: 4}},
			workers: []workerRow{
				{ID: "w1", Model: "m1", Task: "one", Status: "running"},
			},
			want:  []string{"1/4"},
			lacks: []string{"▮", "▯"},
		},
		{
			name:   "overflow collapses to a more marker",
			inner:  30,
			budget: 7, // 3 supervisor + 1 header + 3 rows for pairs/marker
			models: []modelStat{{Name: "m1", Slots: 4}},
			workers: []workerRow{
				{ID: "w1", Model: "m1", Task: "one", Status: "running"},
				{ID: "w2", Model: "m1", Task: "two", Status: "running"},
				{ID: "w3", Model: "m1", Task: "three", Status: "queued"},
				{ID: "w4", Model: "m1", Task: "four", Status: "queued"},
			},
			want: []string{"… 3 more"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := rosterTestModel(tc.models, tc.workers)
			lines := m.agentRosterLines(tc.inner, tc.budget)

			for i, line := range lines {
				if got := lipgloss.Width(line); got != tc.inner {
					t.Errorf("line %d width %d, want exactly %d: %q", i, got, tc.inner, plainANSI(line))
				}
			}
			all := plainANSI(strings.Join(lines, "\n"))
			for _, want := range tc.want {
				if !strings.Contains(all, want) {
					t.Errorf("roster missing %q:\n%s", want, all)
				}
			}
			for _, lack := range tc.lacks {
				if strings.Contains(all, lack) {
					t.Errorf("roster contains %q, want it absent:\n%s", lack, all)
				}
			}
		})
	}
}
