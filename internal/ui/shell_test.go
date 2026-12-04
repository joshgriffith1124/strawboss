package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// TestShellModeEnter: a leading "!" runs a shell command instead of
// sending a prompt; everything else still goes to the supervisor.
func TestShellModeEnter(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantCmd string // "" = no ShellCommandMsg
		wantSup bool
	}{
		{"command", "!ls", "ls", false},
		{"command with args and spaces", "  ! ls -la  ", "ls -la", false},
		{"pipes and quotes", `!grep -rn "foo" . | head`, `grep -rn "foo" . | head`, false},
		{"bare bang", "!", "", false},
		{"bang and spaces", "!   ", "", false},
		{"plain prompt", "hello supervisor", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := demoState(t)
			var gotCmd string
			var prompts []string
			m.OnShellCommand = func(cmd string) { gotCmd = cmd }
			m.OnPrompt = func(text string, images []Image) { prompts = append(prompts, text) }
			m.input.SetValue(tt.input)

			next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			m = next.(Model)
			var msgs []tea.Msg
			if cmd != nil {
				msgs = append(msgs, cmd())
			}
			m = apply(t, m, msgs...)

			if gotCmd != tt.wantCmd {
				t.Errorf("OnShellCommand = %q, want %q", gotCmd, tt.wantCmd)
			}
			if tt.wantSup {
				if len(prompts) != 1 || prompts[0] != tt.input {
					t.Errorf("OnPrompt = %q, want the input", prompts)
				}
				return
			}
			if len(prompts) != 0 {
				t.Errorf("OnPrompt called for a shell line: %q", prompts)
			}
			if tt.wantCmd == "" {
				// A bare "!" does nothing: input kept, no shell item.
				if m.input.Value() != tt.input {
					t.Errorf("input = %q, want %q", m.input.Value(), tt.input)
				}
				if m.shellRunning {
					t.Error("bare ! marked a shell running")
				}
				for _, it := range m.chat {
					if it.kind == "shell" {
						t.Errorf("bare ! appended a shell item: %+v", it)
					}
				}
				return
			}
			if m.input.Value() != "" {
				t.Errorf("input not cleared: %q", m.input.Value())
			}
			if !m.shellRunning {
				t.Error("shellRunning = false")
			}
			if last := m.chat[len(m.chat)-1]; last.kind != "shell" || last.text != "$ "+tt.wantCmd {
				t.Errorf("chat tail = %+v, want $ %s", last, tt.wantCmd)
			}
		})
	}
}

// TestShellModeKeepsPendingImages: a "!cmd" never consumes attachments —
// they belong to the next prompt.
func TestShellModeKeepsPendingImages(t *testing.T) {
	m := demoState(t)
	m.OnShellCommand = func(string) {}
	m.pending = []Image{{MediaType: "image/png", Width: 1, Height: 1}}
	m.input.SetValue("!ls")
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("no cmd")
	}
	m = apply(t, m, cmd())
	if len(m.pending) != 1 {
		t.Errorf("pending = %+v, want the image kept", m.pending)
	}
}

// TestShellSecondCommandRefused: only one "!cmd" at a time; a second is
// toasted and never reaches OnShellCommand.
func TestShellSecondCommandRefused(t *testing.T) {
	m := demoState(t)
	calls := 0
	m.OnShellCommand = func(string) { calls++ }
	m.shellRunning = true
	m.input.SetValue("!pwd")
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	if cmd != nil {
		t.Fatalf("second ! produced a cmd: %#v", cmd())
	}
	if calls != 0 {
		t.Errorf("OnShellCommand called %d times", calls)
	}
	if !strings.Contains(m.toast, "a shell command is already running") {
		t.Errorf("toast = %q", m.toast)
	}
	if m.input.Value() != "!pwd" {
		t.Errorf("refused command lost its input: %q", m.input.Value())
	}
}

// TestShellEscCancels: Esc while a shell runs cancels it through the hook
// and does not interrupt the supervisor.
func TestShellEscCancels(t *testing.T) {
	m := demoState(t)
	cancels, interrupts := 0, 0
	m.OnShellCancel = func() { cancels++ }
	m.OnInterrupt = func() { interrupts++ }
	m.shellRunning = true

	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(Model)
	if cmd != nil {
		t.Errorf("esc produced a cmd: %#v", cmd())
	}
	if cancels != 1 || interrupts != 0 {
		t.Errorf("cancels=%d interrupts=%d, want 1/0", cancels, interrupts)
	}

	// Once the shell is done, Esc is the supervisor interrupt again.
	m.shellRunning = false
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("esc after done produced no cmd")
	}
	m = apply(t, m, cmd())
	if interrupts != 1 || cancels != 1 {
		t.Errorf("after done: cancels=%d interrupts=%d, want 1/1", cancels, interrupts)
	}
}

// TestShellOutputAndDone: streamed chunks land in the shell item and the
// done msg adds the status line, red on a non-zero exit.
func TestShellOutputAndDone(t *testing.T) {
	m := demoState(t)
	m.OnShellCommand = func(string) {}
	m.input.SetValue("!ls")
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	m = apply(t, m, cmd())

	m = apply(t, m,
		ShellOutputMsg{Text: "file-a\n"},
		ShellOutputMsg{Text: "file-b\n"},
		ShellDoneMsg{ExitCode: 0, Duration: 1200 * time.Millisecond},
	)
	if m.shellRunning {
		t.Error("shellRunning survived the done msg")
	}
	view := m.viewChatColumn(100, 30)
	for _, want := range []string{"$ ls", "file-a", "file-b", "exit 0 · 1.2s"} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q", want)
		}
	}

	// Non-zero exits paint the status red; killed and error are red too.
	for _, tt := range []struct {
		name string
		msg  ShellDoneMsg
		want string
	}{
		{"non-zero", ShellDoneMsg{ExitCode: 3, Duration: 300 * time.Millisecond}, "exit 3 · 0.3s"},
		{"killed", ShellDoneMsg{ExitCode: -1, Killed: true, Duration: time.Second}, "killed"},
		{"error", ShellDoneMsg{Err: "no such dir", ExitCode: -1}, "error: no such dir"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := demoState(t)
			m.OnShellCommand = func(string) {}
			m.input.SetValue("!ls")
			next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			m = next.(Model)
			m = apply(t, m, cmd(), tt.msg)
			if !strings.Contains(m.viewChatColumn(100, 30), sErr.Render(tt.want)) {
				t.Errorf("status %q not rendered red", tt.want)
			}
		})
	}
}

// TestShellOutputCapsToFortyLines: the chat shows the last 40 output lines
// with a marker for the rest.
func TestShellOutputCapsToFortyLines(t *testing.T) {
	m := demoState(t)
	m.OnShellCommand = func(string) {}
	m.input.SetValue("!seq 1 50")
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(Model)
	m = apply(t, m, cmd())
	var out strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&out, "line-%d\n", i)
	}
	m = apply(t, m, ShellOutputMsg{Text: out.String()}, ShellDoneMsg{ExitCode: 0, Duration: time.Second})

	view := m.viewChatColumn(120, 60)
	if !strings.Contains(view, "… 10 earlier lines") {
		t.Error("missing earlier-lines marker")
	}
	if !strings.Contains(view, "line-50") {
		t.Error("missing the newest line")
	}
	if !strings.Contains(view, "line-11") {
		t.Error("missing the first kept line (the 40th from the end)")
	}
	if strings.Contains(view, "line-10\n") {
		t.Error("line-10 should have been dropped")
	}
}

// TestShellDemoNote: without a hook the shell msg leaves a demo note
// instead of pretending a command ran.
func TestShellDemoNote(t *testing.T) {
	m := demoState(t)
	m = apply(t, m, ShellCommandMsg{Command: "ls"})
	if m.shellRunning {
		t.Error("demo shell left the running flag set")
	}
	found := false
	for _, it := range m.chat {
		if it.kind == "note" && strings.Contains(it.text, "demo replay — shell isn't wired") {
			found = true
		}
	}
	if !found {
		t.Error("missing demo shell note")
	}
}
