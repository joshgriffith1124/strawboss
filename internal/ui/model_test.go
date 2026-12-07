package ui

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// apply pushes msgs through Update and returns the evolved model.
func apply(t *testing.T, m Model, msgs ...tea.Msg) Model {
	t.Helper()
	for _, msg := range msgs {
		next, _ := m.Update(msg)
		var ok bool
		m, ok = next.(Model)
		if !ok {
			t.Fatalf("Update returned %T", next)
		}
	}
	return m
}

func demoState(t *testing.T) Model {
	t.Helper()
	// 132 columns: wide enough for the top bar's six full tab labels
	// AND its right-hand status (the bar drops the status below ~128).
	m := New(make(chan tea.Msg))
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 132, Height: 40},
		SupInitMsg{SessionID: "0123456789abcdef", Model: "claude-fable-5", Auth: "subscription", PID: 41772},
		ModelStatMsg{Name: "qwen-coder", TokSec: 74, Active: 2, Note: "sglang · GX10"},
		ModelStatMsg{Name: "qwen-small", Note: "sglang · single"},
		SupRateLimitMsg{FiveHour: 0.04, SevenDay: 0.11},
		SupUserMsg{Text: "Build the trade query builder module.", Time: time.Now()},
		SupTextDoneMsg{Text: "Splitting this into four tasks.", Time: time.Now()},
		SupToolMsg{ToolID: "t1", Name: "delegate", Delegate: &DelegateInfo{Model: "qwen-coder", Task: "scaffold the app"}},
		WorkerUpsertMsg{ID: "w1", Model: "qwen-coder", Task: "scaffold the app", Status: "running", Started: time.Now()},
		WorkerUsageMsg{ID: "w1", Input: 30000, Output: 8200},
		WorkerEventMsg{ID: "w1", Kind: "tool", Text: "bash pytest -q [completed]"},
		WorkerUpsertMsg{ID: "w2", Model: "qwen-small", Task: "docstrings", Status: "queued"},
		SupUsageMsg{Input: 1200, Output: 400, CacheRead: 14100, CacheWrite: 7200, CostUSD: 0.17, Turns: 1},
	)
	return m
}

func TestWorkerLifecycleAndBell(t *testing.T) {
	m := demoState(t)
	if len(m.workers) != 2 {
		t.Fatalf("workers = %d", len(m.workers))
	}
	if m.workers[0].Status != "running" || m.workers[0].In != 30000 {
		t.Errorf("w1 = %+v", m.workers[0])
	}
	if m.toast != "" {
		t.Errorf("toast before failure: %q", m.toast)
	}

	m = apply(t, m, WorkerUpsertMsg{ID: "w1", Status: "failed", Summary: "pytest: 3 failed"})
	if m.workers[0].Status != "failed" {
		t.Errorf("w1 = %+v", m.workers[0])
	}
	if !strings.Contains(m.toast, "w1 failed") {
		t.Errorf("toast = %q", m.toast)
	}
	if m.workers[0].Ended.IsZero() {
		t.Error("Ended not set")
	}
}

func TestStreamingFlushAndFinalize(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, SupTextDeltaMsg{Text: "partial "}, SupTextDeltaMsg{Text: "text"})
	if m.streaming != "partial text" {
		t.Errorf("streaming = %q", m.streaming)
	}
	// The final message replaces the accumulated deltas — no duplicate.
	m = apply(t, m, SupTextDoneMsg{Text: "partial text plus tail", Time: time.Now()})
	if m.streaming != "" {
		t.Error("streaming not reset")
	}
	if len(m.chat) != 1 || m.chat[0].text != "partial text plus tail" {
		t.Errorf("chat = %+v", m.chat)
	}
}

func TestUsageAccumulates(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m,
		SupUsageMsg{Input: 10, Output: 5, CacheRead: 100, CostUSD: 0.01, Turns: 1},
		SupUsageMsg{Input: 20, Output: 15, CacheRead: 200, CostUSD: 0.02, Turns: 1},
	)
	if m.supIn != 30 || m.supOut != 20 || m.supCacheRead != 300 || m.supTurns != 2 {
		t.Errorf("usage = in=%d out=%d cache=%d turns=%d", m.supIn, m.supOut, m.supCacheRead, m.supTurns)
	}
}

func TestTabKeys(t *testing.T) {
	m := demoState(t)
	if m.tab != tabChat {
		t.Fatalf("start tab = %d", m.tab)
	}
	// Tab now always steps forward one tab — on every tab, including the
	// Agents screen, where it used to toggle pane focus.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabDashboard {
		t.Errorf("tab=%d, want dashboard", m.tab)
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabWorktrees {
		t.Errorf("tab=%d, want worktrees", m.tab)
	}
	// Shift+tab from a non-Agents tab still steps BACK one tab.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.tab != tabDashboard {
		t.Errorf("tab = %d, want dashboard", m.tab)
	}
	// digits work outside the chat tab: 3 is Worktrees now (Logs is 6)
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("3")})
	if m.tab != tabWorktrees {
		t.Errorf("tab = %d, want worktrees", m.tab)
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("1")})
	if m.tab != tabChat {
		t.Errorf("tab = %d, want chat", m.tab)
	}
	// in chat, digits type into the input instead
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2")})
	if m.tab != tabChat || m.input.Value() != "2" {
		t.Errorf("tab = %d input = %q", m.tab, m.input.Value())
	}
}

// TestCyclePane covers shift+tab on the Agents screen: focus walks
// supervisor → each active (running/queued) worker in spawn order → the
// bottom panel → back to the supervisor, selecting each worker tile as it
// is focused. Finished workers are never focused. With no active workers
// it toggles focusSup/focusBottom.
func TestCyclePane(t *testing.T) {
	newAgentsModel := func(t *testing.T, upserts ...WorkerUpsertMsg) Model {
		t.Helper()
		m := New(make(chan tea.Msg))
		msgs := make([]tea.Msg, 0, len(upserts)+1)
		msgs = append(msgs, tea.WindowSizeMsg{Width: 132, Height: 40})
		for _, u := range upserts {
			msgs = append(msgs, u)
		}
		m = apply(t, m, msgs...)
		if m.tab != tabChat || m.focus != focusSup {
			t.Fatalf("start tab=%d focus=%d, want chat/focusSup", m.tab, m.focus)
		}
		return m
	}

	activeUpserts := []WorkerUpsertMsg{
		{ID: "w1", Model: "qwen-dsh", Task: "t1", Status: "running"},
		{ID: "w2", Model: "qwen-coder", Task: "t2", Status: "running"},
		{ID: "w3", Model: "fast-local", Task: "t3", Status: "done"},
	}

	tests := []struct {
		name      string
		upserts   []WorkerUpsertMsg
		presses   int
		wantFocus int
		wantSelID string // focused worker id; "" = no worker focused
	}{
		{"no active workers: first press focuses the bottom panel", nil, 1, focusBottom, ""},
		{"no active workers: second press returns to supervisor", nil, 2, focusSup, ""},
		{"no active workers: third press cycles back to the bottom panel", nil, 3, focusBottom, ""},
		{"two running, one done: first press focuses first running worker in spawn order", activeUpserts, 1, focusWork, "w1"},
		{"two running, one done: second press focuses second running worker", activeUpserts, 2, focusWork, "w2"},
		{"two running, one done: third press focuses the bottom panel", activeUpserts, 3, focusBottom, ""},
		{"two running, one done: fourth press returns to supervisor", activeUpserts, 4, focusSup, ""},
		{"two running, one done: fifth press wraps back to first running worker", activeUpserts, 5, focusWork, "w1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newAgentsModel(t, tt.upserts...)
			for i := 0; i < tt.presses; i++ {
				m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
			}
			if m.tab != tabChat {
				t.Fatalf("tab = %d, want chat", m.tab)
			}
			if m.focus != tt.wantFocus {
				t.Fatalf("focus = %d, want %d", m.focus, tt.wantFocus)
			}
			if tt.wantSelID == "" {
				return
			}
			sel := m.selectedWorker()
			if sel == nil || sel.ID != tt.wantSelID {
				t.Fatalf("selected = %+v, want %s", sel, tt.wantSelID)
			}
		})
	}

	// The done worker is never focused, no matter how far we cycle.
	m := newAgentsModel(t, activeUpserts...)
	for i := 0; i < 5; i++ {
		m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
		if m.focus == focusWork {
			sel := m.selectedWorker()
			if sel != nil && sel.ID == "w3" {
				t.Fatalf("press %d: done worker w3 was focused", i+1)
			}
		}
	}
}

// TestBottomTabKeysInFocusBottom: with the bottom panel focused, left/h
// step its Tasks/Logs/Metrics tab back and right/l forward, both wrapping
// around; t still steps it forward. From the worker focus the panel tab
// is untouched by left/right.
func TestBottomTabKeysInFocusBottom(t *testing.T) {
	tests := []struct {
		name      string
		startTab  int
		key       tea.KeyMsg
		wantFocus int
		wantTab   int
	}{
		{"right steps forward", bottomTasks, tea.KeyMsg{Type: tea.KeyRight}, focusBottom, bottomLogs},
		{"l steps forward", bottomTasks, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")}, focusBottom, bottomLogs},
		{"left steps back", bottomLogs, tea.KeyMsg{Type: tea.KeyLeft}, focusBottom, bottomTasks},
		{"h steps back", bottomMetrics, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("h")}, focusBottom, bottomLogs},
		{"right wraps metrics to tasks", bottomMetrics, tea.KeyMsg{Type: tea.KeyRight}, focusBottom, bottomTasks},
		{"left wraps tasks to metrics", bottomTasks, tea.KeyMsg{Type: tea.KeyLeft}, focusBottom, bottomMetrics},
		{"t still steps forward", bottomLogs, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")}, focusBottom, bottomMetrics},
		{"right in worker focus leaves the panel alone", bottomTasks, tea.KeyMsg{Type: tea.KeyRight}, focusWork, bottomTasks},
		{"left in worker focus leaves the panel alone", bottomMetrics, tea.KeyMsg{Type: tea.KeyLeft}, focusWork, bottomMetrics},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// demoState has w1 running and w2 queued: sup → w1 → w2 →
			// bottom panel is three shift+tab presses; the worker focus
			// lands on the first press.
			m := demoState(t)
			m.bottomTab = tt.startTab
			presses := 1
			if tt.wantFocus == focusBottom {
				presses = 3
			}
			for i := 0; i < presses; i++ {
				m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
			}
			if m.focus != tt.wantFocus {
				t.Fatalf("focus = %d, want %d", m.focus, tt.wantFocus)
			}
			m = apply(t, m, tt.key)
			if m.focus != tt.wantFocus {
				t.Fatalf("focus moved to %d after %v", m.focus, tt.key)
			}
			if m.bottomTab != tt.wantTab {
				t.Fatalf("bottomTab = %d, want %d", m.bottomTab, tt.wantTab)
			}
		})
	}
}

// TestKillInFocusBottom: the worker-table keys stay live on the Agents
// screen with the bottom panel focused (workerKeys is true for any
// non-supervisor focus): x on the selected running worker emits
// KillWorkerMsg and reaches the kill hook.
func TestKillInFocusBottom(t *testing.T) {
	tests := []struct {
		name     string
		upserts  []WorkerUpsertMsg
		presses  int // shift+tab presses from focusSup to focusBottom
		wantKill string
	}{
		{"solo running worker", []WorkerUpsertMsg{
			{ID: "w1", Model: "qwen-dsh", Task: "t1", Status: "running"},
		}, 2, "w1"},
		{"second running worker stays selected", []WorkerUpsertMsg{
			{ID: "w1", Model: "qwen-dsh", Task: "t1", Status: "running"},
			{ID: "w2", Model: "qwen-coder", Task: "t2", Status: "running"},
		}, 3, "w2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New(make(chan tea.Msg))
			msgs := make([]tea.Msg, 0, len(tt.upserts)+1)
			msgs = append(msgs, tea.WindowSizeMsg{Width: 132, Height: 40})
			for _, u := range tt.upserts {
				msgs = append(msgs, u)
			}
			m = apply(t, m, msgs...)
			var killed string
			m.OnKillWorker = func(id string) { killed = id }
			for i := 0; i < tt.presses; i++ {
				m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
			}
			if m.focus != focusBottom {
				t.Fatalf("focus = %d, want focusBottom", m.focus)
			}
			if sel := m.selectedWorker(); sel == nil || sel.ID != tt.wantKill || sel.Status != "running" {
				t.Fatalf("selected = %+v, want running worker %s", sel, tt.wantKill)
			}
			next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
			m = next.(Model)
			if cmd == nil {
				t.Fatal("x produced no cmd")
			}
			km, ok := cmd().(KillWorkerMsg)
			if !ok || km.ID != tt.wantKill {
				t.Fatalf("cmd msg = %#v, want KillWorkerMsg{%s}", cmd(), tt.wantKill)
			}
			m = apply(t, m, km)
			if killed != tt.wantKill {
				t.Errorf("killed = %q, want %q", killed, tt.wantKill)
			}
		})
	}
}

// TestTabWhileTypingSwitchesTabs: tab on the Agents screen now steps to the
// next top-level tab even while typing in the supervisor pane (unless a
// slash command completes), so typing is left untouched and resumes there.
func TestTabWhileTypingSwitchesTabs(t *testing.T) {
	m := demoState(t)
	m.input.SetValue("hello")
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabDashboard {
		t.Fatalf("tab = %d, want dashboard", m.tab)
	}
	if m.input.Value() != "hello" {
		t.Fatalf("input was rewritten: %q", m.input.Value())
	}
	// Shift+tab from a non-Agents tab steps back one.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.tab != tabChat {
		t.Fatalf("tab = %d, want chat", m.tab)
	}
}

func TestEnterEmitsPromptAndDemoNote(t *testing.T) {
	m := demoState(t)
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("hi there")})
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	if m.input.Value() != "" {
		t.Errorf("input not cleared: %q", m.input.Value())
	}
	if m.chat[len(m.chat)-1].kind != "user" || m.chat[len(m.chat)-1].text != "hi there" {
		t.Errorf("chat tail = %+v", m.chat[len(m.chat)-1])
	}
	if cmd == nil {
		t.Fatal("no cmd")
	}
	msg := cmd()
	sp, ok := msg.(SendPromptMsg)
	if !ok || sp.Text != "hi there" {
		t.Fatalf("cmd msg = %#v", msg)
	}
	// Without a live handler, the prompt lands as a demo note.
	m = apply(t, m, sp)
	if m.chat[len(m.chat)-1].kind != "note" {
		t.Errorf("chat tail = %+v", m.chat[len(m.chat)-1])
	}
}

func TestPromptHandlerWins(t *testing.T) {
	m := demoState(t)
	var got string
	m.OnPrompt = func(text string, images []Image) { got = text }
	m = apply(t, m, SendPromptMsg{Text: "do a thing"})
	if got != "do a thing" {
		t.Errorf("handler got %q", got)
	}
	if m.chat[len(m.chat)-1].kind == "note" {
		t.Error("demo note should not appear with a handler")
	}
}

func TestSortedWorkers(t *testing.T) {
	m := New(make(chan tea.Msg))
	base := time.Date(2026, 9, 6, 14, 0, 0, 0, time.UTC)
	m = apply(t, m,
		// Registry replay arrives oldest first; the table must not show it
		// that way — finished rows go newest first.
		WorkerUpsertMsg{ID: "w1", Status: "done", Started: base, Ended: base.Add(time.Minute)},
		WorkerUpsertMsg{ID: "w4", Status: "failed", Started: base.Add(2 * time.Minute), Ended: base.Add(20 * time.Minute)},
		WorkerUpsertMsg{ID: "w5", Status: "done", Started: base.Add(3 * time.Minute), Ended: base.Add(5 * time.Minute)},
		WorkerUpsertMsg{ID: "w2", Status: "running", Started: base.Add(30 * time.Minute)},
		WorkerUpsertMsg{ID: "w6", Status: "running", Started: base.Add(31 * time.Minute)},
		WorkerUpsertMsg{ID: "w3", Status: "queued"},
	)
	var got []string
	for _, r := range m.sortedWorkers() {
		got = append(got, r.ID)
	}
	want := "w3 w2 w6 w4 w5 w1"
	if strings.Join(got, " ") != want {
		t.Errorf("order = %v, want %s", got, want)
	}
	// Same end instant: higher id is newer.
	if workerNum("w316") <= workerNum("w237") || workerNum("x") != 0 {
		t.Error("workerNum")
	}
}

func TestViewsRenderKeyContent(t *testing.T) {
	m := demoState(t)

	chat := m.View()
	// Top bar right: two model stats up, supervisor + w1 running + w2
	// queued = 3 agents, no second usage sample yet so the rate is 0.
	// The token sidebar is the redesigned "TOKEN ECONOMY (session)"
	// box; the old "Tokens · plan vs free local" side panel is gone.
	for _, want := range []string{"strawboss", "Agents", "Tasks", "Worktrees",
		"Models", "Analytics", "Logs",
		"TOKEN ECONOMY (session)", "2 models up · 3 agents · 0 tok/s", "qwen-coder",
		"$0.00", "● ok", "YOU ·", "SUPERVISOR ·",
		"Build the trade query builder module.", "w1", "5h 4% · 7d 11%"} {
		if !strings.Contains(chat, want) {
			t.Errorf("chat view missing %q", want)
		}
	}
	// Model stats live in the Agents screen's bottom Metrics panel, not a
	// side panel; switch the bottom tab to check their content.
	m.bottomTab = bottomMetrics
	for _, want := range []string{"MODELS", "74 tok/s"} {
		if !strings.Contains(m.View(), want) {
			t.Errorf("metrics panel missing %q", want)
		}
	}

	m.tab = tabDashboard
	dash := m.View()
	// Tasks screen: worker table in the TASKS pane (with its tally) and
	// the selected worker's live pane beside the DETAIL column. The
	// supervisor token economy moved to the Analytics tab.
	for _, want := range []string{"TASKS", "DETAIL",
		"scaffold the app", "running", "queued", "qwen-small"} {
		if !strings.Contains(dash, want) {
			t.Errorf("dashboard view missing %q", want)
		}
	}

	m.tab = tabLogs
	logs := m.View()
	for _, want := range []string{"LOGS", "w1 running"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs view missing %q", want)
		}
	}

	if dump := os.Getenv("STRAWBOSS_DUMP"); dump != "" {
		m.tab = tabChat
		out := m.View() + "\n\n════════ DASHBOARD ════════\n\n"
		m.tab = tabDashboard
		out += m.View()
		os.WriteFile(dump, []byte(out), 0o644)
	}
}

// TestWorkerStreamScrolls: streamed deltas must flush completed lines into
// the transcript (scrolling), never accumulate into one rewriting line.
func TestWorkerStreamScrolls(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, WorkerUpsertMsg{ID: "w1", Model: "qwen-coder", Task: "t", Status: "running"})

	// Prose with newlines arrives in small deltas.
	for _, d := range []string{"First line", " of text\nSecond", " line\n\nThird grows"} {
		m = apply(t, m, WorkerEventMsg{ID: "w1", Kind: "reasoning", Text: d})
	}
	evs := m.workerEvents["w1"]
	if len(evs) != 3 {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].text != "First line of text" || !evs[0].done {
		t.Errorf("evs[0] = %+v", evs[0])
	}
	if evs[1].text != "Second line" || !evs[1].done {
		t.Errorf("evs[1] = %+v", evs[1])
	}
	if evs[2].text != "Third grows" || evs[2].done {
		t.Errorf("evs[2] = %+v", evs[2])
	}

	// A long unbroken paragraph force-wraps instead of growing forever.
	m = apply(t, m, WorkerEventMsg{ID: "w1", Kind: "reasoning", Text: strings.Repeat("word ", 80)})
	evs = m.workerEvents["w1"]
	for _, ev := range evs[:len(evs)-1] {
		if len(ev.text) > flushWidth {
			t.Errorf("flushed line too long (%d): %q…", len(ev.text), ev.text[:40])
		}
	}
	if n := len(evs); n < 5 {
		t.Errorf("long paragraph did not wrap into lines: %d entries", n)
	}

	// A tool event closes the growing line and logs to the logs tab.
	before := len(m.logs)
	m = apply(t, m, WorkerEventMsg{ID: "w1", Kind: "tool", Text: "bash pytest [completed]"})
	evs = m.workerEvents["w1"]
	if !evs[len(evs)-1].done || evs[len(evs)-1].kind != "tool" {
		t.Errorf("tail = %+v", evs[len(evs)-1])
	}
	if !evs[len(evs)-2].done {
		t.Errorf("growing line not closed by tool event: %+v", evs[len(evs)-2])
	}
	if len(m.logs) != before+1 {
		t.Errorf("tool event not logged (logs %d → %d)", before, len(m.logs))
	}
}

// TestToolLinesWrap: denial reasons and task text wrap across lines in the
// chat instead of disappearing behind an ellipsis.
func TestToolLinesWrap(t *testing.T) {
	m := New(make(chan tea.Msg))
	long := "Permission to use Write has been denied because Claude Code is running in don't ask mode. IMPORTANT: You may attempt to accomplish this action using other tools."
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 100, Height: 40},
		SupToolResultMsg{ToolID: "t1", Content: long, IsError: true},
	)
	view := m.View()
	// Single tokens (wrapping may break phrases across lines) from the
	// middle and the very end of the message.
	for _, want := range []string{"IMPORTANT:", "accomplish", "tools."} {
		if !strings.Contains(view, want) {
			t.Errorf("chat view lost %q", want)
		}
	}
}

func TestWorkerKillRetryKeys(t *testing.T) {
	m := demoState(t) // w1 running, w2 queued → display order: w2, w1
	// Tab steps to the next top-level tab; the worker-table keys
	// work there with the default (first-row) selection.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabDashboard {
		t.Fatalf("tab = %d", m.tab)
	}
	var killed, retried string
	m.OnKillWorker = func(id string) { killed = id }
	m.OnRetryWorker = func(id string) { retried = id }

	// Retry on the selected queued worker is refused with a toast.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if !strings.Contains(m.toast, "still running") {
		t.Errorf("toast = %q", m.toast)
	}

	// Kill emits KillWorkerMsg for the selected worker and reaches the hook.
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("x produced no cmd")
	}
	km, ok := cmd().(KillWorkerMsg)
	if !ok || km.ID != "w2" {
		t.Fatalf("cmd msg = %#v", km)
	}
	m = apply(t, m, km)
	if killed != "w2" {
		t.Errorf("killed = %q", killed)
	}

	// Once w2 fails, kill refuses and retry goes through.
	m = apply(t, m, WorkerUpsertMsg{ID: "w2", Status: "failed", Summary: "aborted"})
	m.selected = 1 // display order now: w1 (running), w2 (failed)
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if !strings.Contains(m.toast, "nothing to kill") {
		t.Errorf("toast = %q", m.toast)
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("r produced no cmd")
	}
	rm, ok := cmd().(RetryWorkerMsg)
	if !ok || rm.ID != "w2" {
		t.Fatalf("cmd msg = %#v", rm)
	}
	m = apply(t, m, rm)
	if retried != "w2" {
		t.Errorf("retried = %q", retried)
	}
}

func TestWorkerUndoKey(t *testing.T) {
	m := demoState(t)
	// Tab steps to the next top-level tab; undo keys work on the
	// Tasks screen.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabDashboard {
		t.Fatalf("tab = %d", m.tab)
	}

	// Finish w2 so it becomes undoable; w1 stays running.
	m = apply(t, m, WorkerUpsertMsg{ID: "w2", Status: "done", Summary: "ok", Dir: "/tmp/w2"})
	m.selected = 1 // display order now: w1 (running), w2 (done)
	if wk := m.selectedWorker(); wk == nil || wk.ID != "w2" {
		t.Fatalf("selected = %+v", wk)
	}

	var calls []string
	var dirs []string
	m.OnUndoWorker = func(id, dir string) ([]string, error) {
		calls = append(calls, id)
		dirs = append(dirs, dir)
		return []string{"a.go"}, nil
	}

	// First "u" arms the confirmation without calling the hook.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")})
	if len(calls) != 0 {
		t.Fatalf("first u called the hook %d time(s)", len(calls))
	}
	if !strings.Contains(m.toast, "press u again to revert w2's edits") {
		t.Errorf("toast = %q", m.toast)
	}

	// A stray key disarms: the next "u" re-arms instead of undoing.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")}) // no room to move; still a key press
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")})
	if len(calls) != 0 {
		t.Fatalf("u after a stray key called the hook %d time(s)", len(calls))
	}

	// Confirm: the second "u" on a fresh arm undoes with the worker's dir.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")})
	if len(calls) != 1 || calls[0] != "w2" || dirs[0] != "/tmp/w2" {
		t.Fatalf("calls = %v, dirs = %v", calls, dirs)
	}
	if !strings.Contains(m.toast, "reverted 1 file(s) from w2") {
		t.Errorf("toast = %q", m.toast)
	}

	// A running worker never reaches the hook, even twice.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")}) // back to w1 (running)
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")})
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")})
	if len(calls) != 1 {
		t.Fatalf("running worker called the hook %d time(s)", len(calls))
	}
	if !strings.Contains(m.toast, "w1 is still running") {
		t.Errorf("toast = %q", m.toast)
	}
}

func TestToastMsgShowsAndExpires(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, ToastMsg{Text: "retrying w3's task on qwen-coder"})
	if !strings.Contains(m.toast, "retrying w3") {
		t.Errorf("toast = %q", m.toast)
	}
	m = apply(t, m, tickMsg(time.Now().Add(10*time.Second)))
	if m.toast != "" {
		t.Errorf("toast survived expiry: %q", m.toast)
	}
}

func TestWorkerFilter(t *testing.T) {
	m := demoState(t)
	// Tab steps to the Tasks screen, where / opens the filter.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	if !m.filtering {
		t.Fatal("/ did not open the filter")
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("w2")},
		tea.KeyMsg{Type: tea.KeyEnter})
	if m.filtering || m.filter != "w2" {
		t.Fatalf("filtering=%v filter=%q", m.filtering, m.filter)
	}
	rows := m.visibleWorkers()
	if len(rows) != 1 || rows[0].ID != "w2" {
		t.Fatalf("rows = %+v", rows)
	}
	// "!" shorthand = running.
	m.filter = "!"
	rows = m.visibleWorkers()
	if len(rows) != 1 || rows[0].Status != "running" {
		t.Fatalf("running rows = %+v", rows)
	}
	// esc clears an applied filter before leaving the tab.
	m.filter = "w2"
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.filter != "" || m.tab != tabDashboard {
		t.Fatalf("filter=%q tab=%d", m.filter, m.tab)
	}
}

func TestLogsSourceFilterCycles(t *testing.T) {
	m := demoState(t)
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("3")})
	if m.input.Value() != "3" {
		t.Fatalf("digit in chat should type: input=%q", m.input.Value())
	}
	// Shift+tab on the Agents screen cycles pane focus instead of
	// switching tabs; with focus on a worker, digits switch tabs.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.tab != tabChat || m.focus != focusWork {
		t.Fatalf("tab=%d focus=%d, want chat/focusWork", m.tab, m.focus)
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("6")})
	if m.tab != tabLogs {
		t.Fatalf("tab = %d", m.tab)
	}
	want := []string{"sup", "wrk", "app", ""}
	for _, exp := range want {
		m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("f")})
		if m.logSrc != exp {
			t.Fatalf("logSrc = %q, want %q", m.logSrc, exp)
		}
	}
}

func TestTokensPanelEconomy(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 120, Height: 40},
		// Cache-heavy supervisor: 300k cache reads vs 5k fresh — the bar
		// must reflect fresh spend, not raw volume.
		SupUsageMsg{Input: 3000, Output: 2000, CacheRead: 300000, Turns: 1},
		WorkerUpsertMsg{ID: "w1", Model: "qwen-dsh", Task: "t", Status: "done"},
		WorkerUsageMsg{ID: "w1", Input: 40000, Output: 5000},
	)
	tokens := m.viewTokensPanel(38)
	// The headline is fresh tokens (5k), never cache-inflated (305k),
	// with cache reads on their own dim line and a cost-weighted split.
	if !strings.Contains(tokens, "5.0k") || !strings.Contains(tokens, "cache reads") {
		t.Errorf("headline not fresh:\n%s", tokens)
	}
	if strings.Contains(tokens, "305.0k") {
		t.Errorf("cache-inflated headline:\n%s", tokens)
	}
	if !strings.Contains(tokens, "plan-equiv") || !strings.Contains(tokens, "leverage") {
		t.Errorf("cost-weighted split missing:\n%s", tokens)
	}
}

func TestRetryAllFailed(t *testing.T) {
	m := demoState(t)
	m = apply(t, m,
		WorkerUpsertMsg{ID: "w1", Status: "failed", Summary: "boom"},
		WorkerUpsertMsg{ID: "w3", Model: "qwen-dsh", Task: "t3", Status: "failed", Summary: "bang"},
		tea.KeyMsg{Type: tea.KeyTab}) // dashboard
	var retried []string
	m.OnRetryWorker = func(id string) { retried = append(retried, id) }

	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("R")})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("R produced no cmd")
	}
	// Batch cmds resolve to RetryWorkerMsg per failed worker; feed them back.
	if msg := cmd(); msg != nil {
		collect := func(ms tea.Msg) {
			if rm, ok := ms.(RetryWorkerMsg); ok {
				m = apply(t, m, rm)
			}
			if batch, ok := ms.(tea.BatchMsg); ok {
				for _, c := range batch {
					if inner := c(); inner != nil {
						if rm, ok := inner.(RetryWorkerMsg); ok {
							m = apply(t, m, rm)
						}
					}
				}
			}
		}
		collect(msg)
	}
	if len(retried) != 2 {
		t.Fatalf("retried = %v, want w1 and w3", retried)
	}
	// A filter scopes the sweep.
	m.filter = "bang"
	retried = nil
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("R")})
	m = next.(Model)
	if !strings.Contains(m.toast, "retrying 1 failed") {
		t.Errorf("toast = %q", m.toast)
	}
}

func TestWorkerDetailShowsThroughputAndContext(t *testing.T) {
	m := demoState(t)
	m = apply(t, m,
		ModelStatMsg{Name: "qwen-coder", Note: "opencode", ContextWindow: 262144},
		WorkerUsageMsg{ID: "w1", Input: 40000, Output: 9000, Ctx: 30000},
	)
	m.selected = 1 // display order: w2 (queued), w1 (running)
	wk := m.selectedWorker()
	if wk == nil || wk.ID != "w1" {
		t.Fatalf("selected = %+v", wk)
	}
	// Age the run so the lifetime average is what the fact line can
	// compute (the live rate needs a fresh usage sample).
	m.now = wk.Started.Add(5 * time.Minute)
	out := strings.Join(m.workerDetailLines(wk, 120), "\n")
	for _, want := range []string{"49.0k", "avg 30", "ctx 30.0k", "262.1k", "started", "log "} {
		if !strings.Contains(out, want) {
			t.Errorf("detail missing %q:\n%s", want, out)
		}
	}
}

func TestWorkerDetailFacts(t *testing.T) {
	m := demoState(t)
	// Three usage updates with growing output → rate history + steps.
	for i, out := range []int{1000, 3000, 6000} {
		r := m.workerRates["w1"]
		r.at = time.Now().Add(-time.Second) // age the sample so a delta computes
		m.workerRates["w1"] = r
		m = apply(t, m, WorkerUsageMsg{ID: "w1", Input: 10000 + i, Output: out, Ctx: 5000 + i})
	}
	if m.worker("w1").Steps != 3 {
		t.Errorf("steps = %d", m.worker("w1").Steps)
	}
	if len(m.workerRates["w1"].hist) < 2 {
		t.Fatalf("hist = %v", m.workerRates["w1"].hist)
	}

	// A finished worker's facts: the step count, the context footprint,
	// and the full task all stay visible in the detail column.
	m = apply(t, m,
		WorkerEventMsg{ID: "w1", Kind: "error", Text: "bash: tests exploded"},
		WorkerUpsertMsg{ID: "w1", Status: "failed", Summary: "worker stopped"},
	)
	m.selected = 0 // failed w1 sorts after queued w2… find it
	rows := m.visibleWorkers()
	for i, r := range rows {
		if r.ID == "w1" {
			m.selected = i
		}
	}
	wk := m.selectedWorker()
	if wk == nil || wk.ID != "w1" {
		t.Fatalf("selected = %+v", wk)
	}
	out := strings.Join(m.workerDetailLines(wk, 140), "\n")
	for _, want := range []string{"step 3", "ctx 5.0k", "scaffold the app"} {
		if !strings.Contains(out, want) {
			t.Errorf("detail missing %q:\n%s", want, out)
		}
	}
	if len(m.workerRates["w1"].hist) >= 3 {
		spark := sparkline(m.workerRates["w1"].hist, 20)
		if spark == "" {
			t.Error("sparkline empty despite history")
		}
	}
}

// TestWorkerUsageLumpRate: the output counter advances in lumps, one per
// model step. A sample must measure its delta from the last counter
// ADVANCE, not from the previous sample, and hold the last rate while the
// count sits still — otherwise a 60s step of 2000 tokens reads as ~1000
// tok/s over the ~0s between two samples, which no local model can do.
func TestWorkerUsageLumpRate(t *testing.T) {
	type sample struct {
		out int           // cumulative output in the sample
		age time.Duration // how long ago the counter last advanced
	}
	tests := []struct {
		name    string
		samples []sample
		want    []float64 // rate after each sample
	}{
		{
			name: "lump step reads ~33 tok/s, not ~1000, and holds",
			samples: []sample{
				{0, 0},               // first sight: seed, no rate
				{0, 2 * time.Second}, // equal samples hold the anchor
				{0, 4 * time.Second},
				{2000, 60 * time.Second}, // the 60s step
				{2000, 2 * time.Second},  // held between advances
			},
			want: []float64{0, 0, 0, 2000.0 / 60, 2000.0 / 60},
		},
		{
			name: "steady steps",
			samples: []sample{
				{100, 0}, {200, 2 * time.Second}, {300, 2 * time.Second},
			},
			want: []float64{0, 50, 50},
		},
		{
			name: "reset drops the held rate and re-seeds",
			samples: []sample{
				{100, 0}, {200, 10 * time.Second}, {20, 12 * time.Second}, {80, 2 * time.Second},
			},
			want: []float64{0, 10, 0, 30},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := demoState(t) // w2 is a queued worker with no usage yet
			for i, s := range tt.samples {
				if i > 0 {
					r := m.workerRates["w2"]
					r.at = time.Now().Add(-s.age)
					m.workerRates["w2"] = r
				}
				m = apply(t, m, WorkerUsageMsg{ID: "w2", Input: 100, Output: s.out})
				if got := m.workerRates["w2"].rate; math.Abs(got-tt.want[i]) > 1 {
					t.Errorf("sample %d (out=%d, advance %vs ago): rate = %v, want ~%v",
						i, s.out, s.age, got, tt.want[i])
				}
			}
		})
	}
}

// TestWorkerRateServerOverride: a WorkerUsageMsg carrying the inference
// server's live rate replaces the usage-delta estimate for that worker; an
// absent rate leaves the delta behaviour exactly as before.
func TestWorkerRateServerOverride(t *testing.T) {
	seed := func(t *testing.T) Model {
		m := demoState(t) // w2 has no usage yet
		m = apply(t, m, WorkerUsageMsg{ID: "w2", Input: 100, Output: 100})
		r := m.workerRates["w2"]
		r.at = time.Now().Add(-2 * time.Second)
		m.workerRates["w2"] = r
		return m
	}

	t.Run("server rate wins", func(t *testing.T) {
		m := seed(t)
		m = apply(t, m, WorkerUsageMsg{ID: "w2", Input: 100, Output: 200, LiveTokS: 321, LiveTokSSet: true})
		if got := m.liveRate("w2"); math.Abs(got-321) > 0.01 {
			t.Errorf("liveRate = %v, want server rate 321", got)
		}
		hist := m.workerRates["w2"].hist
		if len(hist) == 0 || math.Abs(hist[len(hist)-1]-321) > 0.01 {
			t.Errorf("hist = %v, want its last sample to be the server rate", hist)
		}
	})

	t.Run("no server rate keeps the delta estimate", func(t *testing.T) {
		m := seed(t)
		m = apply(t, m, WorkerUsageMsg{ID: "w2", Input: 100, Output: 200})
		got := m.liveRate("w2")
		if math.Abs(got-50) > 1 {
			t.Errorf("liveRate = %v, want ~50 from the usage delta", got)
		}
		hist := m.workerRates["w2"].hist
		if len(hist) == 0 || math.Abs(hist[len(hist)-1]-got) > 0.01 {
			t.Errorf("hist = %v, want its last sample to be the delta rate %v", hist, got)
		}
	})
}

// TestWorkerRateWindow: the rate anchor and staleness window. Idle polls
// must not move the anchor (a 60s step of 2500 tokens read as 1250 tok/s
// when each 2s poll reset the divisor), a sub-minRateWindow burst is
// absorbed without credit so its tokens don't inflate the next step, and
// the rate survives a silent worker for rateStale (90s), not 8s.
// The handler stamps time.Now(); like TestWorkerUsageLumpRate we drive
// time by re-aging the anchors between samples (and m.now for staleness).
func TestWorkerRateWindow(t *testing.T) {
	type sample struct {
		out    int           // cumulative output in the sample
		anchor time.Duration // how long ago the counter last advanced
		seen   time.Duration // silence after the sample: liveRate age (0 = fresh)
		want   float64       // liveRate after the sample
	}
	tests := []struct {
		name    string
		samples []sample
	}{
		{
			name: "idle polls don't dilute a 60s step",
			samples: []sample{
				{out: 0, anchor: 0, want: 0},                // first sight: seed
				{out: 0, anchor: 2 * time.Second, want: 0},  // poll: anchor holds
				{out: 0, anchor: 30 * time.Second, want: 0}, // poll: still holds
				{out: 0, anchor: 58 * time.Second, want: 0}, // poll: still holds
				{out: 2500, anchor: 60 * time.Second, want: 2500.0 / 60},
				{out: 2500, anchor: 62 * time.Second, want: 2500.0 / 60}, // held
			},
		},
		{
			name: "burst is absorbed; only post-burst tokens count",
			samples: []sample{
				{out: 100, anchor: 0, want: 0}, // seed
				// Two samples <500ms after the anchor: counts absorbed,
				// not credited, so the divisor starts after the burst.
				{out: 300, anchor: 100 * time.Millisecond, want: 0},
				{out: 300, anchor: 100 * time.Millisecond, want: 0},
				{out: 400, anchor: 10 * time.Second, want: 10}, // 100/10, not 300/10
			},
		},
		{
			name: "rate survives 30s of silence, dies at 90s",
			samples: []sample{
				{out: 0, anchor: 0, want: 0},                     // seed
				{out: 2000, anchor: 10 * time.Second, want: 200}, // first advance
				{out: 2000, anchor: 12 * time.Second, want: 200}, // idle poll holds it
				{out: 2000, anchor: 12 * time.Second, seen: 30 * time.Second, want: 200},
				{out: 2000, anchor: 12 * time.Second, seen: 90 * time.Second, want: 0},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := demoState(t) // w2 is a queued worker with no usage yet
			for i, s := range tt.samples {
				m.now = time.Now()
				if i > 0 {
					r := m.workerRates["w2"]
					r.at = m.now.Add(-s.anchor)
					m.workerRates["w2"] = r
				}
				m = apply(t, m, WorkerUsageMsg{ID: "w2", Input: 100, Output: s.out})
				if s.seen > 0 { // silence: age the last-sample stamp
					r := m.workerRates["w2"]
					r.seen = m.now.Add(-s.seen)
					m.workerRates["w2"] = r
				}
				if got := m.liveRate("w2"); math.Abs(got-s.want) > 1 {
					t.Errorf("sample %d (out=%d, advance %vs ago, silent %vs): rate = %v, want ~%v",
						i, s.out, s.anchor, s.seen, got, s.want)
				}
			}
		})
	}
}

func TestSupervisorDetailRecentResults(t *testing.T) {
	m := demoState(t)
	m = apply(t, m,
		SupToolResultMsg{ToolID: "t1", Content: "w1 failed 2m10s · log /l\nworker stopped", IsError: true},
		SupToolResultMsg{ToolID: "t2", Content: "some Read output that is not a delegation"},
	)
	out := strings.Join(m.supervisorDetailLines(140), "\n")
	for _, want := range []string{"recent delegation results", "w1 failed 2m10s"} {
		if !strings.Contains(out, want) {
			t.Errorf("detail missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "not a delegation") {
		t.Error("non-delegation tool result leaked into recent results")
	}
}

func TestNormalizeDroppedPaths(t *testing.T) {
	cases := map[string]string{
		`look at "C:\Users\josh\my file.txt" please`: "look at /mnt/c/Users/josh/my file.txt please",
		`check C:\temp\x.log`:                        "check /mnt/c/temp/x.log",
		"plain /home/josh/file.go untouched":         "plain /home/josh/file.go untouched",
		`D:\data\set.csv and E:\other\y.txt`:         "/mnt/d/data/set.csv and /mnt/e/other/y.txt",
	}
	for in, want := range cases {
		if got := normalizeDroppedPaths(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSessionPicker(t *testing.T) {
	m := demoState(t)
	var switched []string
	m.OnListSessions = func() []SessionInfo {
		return []SessionInfo{
			{ID: "ses-new", Run: "run-2", Label: "current work", Current: true, Workers: 3, Done: 2},
			{ID: "ses-old", Run: "run-1", Label: "farkle game", Workers: 12, Done: 9, Failed: 3},
		}
	}
	m.OnSwitchSession = func(id, run string) { switched = append(switched, id+"/"+run) }

	// Tab steps to the Tasks screen; s opens the session picker there.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	if !m.picking || len(m.sessions) != 2 {
		t.Fatalf("picking=%v sessions=%d", m.picking, len(m.sessions))
	}
	out := m.viewSessionPicker(120, 20)
	for _, want := range []string{"farkle game", "current work", "current", "12w"} {
		if !strings.Contains(out, want) {
			t.Errorf("picker missing %q", want)
		}
	}
	// Enter on the current session: no switch.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(switched) != 0 || m.picking {
		t.Fatalf("switched=%v picking=%v", switched, m.picking)
	}
	// Reopen, pick the old one.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")},
		tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeyEnter})
	if len(switched) != 1 || switched[0] != "ses-old/run-1" {
		t.Fatalf("switched = %v", switched)
	}
	// The switch announcement resets chat and workers.
	m = apply(t, m, SessionSwitchedMsg{ID: "ses-old"})
	if len(m.workers) != 0 || m.sessionID != "ses-old" {
		t.Errorf("workers=%d session=%q", len(m.workers), m.sessionID)
	}
	if len(m.chat) != 1 || m.chat[0].kind != "note" {
		t.Errorf("chat = %+v", m.chat)
	}
}

func TestBranchReview(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})

	b1 := "strawboss/w1-trade-query"
	b2 := "strawboss/w2-docstrings"
	var listCalls int
	m.OnListBranches = func() []BranchInfo {
		listCalls++
		return []BranchInfo{
			{Name: b1, Ahead: 2, Files: 3, Added: 120, Deleted: 40,
				Subject: "scaffold trade query", When: time.Now().Add(-5 * time.Minute)},
			{Name: b2, Ahead: 1, Files: 1, Added: 30, Deleted: 2,
				Subject: "docstrings for pkg", When: time.Now().Add(-time.Hour)},
		}
	}
	var diffs []string
	m.OnBranchDiff = func(name string) (string, error) {
		diffs = append(diffs, name)
		return "diff --git a/x.go b/x.go\n@@ -1 +1 @@\n-old line\n+new line for " + name, nil
	}
	var merges, discards []string
	m.OnMergeBranch = func(name string) error {
		merges = append(merges, name)
		return nil
	}
	m.OnDiscardBranch = func(name string) error {
		discards = append(discards, name)
		return nil
	}

	// b (from any non-typing state) opens the Worktrees tab and loads the
	// branch list through OnListBranches.
	m = apply(t, m,
		tea.KeyMsg{Type: tea.KeyTab},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("b")})
	if m.tab != tabWorktrees || !m.reviewing || len(m.branches) != 2 {
		t.Fatalf("tab=%d reviewing=%v branches=%d", m.tab, m.reviewing, len(m.branches))
	}
	out := m.viewBranchPicker(120, 20)
	if !strings.Contains(out, "WORKTREES · strawboss/* branches") {
		t.Errorf("picker missing the pane head:\n%s", out)
	}
	for _, want := range []string{"w1-trade-query", "w2-docstrings", "+120", "-40", "scaffold trade query"} {
		if !strings.Contains(out, want) {
			t.Errorf("picker missing %q", want)
		}
	}

	// Select the second branch and open its diff.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeyEnter})
	if m.brIdx != 1 || len(diffs) != 1 || diffs[0] != b2 {
		t.Fatalf("brIdx=%d diffs=%v", m.brIdx, diffs)
	}
	if !strings.Contains(m.diffText, "new line for "+b2) {
		t.Errorf("diffText = %q", m.diffText)
	}
	if got := m.viewBranchDiff(120, 20); !strings.Contains(got, "new line for "+b2) {
		t.Errorf("diff view missing content")
	}
	// esc closes the diff but keeps the overlay open.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.diffText != "" || !m.reviewing {
		t.Fatalf("diffText=%q reviewing=%v", m.diffText, m.reviewing)
	}

	// Two-press merge confirm on the selected (second) branch.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")})
	if len(merges) != 0 || !strings.Contains(m.toast, "press m again") {
		t.Fatalf("merges=%v toast=%q", merges, m.toast)
	}
	before := listCalls
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")})
	if len(merges) != 1 || merges[0] != b2 || !strings.Contains(m.toast, "merged "+b2) {
		t.Fatalf("merges=%v toast=%q", merges, m.toast)
	}
	if listCalls <= before {
		t.Errorf("branch list not reloaded after merge (calls=%d)", listCalls)
	}

	// Discard: two presses confirm.
	m = apply(t, m,
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")},
	)
	if len(discards) != 1 || discards[0] != b2 {
		t.Fatalf("discards=%v", discards)
	}

	// Moving the selection between the two presses cancels the confirm.
	m = apply(t, m,
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")},
		tea.KeyMsg{Type: tea.KeyUp},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")},
	)
	if len(discards) != 1 {
		t.Errorf("discard fired despite selection move: %v", discards)
	}

	// esc closes the review and returns to the Agents tab.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.tab != tabChat || m.reviewing || m.brConfirm != "" {
		t.Fatalf("tab=%d reviewing=%v brConfirm=%q", m.tab, m.reviewing, m.brConfirm)
	}
}

func TestBranchReviewNoHooks(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 120, Height: 40},
		tea.KeyMsg{Type: tea.KeyTab},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("b")},
	)
	if m.tab != tabWorktrees || !m.reviewing {
		t.Fatalf("tab=%d reviewing=%v", m.tab, m.reviewing)
	}
	// No branch hook: the tab shows a faint demo notice instead of a list.
	if !strings.Contains(m.View(), "demo replay — no branches") {
		t.Errorf("view missing the demo notice:\n%s", m.View())
	}
}

// TestTabDigitsSelect: keys 1-6 select the six tabs in display order.
func TestTabDigitsSelect(t *testing.T) {
	tests := []struct {
		key string
		tab int
	}{
		{"1", tabChat},
		{"2", tabDashboard},
		{"3", tabWorktrees},
		{"4", tabModels},
		{"5", tabAnalytics},
		{"6", tabLogs},
	}
	for _, tt := range tests {
		t.Run("key "+tt.key, func(t *testing.T) {
			// From a pane focus (the bottom panel here, no workers),
			// where digits switch tabs instead of typing into the
			// chat input.
			m := New(make(chan tea.Msg))
			m = apply(t, m,
				tea.WindowSizeMsg{Width: 132, Height: 40},
				tea.KeyMsg{Type: tea.KeyShiftTab},
				tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tt.key)},
			)
			if m.tab != tt.tab {
				t.Fatalf("tab = %d, want %d", m.tab, tt.tab)
			}
		})
	}
}

// TestBKeyOpensWorktrees: b switches to the Worktrees tab and calls
// OnListBranches to load the list.
func TestBKeyOpensWorktrees(t *testing.T) {
	m := New(make(chan tea.Msg))
	listCalls := 0
	m.OnListBranches = func() []BranchInfo {
		listCalls++
		return []BranchInfo{{Name: "strawboss/w1-x"}}
	}
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 132, Height: 40},
		tea.KeyMsg{Type: tea.KeyTab},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("b")},
	)
	if m.tab != tabWorktrees {
		t.Fatalf("tab = %d, want worktrees", m.tab)
	}
	if !m.reviewing {
		t.Error("branch review not opened")
	}
	if listCalls != 1 || len(m.branches) != 1 {
		t.Errorf("OnListBranches calls = %d, branches = %d", listCalls, len(m.branches))
	}
}

// TestEscFromWorktreesReturnsToChat: esc in the branch review goes back to
// the Agents tab and closes the review.
func TestEscFromWorktreesReturnsToChat(t *testing.T) {
	m := New(make(chan tea.Msg))
	m.OnListBranches = func() []BranchInfo {
		return []BranchInfo{{Name: "strawboss/w1-x"}}
	}
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 132, Height: 40},
		tea.KeyMsg{Type: tea.KeyTab},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("b")},
		tea.KeyMsg{Type: tea.KeyEsc},
	)
	if m.tab != tabChat {
		t.Fatalf("tab = %d, want chat", m.tab)
	}
	if m.reviewing {
		t.Error("reviewing still open after esc")
	}
}

// TestAnalyticsKeyLoadsScorecard: entering Analytics (key 5) calls
// OnScorecard once and stores the rows in m.scores; leaving and
// re-entering reloads it.
func TestAnalyticsKeyLoadsScorecard(t *testing.T) {
	m := New(make(chan tea.Msg))
	rows := []ScoreRow{{Model: "qwen-coder", Attempts: 4, Done: 3, Failed: 1, Median: 90 * time.Second}}
	calls := 0
	m.OnScorecard = func() []ScoreRow {
		calls++
		return rows
	}
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 132, Height: 40},
		tea.KeyMsg{Type: tea.KeyTab},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("5")},
	)
	if m.tab != tabAnalytics {
		t.Fatalf("tab = %d, want analytics", m.tab)
	}
	if calls != 1 {
		t.Fatalf("OnScorecard calls = %d, want 1", calls)
	}
	if len(m.scores) != 1 || m.scores[0] != rows[0] {
		t.Errorf("scores = %+v", m.scores)
	}
	// Leaving and re-entering reloads the scorecard.
	m = apply(t, m,
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("6")},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("5")},
	)
	if calls != 2 {
		t.Errorf("re-entry: OnScorecard calls = %d, want 2", calls)
	}
}

func TestLoudDenials(t *testing.T) {
	m := demoState(t)
	denial := "Permission to use Bash has been denied because Claude Code is running in don't ask mode. IMPORTANT: ..."
	m = apply(t, m,
		SupToolMsg{ToolID: "t9", Name: "Bash", Command: "ls -la /home/josh/git/test_job/"},
		SupToolResultMsg{ToolID: "t9", Content: denial, IsError: true},
	)
	last := m.chat[len(m.chat)-2] // note lands before the tool-in? order: tool-out, tool-in, note appended after
	found := false
	for _, it := range m.chat {
		if it.kind == "note" && strings.Contains(it.text, `"Bash(ls:*)"`) &&
			strings.Contains(it.text, "allowed_tools") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no loud denial note; last chat = %+v", last)
	}
	if !strings.Contains(m.toast, "denied Bash") {
		t.Errorf("toast = %q", m.toast)
	}
	// The same suggestion never repeats.
	notes := 0
	m = apply(t, m,
		SupToolMsg{ToolID: "t10", Name: "Bash", Command: "ls /tmp"},
		SupToolResultMsg{ToolID: "t10", Content: denial, IsError: true},
	)
	for _, it := range m.chat {
		if it.kind == "note" && strings.Contains(it.text, "Bash(ls:*)") {
			notes++
		}
	}
	if notes != 1 {
		t.Errorf("suggestion repeated %d times", notes)
	}
	// A non-Bash denial suggests the bare tool.
	if got := AllowSuggestion("WebSearch", ""); got != "WebSearch" {
		t.Errorf("suggestion = %q", got)
	}
}

func TestChatRenderingTamed(t *testing.T) {
	// Unbroken runs must never exceed the column: a JSON blob in a tool
	// result once shoved the side panel off-screen.
	long := strings.Repeat(`{"type":"assistant/chunk","seq":1,`, 30)
	m := demoState(t)
	m = apply(t, m,
		SupToolMsg{ToolID: "tr", Name: "Read", Command: "Read /some/log.jsonl"},
		SupToolResultMsg{ToolID: "tr", Content: long},
		SupTextDoneMsg{Text: "All **four workers** finished; run `advisor.py report` next.", Time: time.Now()},
	)
	out := m.viewChatColumn(120, 40)
	for _, line := range strings.Split(out, "\n") {
		if lipgloss.Width(line) > 120 {
			t.Fatalf("line overflows column (%d cols): %.80q", lipgloss.Width(line), line)
		}
	}
	// Non-delegation tool result collapsed hard (160 cap + ellipsis).
	if strings.Count(out, `"seq":1`) > 8 {
		t.Error("raw tool result not collapsed")
	}
	// Markdown styled, not asterisk soup.
	if strings.Contains(out, "**four workers**") {
		t.Error("bold markers rendered literally")
	}
	if !strings.Contains(out, "four workers") || !strings.Contains(out, "advisor.py report") {
		t.Error("styled text lost content")
	}
}

func TestMdInlineUnpaired(t *testing.T) {
	if got := mdInline("a ** b"); !strings.Contains(got, "** b") {
		t.Errorf("unpaired marker mangled: %q", got)
	}
	if got := mdInline("x **bold** y `code` z"); strings.Contains(got, "**") || strings.Contains(got, "`") {
		t.Errorf("markers left in: %q", got)
	}
}

func TestFeedBatchFoldsInOneUpdate(t *testing.T) {
	m := New(make(chan tea.Msg))
	batch := feedBatch{
		WorkerUpsertMsg{ID: "w1", Model: "m", Task: "a", Status: "running"},
		WorkerUsageMsg{ID: "w1", Input: 100, Output: 50},
		WorkerUpsertMsg{ID: "w2", Model: "m", Task: "b", Status: "done"},
		SupUsageMsg{Input: 10, Output: 5, Turns: 1},
	}
	next, cmd := m.Update(batch)
	m = next.(Model)
	if len(m.workers) != 2 || m.workers[0].Out != 50 || m.supTurns != 1 {
		t.Fatalf("batch not folded: workers=%d", len(m.workers))
	}
	if cmd == nil {
		t.Fatal("batch did not re-arm the listener")
	}
}

// TestBatchMsgReplayMatchesOneByOne: a BatchMsg folds history in one
// render — the model state must equal applying the same msgs one at a
// time, and the feed listener must re-arm EXACTLY once (not per inner
// msg; a double re-arm reads the feed concurrently).
func TestBatchMsgReplayMatchesOneByOne(t *testing.T) {
	msgs := []tea.Msg{
		WorkerUpsertMsg{ID: "w1", Model: "m", Task: "first", Status: "running", Started: time.Now()},
		WorkerEventMsg{ID: "w1", Kind: "text", Text: "working…", Replay: true},
		WorkerUsageMsg{ID: "w1", Input: 200, CacheRead: 100, Output: 80, Ctx: 300},
		WorkerUpsertMsg{ID: "w1", Status: "done", Summary: "ok", Ended: time.Now(), Replay: true},
	}
	stepped := New(make(chan tea.Msg))
	for _, msg := range msgs {
		next, _ := stepped.Update(msg)
		stepped = next.(Model)
	}
	// The re-arm cmd closes over the model's feed, so build the batched
	// model over a channel we control and can drain.
	feed := make(chan tea.Msg, 8)
	close(feed)
	batched := New(feed)
	next, cmd := batched.Update(BatchMsg{Msgs: msgs})
	batched = next.(Model)

	if len(batched.workers) != 1 || len(stepped.workers) != 1 {
		t.Fatalf("workers: batch=%d step=%d", len(batched.workers), len(stepped.workers))
	}
	if got, want := batched.workers[0], stepped.workers[0]; got != want {
		t.Errorf("batched row = %+v, stepped = %+v", got, want)
	}
	if len(batched.workerEvents["w1"]) != len(stepped.workerEvents["w1"]) {
		t.Errorf("events: batch=%d step=%d",
			len(batched.workerEvents["w1"]), len(stepped.workerEvents["w1"]))
	}
	if got, want := batched.workerRates["w1"].rate, stepped.workerRates["w1"].rate; got != want {
		t.Errorf("rate: batch=%v step=%v", got, want)
	}
	if cmd == nil {
		t.Fatal("BatchMsg did not re-arm the listener")
	}
	// A single re-arm is one cmd, not a tea.Batch of N Listens: run it
	// against the drained feed — one clean nil, no further reads.
	if msg := cmd(); msg != nil {
		t.Errorf("re-arm read from a closed feed: %v", msg)
	}
}

// TestLiveTurnUsageShowsMidTurn: the supervisor counter must move DURING
// a long turn (per-call estimates), then snap to the authoritative turn
// totals without double-counting.
func TestLiveTurnUsageShowsMidTurn(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 120, Height: 40},
		SupTurnUsageMsg{Input: 100, Output: 50, CacheRead: 2000, CacheWrite: 500},
		SupTurnUsageMsg{Input: 30, Output: 20, CacheRead: 2500},
	)
	in, cacheR, cacheW, out := m.supTokens()
	if in != 130 || out != 70 || cacheR != 4500 || cacheW != 500 {
		t.Fatalf("mid-turn totals = %d/%d/%d/%d", in, cacheR, cacheW, out)
	}
	tokens := m.viewTokensPanel(38)
	if !strings.Contains(tokens, "700 · ") {
		t.Errorf("mid-turn fresh total (700) not shown:\n%s", tokens)
	}

	// The turn result is authoritative: commit and drop the estimate.
	m = apply(t, m, SupUsageMsg{Input: 140, Output: 75, CacheRead: 4600, CacheWrite: 500, Turns: 1})
	in, cacheR, _, out = m.supTokens()
	if in != 140 || out != 75 || cacheR != 4600 {
		t.Fatalf("post-turn totals double-counted: %d/%d/%d", in, cacheR, out)
	}

	// An interrupted turn keeps its estimates.
	m = apply(t, m, SupTurnUsageMsg{Input: 10, Output: 5}, SupTurnDoneMsg{Interrupted: true})
	in, _, _, out = m.supTokens()
	if in != 150 || out != 80 {
		t.Fatalf("interrupted-turn estimate lost: %d/%d", in, out)
	}
}

func TestTokensPanelLeverage(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 120, Height: 40},
		// Supervisor: 1.0M fresh + 30M cache reads → plan-equiv 4.0M.
		SupUsageMsg{Input: 600000, Output: 400000, CacheRead: 30000000, Turns: 1},
		// Workers: 16M fresh + 3M cache reads.
		WorkerUpsertMsg{ID: "w1", Model: "qwen-dsh", Task: "t", Status: "done"},
		WorkerUsageMsg{ID: "w1", Input: 6000000, CacheRead: 3000000, Output: 10000000},
	)
	tokens := m.viewTokensPanel(40)
	for _, want := range []string{"plan-equiv", "leverage", "≈4.0x", "1:1 assumption", "~10% rate", "free"} {
		if !strings.Contains(tokens, want) {
			t.Errorf("panel missing %q:\n%s", want, tokens)
		}
	}
	// plan-equiv share: 4M / 20M = 20%.
	if !strings.Contains(tokens, "20%") || !strings.Contains(tokens, "80%") {
		t.Errorf("cost-weighted split wrong:\n%s", tokens)
	}
}

// TestSupContextTracksAndWarns: the context footprint follows each API
// call's full prompt size, the fresh-session advice fires exactly once
// past the warning line, and both token panels surface the number.
func TestSupContextTracksAndWarns(t *testing.T) {
	m := demoState(t)
	// The warning needs a KNOWN window; this test's numbers assume 200k.
	m = apply(t, m, SupCtxWindowMsg{Model: "claude-sonnet-5", Window: 200_000})
	m = apply(t, m, SupTurnUsageMsg{Input: 400, CacheRead: 30_000, CacheWrite: 2_000})
	if m.supCtx != 32_400 || m.ctxWarned {
		t.Fatalf("supCtx=%d warned=%v", m.supCtx, m.ctxWarned)
	}
	chatLen := len(m.chat)

	m = apply(t, m, SupTurnUsageMsg{Input: 500, CacheRead: 480_000})
	if m.supCtx != 480_500 || !m.ctxWarned {
		t.Fatalf("supCtx=%d warned=%v", m.supCtx, m.ctxWarned)
	}
	if len(m.chat) != chatLen+1 || !strings.Contains(m.chat[len(m.chat)-1].text, "/new") {
		t.Fatalf("expected one /new advice note, chat tail = %+v", m.chat[len(m.chat)-1])
	}
	// Crossing again stays quiet — advice is once per session.
	m = apply(t, m, SupTurnUsageMsg{Input: 500, CacheRead: 490_000})
	if len(m.chat) != chatLen+1 {
		t.Errorf("advice repeated: chat len %d", len(m.chat))
	}

	for name, out := range map[string]string{
		"chat panel": m.viewTokensPanel(46),
		// The supervisor's token economy moved from the dashboard's
		// detail split to the Analytics tab's right pane.
		"analytics": m.viewAnalyticsTab(120, 38),
	} {
		if !strings.Contains(out, "context") || !strings.Contains(out, "490.5k") {
			t.Errorf("%s missing context footprint", name)
		}
	}

	// A turn-total usage msg without ctx keeps the last known value.
	m = apply(t, m, SupUsageMsg{Input: 9000, CacheRead: 900_000, Turns: 1})
	if m.supCtx != 490_500 {
		t.Errorf("turn totals clobbered ctx: %d", m.supCtx)
	}
}

// TestSupContextSeededOnResume: the persisted ledger's ctx (SupUsageMsg
// seed) surfaces a bloated resumed session BEFORE the first prompt burns.
func TestSupContextSeededOnResume(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, tea.WindowSizeMsg{Width: 120, Height: 40},
		SupUsageMsg{Input: 8000, CacheRead: 2_400_000, Turns: 12, Ctx: 512_000, CtxWindow: 200_000})
	if m.supCtx != 512_000 || !m.ctxWarned {
		t.Fatalf("supCtx=%d warned=%v", m.supCtx, m.ctxWarned)
	}
	if len(m.chat) == 0 || !strings.Contains(m.chat[len(m.chat)-1].text, "/new") {
		t.Errorf("no resume advice in chat: %+v", m.chat)
	}
}

// TestNewSessionCommandAndKeys: `/new` in chat, `n` on the dashboard and
// in the picker all reach OnNewSession; the fresh-session announcement
// resets the context footprint and re-arms the advice.
func TestNewSessionCommandAndKeys(t *testing.T) {
	m := demoState(t)
	fresh := 0
	m.OnNewSession = func() { fresh++ }
	m = apply(t, m, SupTurnUsageMsg{CacheRead: 200_000}) // warned state

	// /new typed in chat: emits NewSessionMsg, sends no prompt.
	m.input.SetValue("/new")
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("/new produced no cmd")
	}
	nm, ok := cmd().(NewSessionMsg)
	if !ok {
		t.Fatalf("cmd msg = %#v", nm)
	}
	m = apply(t, m, nm)
	if fresh != 1 {
		t.Fatalf("OnNewSession calls = %d", fresh)
	}

	// n on the dashboard (tab steps to the Tasks screen).
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("dashboard n produced no cmd")
	}
	m = apply(t, m, cmd())
	if fresh != 2 {
		t.Fatalf("OnNewSession calls = %d", fresh)
	}

	// n inside the session picker closes it and asks for a fresh session.
	m.OnListSessions = func() []SessionInfo { return []SessionInfo{{ID: "ses-1"}} }
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	m = next.(Model)
	if m.picking || cmd == nil {
		t.Fatalf("picking=%v cmd=%v", m.picking, cmd)
	}
	m = apply(t, m, cmd())
	if fresh != 3 {
		t.Fatalf("OnNewSession calls = %d", fresh)
	}

	// The announcement (empty ID) resets ctx state and notes the fresh start.
	m = apply(t, m, SessionSwitchedMsg{})
	if m.supCtx != 0 || m.ctxWarned || m.sessionID != "" {
		t.Errorf("supCtx=%d warned=%v session=%q", m.supCtx, m.ctxWarned, m.sessionID)
	}
	if len(m.chat) != 1 || !strings.Contains(m.chat[0].text, "fresh session") {
		t.Errorf("chat = %+v", m.chat)
	}
}

// TestChatScroll: PgUp walks back into a long reply, an indicator says
// how to get back, PgDn/send re-join the live tail.
func TestChatScroll(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m, tea.WindowSizeMsg{Width: 120, Height: 20})
	for i := 0; i < 60; i++ {
		m = apply(t, m, RawLogMsg{Source: "app", Line: "x"}) // unrelated
		m.chat = append(m.chat, chatItem{kind: "note", when: time.Now(), text: fmt.Sprintf("line-%02d", i)})
	}

	bottom := m.viewChatColumn(80, 18)
	if !strings.Contains(bottom, "line-59") || strings.Contains(bottom, "line-05") {
		t.Fatalf("unscrolled view wrong:\n%s", bottom)
	}

	m = apply(t, m, tea.KeyMsg{Type: tea.KeyPgUp}, tea.KeyMsg{Type: tea.KeyPgUp},
		tea.KeyMsg{Type: tea.KeyPgUp}, tea.KeyMsg{Type: tea.KeyPgUp})
	if m.chatScroll == 0 {
		t.Fatal("pgup did not scroll")
	}
	scrolled := m.viewChatColumn(80, 18)
	if !strings.Contains(scrolled, "line-05") || strings.Contains(scrolled, "line-59") {
		t.Errorf("scrolled view wrong:\n%s", scrolled)
	}
	if !strings.Contains(scrolled, "lines below") {
		t.Errorf("scrolled view missing the follow indicator:\n%s", scrolled)
	}

	// Excess PgUp clamps at the top instead of showing nothing.
	for i := 0; i < 30; i++ {
		m = apply(t, m, tea.KeyMsg{Type: tea.KeyPgUp})
	}
	top := m.viewChatColumn(80, 18)
	if !strings.Contains(top, "line-00") {
		t.Errorf("top view wrong:\n%s", top)
	}

	// Sending a message snaps back to the live tail.
	m.input.SetValue("hello")
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.chatScroll != 0 {
		t.Errorf("chatScroll = %d after send", m.chatScroll)
	}
}

// TestBarCellsNeverPanics: strings.Repeat panics on a negative count, and
// the token bar renders outside any recover — so a bad ratio would take
// the whole TUI down rather than drawing a wrong bar.
func TestBarCellsNeverPanics(t *testing.T) {
	tests := []struct {
		name                     string
		barW, supEquiv, wrkFresh int
		want                     int
	}{
		{"even split", 40, 100, 100, 20},
		{"all supervisor", 40, 100, 0, 40},
		{"all workers", 40, 0, 100, 0},
		{"tiny supervisor share still shows", 40, 1, 100000, 1},
		{"negative worker count", 40, 100, -50, 40},
		{"negative supervisor count", 40, -100, 500, 0},
		{"both negative", 40, -100, -50, 0},
		{"negative width", -5, 100, 100, 0},
		{"zero total", 40, 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := barCells(tt.barW, tt.supEquiv, tt.wrkFresh)
			if got != tt.want {
				t.Errorf("barCells(%d,%d,%d) = %d, want %d",
					tt.barW, tt.supEquiv, tt.wrkFresh, got, tt.want)
			}
			if got < 0 || got > max(tt.barW, 0) {
				t.Fatalf("%d is outside [0,%d] — strings.Repeat would panic", got, tt.barW)
			}
		})
	}
}

// TestCtxGaugeUsesModelWindow: the gauge went red at 115k on a 1M model
// because the threshold was a fixed 100k, and then at 216k because an
// unknown window was guessed as 200k. Red needs a known denominator.
func TestCtxGaugeUsesModelWindow(t *testing.T) {
	tests := []struct {
		name     string
		window   int // 0 = not known
		ctx      int
		wantWarn bool
	}{
		{"unknown window never warns, even high", 0, 216_000, false},
		{"unknown window, low", 0, 50_000, false},
		{"1M model at 115k is fine", 1_000_000, 115_000, false},
		{"1M model at 216k is fine", 1_000_000, 216_200, false},
		{"1M model warns past half", 1_000_000, 600_000, true},
		{"200k model warns past half", 200_000, 115_000, true},
		{"200k model under half is fine", 200_000, 90_000, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Model{supCtxWindow: tt.window, supCtx: tt.ctx}
			if got := m.ctxWindow(); got != tt.window {
				t.Errorf("ctxWindow() = %d, want %d", got, tt.window)
			}
			if got := m.ctxBloated(); got != tt.wantWarn {
				t.Errorf("ctx %d of window %d: bloated = %v, want %v", tt.ctx, tt.window, got, tt.wantWarn)
			}
		})
	}
}

// TestCtxWindowMsgAppliesWithoutTouchingUsage: the init-time window comes
// as its own message so it cannot reset the live-turn counters the way a
// SupUsageMsg does.
func TestCtxWindowMsgAppliesWithoutTouchingUsage(t *testing.T) {
	m := New(make(chan tea.Msg))
	next, _ := m.Update(SupTurnUsageMsg{Input: 10, CacheRead: 5000})
	next, _ = next.(Model).Update(SupCtxWindowMsg{Model: "claude-opus-5[1m]", Window: 1_000_000})
	got := next.(Model)
	if got.ctxWindow() != 1_000_000 {
		t.Errorf("window = %d, want 1000000", got.ctxWindow())
	}
	if got.turnCacheRead != 5000 {
		t.Errorf("live-turn counters disturbed: turnCacheRead = %d", got.turnCacheRead)
	}
	next, _ = got.Update(SupCtxWindowMsg{Window: 0})
	if next.(Model).ctxWindow() != 1_000_000 {
		t.Error("a zero window erased a known one")
	}
}

// TestSupUsageLearnsWindow: the window arrives with the turn's usage and
// must be applied before the same message's context is judged, or the
// first turn on a 1M model still warns.
func TestSupUsageLearnsWindow(t *testing.T) {
	m := New(make(chan tea.Msg))
	next, _ := m.Update(SupUsageMsg{Turns: 1, Ctx: 300_000, CtxWindow: 1_000_000})
	got := next.(Model)
	if got.ctxWindow() != 1_000_000 {
		t.Errorf("window = %d, want 1000000", got.ctxWindow())
	}
	if got.ctxWarned {
		t.Error("warned at 300k of a 1M window")
	}
	// A later 0 must not erase what was learned.
	next2, _ := got.Update(SupUsageMsg{Turns: 1, Ctx: 310_000})
	if got := next2.(Model).ctxWindow(); got != 1_000_000 {
		t.Errorf("window after unreported update = %d, want 1000000", got)
	}
}

// TestReplayedFailureStaysSilent: restarting after a crash reads back
// every worker the crash killed. Announcing those claims they are failing
// now — the bug was a startup toast reading "w192 failed — aborted:
// terminated signal received" for a worker that died with the previous
// process.
func TestReplayedFailureStaysSilent(t *testing.T) {
	tests := []struct {
		name      string
		replay    bool
		wantToast bool
	}{
		{"live failure rings", false, true},
		{"replayed failure is silent", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New(make(chan tea.Msg))
			next, _ := m.Update(WorkerUpsertMsg{ID: "w192", Model: "qwen-dsh", Status: "running"})
			next, _ = next.(Model).Update(WorkerUpsertMsg{
				ID: "w192", Status: "failed",
				Summary: "aborted: terminated signal received",
				Replay:  tt.replay,
			})
			got := next.(Model)
			if (got.toast != "") != tt.wantToast {
				t.Errorf("toast = %q, want any=%v", got.toast, tt.wantToast)
			}
			// Either way the row records the failure and the logs tab keeps it.
			if w := got.worker("w192"); w == nil || w.Status != "failed" {
				t.Error("failure not recorded on the worker row")
			}
			if len(got.logs) == 0 {
				t.Error("failure missing from the logs tab")
			}
		})
	}
}

// TestStreamingSurvivesModelCopies: Bubble Tea passes Model by value and
// boxes it in a tea.Model interface between updates, so every field is
// copied constantly. A strings.Builder records its own address on first
// use and panics — "illegal use of non-zero Builder copied by value" — the
// next time a COPY writes to it. It also stores that address in a heap
// object as a live pointer, which the GC then finds dangling once the
// stack frame it named is gone: "found bad pointer in Go heap". Both
// crashes were seen live. Writing from two different stack depths makes
// the copy detectable deterministically.
func TestStreamingSurvivesModelCopies(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("streaming accumulator is not copy-safe: %v", r)
		}
	}()
	var m tea.Model = New(make(chan tea.Msg))
	m, _ = m.Update(SupTextDeltaMsg{Text: "one "})
	var deeper func(n int)
	deeper = func(n int) {
		if n > 0 {
			deeper(n - 1)
			return
		}
		m, _ = m.Update(SupTextDeltaMsg{Text: "two "})
	}
	deeper(8)
	m, _ = m.Update(SupTextDeltaMsg{Text: "three"})
	m, _ = m.Update(SupTextDoneMsg{Text: "one two three"})
	got := m.(Model)
	if len(got.chat) == 0 || got.chat[len(got.chat)-1].text != "one two three" {
		t.Errorf("chat did not receive the finished message: %+v", got.chat)
	}
}

// Slash commands: "/name …" is supervisor input (the CLI expands it), so
// it must reach OnPrompt untouched; only /new stays local. While a bare
// "/word" is typed, Tab completes from the supervisor's advertised list
// instead of switching tabs, and the hint strip shows the candidates.
func TestSlashCommandsCompleteAndPassThrough(t *testing.T) {
	var sent []string
	m := demoState(t)
	m.OnPrompt = func(s string, images []Image) { sent = append(sent, s) }
	m = apply(t, m, SupInitMsg{SessionID: "0123456789abcdef", Model: "claude-fable-5", Auth: "subscription",
		SlashCommands: []string{"compact", "loop", "context"}})

	m.input.SetValue("/lo")
	if got := m.slashMatches(); len(got) != 1 || got[0] != "/loop" {
		t.Fatalf("matches for /lo = %v", got)
	}
	if !strings.Contains(m.viewChatColumn(80, 20), "/loop") {
		t.Error("hint strip missing /loop")
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.input.Value() != "/loop " || m.tab != tabChat {
		t.Fatalf("after tab: input=%q tab=%d", m.input.Value(), m.tab)
	}
	// With arguments typed, there is nothing to complete: no hint, and
	// Tab now switches to the next tab like on every other screen.
	m.input.SetValue("/loop 5m run one iteration of LOOP.md")
	if got := m.slashMatches(); got != nil {
		t.Fatalf("matches with args = %v", got)
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabDashboard {
		t.Fatalf("tab with args: tab=%d focus=%d, want dashboard (no completion)", m.tab, m.focus)
	}
	if m.input.Value() != "/loop 5m run one iteration of LOOP.md" {
		t.Fatalf("input was rewritten: %q", m.input.Value())
	}
	// Back to the Agents screen so Enter can send below.
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.tab != tabChat || m.focus != focusSup {
		t.Fatalf("tab back: tab=%d focus=%d, want chat/focusSup", m.tab, m.focus)
	}
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("enter produced no cmd")
	}
	m = apply(t, m, cmd())
	if len(sent) != 1 || sent[0] != "/loop 5m run one iteration of LOOP.md" {
		t.Fatalf("sent = %q", sent)
	}
	// /c lists both local-less matches alphabetically as given; /n offers /new first.
	m.input.SetValue("/c")
	if got := m.slashMatches(); len(got) != 2 {
		t.Fatalf("matches for /c = %v", got)
	}
	m.input.SetValue("/n")
	if got := m.slashMatches(); len(got) != 1 || got[0] != "/new" {
		t.Fatalf("matches for /n = %v", got)
	}
	// A supervisor note lands in the chat as a note line.
	m = apply(t, m, SupNoteMsg{Text: "compact failed: Not enough messages to compact.", IsError: true})
	last := m.chat[len(m.chat)-1]
	if last.kind != "note" || !last.isError || !strings.Contains(last.text, "compact failed") {
		t.Fatalf("note = %+v", last)
	}
}

// Tool results render on one line: a Read of an indented file (cat -n
// numbers, YAML nesting) must not keep its whitespace runs, and a
// --task-file delegation shows the file instead of an empty task.
func TestToolResultSqueezesWhitespaceAndTaskFile(t *testing.T) {
	m := demoState(t)
	m = apply(t, m,
		SupToolMsg{ToolID: "t9", Name: "Bash", Command: `strawboss delegate --model glm-dsh --task-file /tmp/task.md`,
			Delegate: &DelegateInfo{Model: "glm-dsh", TaskFile: "/tmp/task.md"}},
		SupToolResultMsg{ToolID: "t9", Content: "   306\t          - btnWorkByHome:\n   307\t              Control: ModernButton\n"})
	out, in := m.chat[len(m.chat)-2], m.chat[len(m.chat)-1]
	if out.text != "Bash glm-dsh · task file /tmp/task.md" {
		t.Errorf("tool-out = %q", out.text)
	}
	if in.text != "306 - btnWorkByHome: 307 Control: ModernButton" {
		t.Errorf("tool-in = %q", in.text)
	}
	if strings.Contains(m.viewChatColumn(100, 30), "  - btnWorkByHome") {
		t.Error("whitespace run survived into the view")
	}
}

// TestModelSetMsgPrunesModels: after a models.toml reload (ModelSetMsg),
// stale rows are dropped, late stats for removed names stay out, and stats
// for new names in the set land normally.
func TestModelSetMsgPrunesModels(t *testing.T) {
	modelNames := func(m Model) []string {
		var out []string
		for _, s := range m.models {
			out = append(out, s.Name)
		}
		return out
	}

	m := New(make(chan tea.Msg))
	m = apply(t, m,
		ModelStatMsg{Name: "a"},
		ModelStatMsg{Name: "b"},
		ModelStatMsg{Name: "c"},
	)
	if len(m.models) != 3 {
		t.Fatalf("models = %v, want 3 entries", modelNames(m))
	}

	// Reload removes "b"; rows for names outside the set are dropped,
	// order otherwise preserved (models are kept name-sorted).
	m = apply(t, m, ModelSetMsg{Names: []string{"a", "c", "d"}})
	if got := strings.Join(modelNames(m), ","); got != "a,c" {
		t.Fatalf("names = %q, want %q", got, "a,c")
	}

	// Late poll pass reporting a removed model: ignored, no ghost row.
	m = apply(t, m, ModelStatMsg{Name: "b"})
	if len(m.models) != 2 {
		t.Fatalf("removed model re-added: %v", modelNames(m))
	}

	// A name in the set arrives with stats: added as usual.
	m = apply(t, m, ModelStatMsg{Name: "d", Active: 1})
	if len(m.models) != 3 {
		t.Fatalf("d not added: %v", modelNames(m))
	}
	if !m.modelSet["d"] || m.modelSet["b"] {
		t.Errorf("modelSet = %v", m.modelSet)
	}
}

// TestImagePasteAttachSendRemove: ctrl+v/alt+v trigger a paste cmd that
// runs OUTSIDE the Update loop; enter sends pending images (even with empty
// text); backspace on an empty input line drops the last attachment; an
// erroring paste attaches nothing.
func TestImagePasteAttachSendRemove(t *testing.T) {
	m := demoState(t)
	var gotText string
	var gotImages []Image
	m.OnPrompt = func(text string, images []Image) {
		gotText, gotImages = text, images
	}

	// Case 1: alt+v attaches a 2x3 image; enter with empty input sends it.
	m.OnPasteImage = func() (Image, error) {
		return Image{MediaType: "image/png", Data: make([]byte, 3000), Width: 2, Height: 3}, nil
	}
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("v"), Alt: true})
	m = next.(Model)
	if len(m.pending) != 0 {
		t.Fatalf("paste hook ran inside Update: pending = %+v", m.pending)
	}
	if cmd == nil {
		t.Fatal("alt+v produced no cmd")
	}
	m = apply(t, m, cmd()) // runs the hook off-loop, feeds back ImagePastedMsg
	if len(m.pending) != 1 || m.pending[0].Width != 2 || m.pending[0].Height != 3 {
		t.Fatalf("pending = %+v", m.pending)
	}
	if !strings.Contains(m.toast, "image attached · 2×3 · 2 KB") {
		t.Errorf("toast = %q", m.toast)
	}
	if !strings.Contains(m.View(), "attached: [image 1 · 2×3 · 2 KB]") {
		t.Error("attach line missing from chat view")
	}

	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("enter produced no cmd")
	}
	sp, ok := cmd().(SendPromptMsg)
	if !ok || sp.Text != "" || len(sp.Images) != 1 {
		t.Fatalf("send = %#v", sp)
	}
	m = apply(t, m, sp)
	if gotText != "" || len(gotImages) != 1 {
		t.Fatalf("OnPrompt got text=%q images=%d", gotText, len(gotImages))
	}
	if len(m.pending) != 0 {
		t.Errorf("pending not cleared after send: %+v", m.pending)
	}
	last := m.chat[len(m.chat)-1]
	if last.kind != "user" || !strings.HasPrefix(last.text, "[image 2×3] ") {
		t.Errorf("chat tail = %+v", last)
	}

	// Case 2: attach via ctrl+v; backspace with text edits the input,
	// backspace on empty input drops the attachment; enter then sends nothing.
	m.OnPasteImage = func() (Image, error) {
		return Image{MediaType: "image/jpeg", Data: make([]byte, 5000), Width: 4, Height: 5}, nil
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("ctrl+v produced no cmd")
	}
	m = apply(t, m, cmd())
	if len(m.pending) != 1 {
		t.Fatalf("pending = %+v", m.pending)
	}
	m = apply(t, m,
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")},
		tea.KeyMsg{Type: tea.KeyBackspace})
	if m.input.Value() != "" || len(m.pending) != 1 {
		t.Fatalf("backspace with text: input=%q pending=%d", m.input.Value(), len(m.pending))
	}
	m = apply(t, m, tea.KeyMsg{Type: tea.KeyBackspace})
	if len(m.pending) != 0 {
		t.Fatalf("backspace on empty input did not drop attachment: %+v", m.pending)
	}
	if !strings.Contains(m.toast, "image removed") {
		t.Errorf("toast = %q", m.toast)
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	if cmd != nil {
		t.Fatalf("enter with empty input+no attachments sent something: %#v", cmd())
	}
	if len(gotImages) != 1 {
		t.Errorf("OnPrompt called again: images=%d", len(gotImages))
	}

	// Case 3: erroring stub attaches nothing, toasts the error.
	m.OnPasteImage = func() (Image, error) {
		return Image{}, fmt.Errorf("no clipboard tool found")
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("ctrl+v produced no cmd on error path")
	}
	m = apply(t, m, cmd())
	if len(m.pending) != 0 {
		t.Fatalf("pending on error: %+v", m.pending)
	}
	if !strings.Contains(m.toast, "paste: no clipboard tool found") {
		t.Errorf("toast = %q", m.toast)
	}

	// Demo mode (no hook): paste toasts instead of attaching.
	m2 := New(make(chan tea.Msg))
	m2 = apply(t, m2, tea.KeyMsg{Type: tea.KeyCtrlV})
	if !strings.Contains(m2.toast, "demo replay — no clipboard") {
		t.Errorf("demo toast = %q", m2.toast)
	}
	if len(m2.pending) != 0 {
		t.Errorf("demo pending = %+v", m2.pending)
	}
}
