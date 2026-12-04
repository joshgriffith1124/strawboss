package live

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/joshgriffith1124/strawboss/internal/supervisor"
	"github.com/joshgriffith1124/strawboss/internal/ui"
)

// newShellOrchestrator builds an orchestrator with a project dir and a
// live shell run context (Run() is not needed for shell tests).
func newShellOrchestrator(t *testing.T) *Orchestrator {
	t.Helper()
	o := New(&supervisor.Driver{Dir: t.TempDir()}, nil, t.TempDir())
	o.runCtx = context.Background()
	t.Cleanup(o.OnShellCancel)
	return o
}

// shellRun runs one command and drains the feed until ShellDoneMsg,
// returning the concatenated output chunks and the done msg.
func shellRun(t *testing.T, o *Orchestrator, cmd string) (string, ui.ShellDoneMsg) {
	t.Helper()
	o.OnShellCommand(cmd)
	msgs := drainUntil(t, o.Feed(), 10*time.Second, func(m tea.Msg) bool {
		_, done := m.(ui.ShellDoneMsg)
		return done
	})
	var out strings.Builder
	var done ui.ShellDoneMsg
	for _, m := range msgs {
		switch v := m.(type) {
		case ui.ShellOutputMsg:
			out.WriteString(v.Text)
		case ui.ShellDoneMsg:
			done = v
		}
	}
	return out.String(), done
}

// TestShellOutputStreams: combined stdout+stderr streams as chunks and the
// done msg carries the real exit code; running a command never starts a
// supervisor turn on its own.
func TestShellOutputStreams(t *testing.T) {
	o := newShellOrchestrator(t)
	out, done := shellRun(t, o, `printf 'one\n'; printf 'two\n' >&2; exit 3`)
	if !strings.Contains(out, "one\n") || !strings.Contains(out, "two\n") {
		t.Errorf("streamed output = %q, want both stdout and stderr", out)
	}
	if done.ExitCode != 3 || done.Killed || done.Err != "" {
		t.Errorf("done = %+v, want exit 3", done)
	}
	if done.Duration <= 0 {
		t.Errorf("duration = %v", done.Duration)
	}
	// No prompt was queued just because the command ran.
	select {
	case p := <-o.prompts:
		t.Errorf("shell command queued a prompt: %+v", p)
	default:
	}
}

// TestShellOutputNotePrependedOnce: the next prompt carries the command
// and its output, and only that prompt gets it.
func TestShellOutputNotePrependedOnce(t *testing.T) {
	o := newShellOrchestrator(t)
	out, done := shellRun(t, o, `printf 'hello\n'`)
	if done.ExitCode != 0 || !strings.Contains(out, "hello") {
		t.Fatalf("run = %q, %+v", out, done)
	}

	o.OnPrompt("next prompt", nil)
	p := <-o.prompts
	for _, want := range []string{
		"[the user ran a shell command in the project directory]",
		"$ printf",
		"hello",
		"[exit 0]",
		"\n\nnext prompt",
	} {
		if !strings.Contains(p.text, want) {
			t.Errorf("prompt missing %q:\n%s", want, p.text)
		}
	}
	o.OnPrompt("again", nil)
	p2 := <-o.prompts
	if p2.text != "again" {
		t.Errorf("second prompt = %q, want no note", p2.text)
	}
}

// TestShellNoteCap: a long output is quoted head+tail with a marker, never
// splitting a rune — and a 6000-byte line still produces valid UTF-8.
func TestShellNoteCap(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"ascii", strings.Repeat("a", 6000)},
		{"multibyte", strings.Repeat("é", 3000)},
		{"mixed near boundary", strings.Repeat("x", 1021) + "é" + strings.Repeat("y", 6000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := capShellOutput(tt.in)
			if !utf8.ValidString(got) {
				t.Fatalf("capped output is invalid UTF-8")
			}
			if !strings.Contains(got, "bytes omitted") {
				t.Fatalf("capped output has no omission marker: %q", got)
			}
			if len(got) <= shellNoteCap {
				t.Errorf("capped output = %d bytes, want the marker to extend the 4096-byte body", len(got))
			}
			// The head is the first 1024 bytes, the tail the last 3072,
			// with the marker inserted between them.
			i := strings.Index(got, "… [")
			if i < 0 {
				t.Fatalf("no marker: %q", got)
			}
			head, rest := got[:i], got[i:]
			j := strings.Index(rest, "] …")
			if j < 0 {
				t.Fatalf("malformed marker: %q", rest)
			}
			tail := rest[j+len("] …"):]
			if len(head) != shellNoteHead {
				t.Errorf("head = %d bytes, want %d", len(head), shellNoteHead)
			}
			if len(tail) != shellNoteTail {
				t.Errorf("tail = %d bytes, want %d", len(tail), shellNoteTail)
			}
			if !strings.HasPrefix(got, tt.in[:shellNoteHead]) {
				t.Error("head is not the input's first 1024 bytes")
			}
			if !strings.HasSuffix(got, tt.in[len(tt.in)-shellNoteTail:]) {
				t.Error("tail is not the input's last 3072 bytes")
			}
		})
	}
}

// TestBoundedOutput: chunked output accumulates to exactly what
// capShellOutput would quote — whole under the cap, head+marker+tail over
// it, cut on rune boundaries — and memory stays bounded.
func TestBoundedOutput(t *testing.T) {
	feedChunks := func(b *boundedOutput, s string, chunk int) {
		for i := 0; i < len(s); i += chunk {
			b.add(s[i:min(i+chunk, len(s))])
		}
	}
	tests := []struct {
		name string
		in   string
	}{
		{"10 bytes", strings.Repeat("a", 10)},
		{"exactly 4096 bytes", strings.Repeat("a", shellNoteCap)},
		{"20000 bytes", strings.Repeat("a", 20000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b boundedOutput
			feedChunks(&b, tt.in, 3)
			if got, want := b.String(), capShellOutput(tt.in); got != want {
				t.Errorf("String() differs from capShellOutput(input): got %d bytes, want %d bytes", len(got), len(want))
			}
		})
	}
	t.Run("multibyte runes", func(t *testing.T) {
		var b boundedOutput
		in := strings.Repeat("€", 6666) // 19998 bytes of whole '€' runes
		feedChunks(&b, in, 4096)
		got := b.String()
		if !utf8.ValidString(got) {
			t.Fatal("String() is not valid UTF-8")
		}
		if !strings.Contains(got, "bytes omitted") {
			t.Fatalf("String() has no omission marker: %q", got)
		}
	})
	t.Run("memory bound", func(t *testing.T) {
		var b boundedOutput
		chunk := strings.Repeat("x", 64*1024)
		for i := 0; i < 80; i++ { // 5 MB
			b.add(chunk)
		}
		if n := len(b.head) + len(b.tail); n > shellNoteHead+shellNoteTail {
			t.Errorf("head+tail = %d bytes after 5 MB, want <= %d", n, shellNoteHead+shellNoteTail)
		}
	})
}

// TestShellCancelKillsGroup: Esc's cancel kills the command AND a child it
// spawned (`sleep 60 & wait`) within a few seconds.
func TestShellCancelKillsGroup(t *testing.T) {
	o := newShellOrchestrator(t)
	dir := o.Driver.Dir
	pidFile := filepath.Join(dir, "pids")
	cmd := fmt.Sprintf("echo $$ > %q; sleep 60 & echo $! >> %q; wait", pidFile, pidFile)
	o.OnShellCommand(cmd)

	// Wait until the shell and its child both exist.
	var pids []int
	deadline := time.Now().Add(5 * time.Second)
	for len(pids) < 2 && time.Now().Before(deadline) {
		b, err := os.ReadFile(pidFile)
		if err == nil {
			pids = pids[:0]
			for _, f := range strings.Fields(string(b)) {
				var pid int
				fmt.Sscanf(f, "%d", &pid)
				if pid > 0 {
					pids = append(pids, pid)
				}
			}
		}
		if len(pids) < 2 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if len(pids) != 2 {
		t.Fatalf("pids = %v, want the shell and its child", pids)
	}

	o.OnShellCancel()
	_, done := drainOnlyDone(t, o.Feed(), 5*time.Second)
	if !done.Killed {
		t.Errorf("done = %+v, want killed", done)
	}
	for _, pid := range pids {
		goneWithin(t, pid, 5*time.Second)
	}
}

// drainOnlyDone reads until a ShellDoneMsg (output chunks are ignored).
func drainOnlyDone(t *testing.T, feed <-chan tea.Msg, timeout time.Duration) (string, ui.ShellDoneMsg) {
	t.Helper()
	var out strings.Builder
	deadline := time.After(timeout)
	for {
		select {
		case m := <-feed:
			switch v := m.(type) {
			case ui.ShellOutputMsg:
				out.WriteString(v.Text)
			case ui.ShellDoneMsg:
				return out.String(), v
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ShellDoneMsg: %q", out.String())
		}
	}
}

// goneWithin polls kill(pid, 0) until the process is gone.
func goneWithin(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("process %d still alive after %v", pid, timeout)
}

// TestNewSessionClearsShellNotes: /new drops command notes accumulated for
// the abandoned conversation; the fresh prompt carries none.
func TestNewSessionClearsShellNotes(t *testing.T) {
	o := newShellOrchestrator(t)
	o.mu.Lock()
	o.shellNotes = []string{"[the user ran a shell command in the project directory]\n$ ls\n[exit 0]"}
	o.mu.Unlock()

	o.NewSession()
	o.mu.Lock()
	n := len(o.shellNotes)
	o.mu.Unlock()
	if n != 0 {
		t.Fatalf("shell notes = %d after /new", n)
	}

	o.OnPrompt("fresh prompt", nil)
	if p := <-o.prompts; p.text != "fresh prompt" {
		t.Errorf("prompt = %q, want no stale shell note", p.text)
	}
}

// TestShellNotesOverallCap: many commands accumulate in order under the
// 16384-byte cap, dropping the oldest whole notes first.
func TestShellNotesOverallCap(t *testing.T) {
	o := newShellOrchestrator(t)
	for i := 0; i < 10; i++ {
		o.mu.Lock()
		o.shellNotes = append(o.shellNotes, fmt.Sprintf("note-%d %s", i, strings.Repeat("z", 3000)))
		for len(o.shellNotes) > 1 && shellNotesLen(o.shellNotes) > shellNotesCap {
			o.shellNotes = o.shellNotes[1:]
		}
		o.mu.Unlock()
	}
	o.OnPrompt("p", nil)
	text := (<-o.prompts).text
	if len(text) > shellNotesCap+len("\n\np") {
		t.Errorf("notes over cap: %d bytes", len(text))
	}
	if !strings.Contains(text, "note-9") {
		t.Error("newest note dropped")
	}
	if strings.Contains(text, "note-0") {
		t.Error("oldest note kept past the cap")
	}
}

// TestShellNotesSkipSlashPrompt: a slash command like /compact keeps the
// pending shell notes for the prompt after it; the next real prompt
// consumes them.
func TestShellNotesSkipSlashPrompt(t *testing.T) {
	o := newShellOrchestrator(t)
	o.mu.Lock()
	o.shellNotes = []string{"[the user ran a shell command in the project directory]\n$ ls\n[exit 0]"}
	o.mu.Unlock()

	o.OnPrompt("/compact", nil)
	if p := <-o.prompts; p.text != "/compact" {
		t.Errorf("slash prompt = %q, want it passed through unmodified", p.text)
	}
	o.mu.Lock()
	pending := len(o.shellNotes)
	o.mu.Unlock()
	if pending == 0 {
		t.Fatal("slash prompt consumed the pending shell notes")
	}

	o.OnPrompt("hello", nil)
	p := <-o.prompts
	if !strings.Contains(p.text, "[exit 0]") || !strings.Contains(p.text, "hello") {
		t.Errorf("prompt = %q, want the shell note prepended to the prompt", p.text)
	}
	o.mu.Lock()
	pending = len(o.shellNotes)
	o.mu.Unlock()
	if pending != 0 {
		t.Errorf("shell notes = %d after a real prompt, want 0", pending)
	}
}
