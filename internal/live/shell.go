package live

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/joshgriffith1124/strawboss/internal/ui"
)

// Claude-Code-style "!cmd" bash mode: the operator runs one shell command
// in the project directory from the chat input. The UI never starts the
// process; this orchestrator owns it, streams combined stdout+stderr to
// the chat, and attaches a capped transcript to the NEXT prompt — so the
// supervisor sees what the operator ran without spending tokens on the
// command itself until a prompt is sent.

const (
	// shellTimeout bounds one "!cmd"; a wedged command must not hold the
	// "one shell command at a time" slot forever.
	shellTimeout = 10 * time.Minute
	// shellNoteCap bounds the output quoted into one prompt note, keeping
	// the head (the command's beginning) and the tail (its result).
	shellNoteCap  = 4096
	shellNoteHead = 1024
	shellNoteTail = 3072
	// shellNotesCap bounds all notes accumulated before the next prompt;
	// the oldest whole note is dropped first.
	shellNotesCap = 16384
)

// OnShellCommand runs one "!cmd" in the project directory (ui hook).
func (o *Orchestrator) OnShellCommand(cmd string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return
	}
	o.mu.Lock()
	if o.shellRunning {
		o.mu.Unlock()
		// The UI normally refuses a second command; this covers a replay
		// or a hook path that did not.
		o.emitAsync(ui.ToastMsg{Text: "a shell command is already running"})
		return
	}
	base := o.runCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, shellTimeout)
	o.shellRunning = true
	o.shellCancel = cancel
	o.mu.Unlock()
	go o.runShell(ctx, cmd, cancel)
}

// OnShellCancel stops the running "!cmd" (ui hook, Esc), killing the whole
// process group so children spawned by the command die too.
func (o *Orchestrator) OnShellCancel() {
	o.mu.Lock()
	cancel, running := o.shellCancel, o.shellRunning
	o.mu.Unlock()
	if running && cancel != nil {
		cancel()
	}
}

// runShell executes sh -c cmd in its own process group and streams its
// combined output. A cancel or the timeout SIGKILLs the group.
func (o *Orchestrator) runShell(ctx context.Context, cmdStr string, cancel context.CancelFunc) {
	defer cancel()
	start := time.Now()

	cmd := exec.Command("sh", "-c", cmdStr)
	cmd.Dir = o.repoDir()
	// Own process group: killing -pid reaches children the command
	// spawned (`sleep 60 & wait`).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second

	pr, pw, err := os.Pipe()
	if err != nil {
		o.finishShell(cmdStr, "", -1, err.Error(), false, time.Since(start))
		return
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		o.finishShell(cmdStr, "", -1, err.Error(), false, time.Since(start))
		return
	}
	pid := cmd.Process.Pid
	pw.Close() // the child holds its own descriptor; the reader needs EOF

	var out boundedOutput
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer pr.Close()
		r := bufio.NewReaderSize(pr, 64*1024)
		for {
			line, rerr := r.ReadString('\n')
			if line != "" {
				out.add(line)
				o.emit(ctx, ui.ShellOutputMsg{Text: line})
			}
			if rerr != nil {
				if rerr != io.EOF {
					o.emit(ctx, ui.ShellOutputMsg{Text: "shell read: " + rerr.Error() + "\n"})
				}
				return
			}
		}
	}()

	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	var werr error
	select {
	case werr = <-waitErr:
	case <-ctx.Done():
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		werr = <-waitErr
	}
	// A background child can keep the write end open past Wait; don't let
	// it wedge the shell slot forever.
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		pr.Close()
		<-readDone
	}

	exitCode, killed := shellExit(werr, ctx.Err())
	errText := ""
	if werr != nil && !killed {
		if _, ok := werr.(*exec.ExitError); !ok {
			errText = werr.Error()
		}
	}
	o.finishShell(cmdStr, out.String(), exitCode, errText, killed, time.Since(start))
}

// shellExit turns a Wait error into an exit code, and reports a cancel or
// timeout as killed (the UI shows "killed", not a signal number).
func shellExit(err error, ctxErr error) (code int, killed bool) {
	if ctxErr != nil {
		return -1, true
	}
	if err == nil {
		return 0, false
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return 128 + int(ws.Signal()), true
			}
			return ws.ExitStatus(), false
		}
	}
	return -1, false
}

// finishShell emits the terminal msg and stores the pending prompt note.
// The emit uses a time-bounded context so a canceled run's final msg still
// reaches the UI.
func (o *Orchestrator) finishShell(cmdStr, output string, exitCode int, errText string, killed bool, dur time.Duration) {
	o.mu.Lock()
	o.shellRunning = false
	o.shellCancel = nil
	exit := fmt.Sprintf("%d", exitCode)
	if killed {
		exit = "killed"
	}
	note := fmt.Sprintf("[the user ran a shell command in the project directory]\n$ %s\n%s\n[exit %s]",
		cmdStr, capShellOutput(output), exit)
	if errText != "" {
		note += "\nerror: " + errText
	}
	o.shellNotes = append(o.shellNotes, note)
	for len(o.shellNotes) > 1 && shellNotesLen(o.shellNotes) > shellNotesCap {
		o.shellNotes = o.shellNotes[1:]
	}
	o.mu.Unlock()

	fctx, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	o.emit(fctx, ui.ShellDoneMsg{ExitCode: exitCode, Err: errText, Duration: dur, Killed: killed})
}

// capShellOutput bounds one command's quoted output at shellNoteCap bytes,
// keeping the first and last parts with a marker for what was dropped and
// never splitting a UTF-8 rune.
func capShellOutput(s string) string {
	if len(s) <= shellNoteCap {
		return s
	}
	headEnd := shellNoteHead
	for headEnd > 0 && !utf8.RuneStart(s[headEnd]) {
		headEnd--
	}
	tailStart := len(s) - shellNoteTail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	head, tail := s[:headEnd], s[tailStart:]
	omitted := len(s) - len(head) - len(tail)
	return head + fmt.Sprintf("… [%d bytes omitted] …", omitted) + tail
}

// boundedOutput collects a command's output keeping only what the note can
// quote — the first shellNoteHead and last shellNoteTail bytes — so a
// chatty command (`yes`) cannot grow memory until the timeout.
type boundedOutput struct {
	head, tail []byte
	total      int
}

func (b *boundedOutput) add(s string) {
	b.total += len(s)
	if room := shellNoteHead - len(b.head); room > 0 {
		n := min(room, len(s))
		b.head = append(b.head, s[:n]...)
		s = s[n:]
	}
	b.tail = append(b.tail, s...)
	if over := len(b.tail) - shellNoteTail; over > 0 {
		b.tail = append(b.tail[:0], b.tail[over:]...)
	}
}

// String is the output as capShellOutput would quote it: whole when
// nothing was dropped, else head + omitted marker + tail, cut on rune
// boundaries.
func (b *boundedOutput) String() string {
	if b.total == len(b.head)+len(b.tail) {
		return capShellOutput(string(b.head) + string(b.tail))
	}
	head, tail := string(b.head), string(b.tail)
	if i := len(head) - 1; i >= 0 {
		for i > 0 && !utf8.RuneStart(head[i]) {
			i--
		}
		if !utf8.FullRuneInString(head[i:]) {
			head = head[:i]
		}
	}
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	omitted := b.total - len(head) - len(tail)
	return head + fmt.Sprintf("… [%d bytes omitted] …", omitted) + tail
}

func shellNotesLen(notes []string) int {
	n := 0
	for _, s := range notes {
		n += len(s)
	}
	return n
}
