package supervisor

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/herdr"
)

// maxLineBytes bounds a single stream-json line; tool results can be large.
const maxLineBytes = 16 << 20

// Driver runs a Claude Code supervisor as a sequence of headless CLI
// invocations: one `claude -p` subprocess per user message, with context
// carried across turns via --resume <session-id>.
type Driver struct {
	// Command is the claude binary. Empty means "claude".
	Command string
	// PermissionMode is passed as --permission-mode when set. It must cover
	// unattended operation — the supervisor can never block on a prompt.
	PermissionMode string
	// AllowedTools is passed as --allowedTools (comma-joined) when set.
	AllowedTools []string
	// DisallowedTools is passed as --disallowedTools (comma-joined) when
	// set. Deny beats allow, which is the only way to carve a hole out of
	// a broad grant like Read — path patterns must use the //abs form
	// (docs/NOTES.md); a plain absolute path silently fails to match.
	DisallowedTools []string
	// SystemPrompt is passed as --append-system-prompt when set. Set it
	// before the first spawn; afterwards use SetSystemPrompt, which the
	// spawn paths read under the lock.
	SystemPrompt string
	// Model is passed as --model when set (a Claude Code worker pins its
	// model; the supervisor leaves it to the CLI's default).
	Model string
	// Dir is the subprocess working directory. Empty means inherit.
	Dir string
	// Env is appended to the (scrubbed) inherited environment.
	Env []string

	mu        sync.Mutex
	sessionID string
}

// SessionID returns the captured session id ("" before the first init
// event). Later turns resume it automatically.
func (d *Driver) SessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessionID
}

// SetSessionID pre-seeds a session to resume (e.g. after a restart).
func (d *Driver) SetSessionID(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessionID = id
}

// SetEnvVar sets key=val in Env, replacing any existing entry for key.
// Spawns already in flight keep their env; the next spawn picks it up —
// callers switching runs must do this while the stream is down, or the
// live supervisor keeps stamping the old value.
func (d *Driver) SetEnvVar(key, val string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	kv := key + "=" + val
	for i, e := range d.Env {
		if strings.HasPrefix(e, key+"=") {
			d.Env[i] = kv
			return
		}
	}
	d.Env = append(d.Env, kv)
}

// EnvVar returns the value set for key in Env ("" if unset).
func (d *Driver) EnvVar(key string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range d.Env {
		if strings.HasPrefix(e, key+"=") {
			return strings.TrimPrefix(e, key+"=")
		}
	}
	return ""
}

// SetSystemPrompt replaces the prompt for the NEXT spawn. A running
// supervisor keeps the prompt it started with: restarting it just to
// swap the prompt would throw away its prompt cache, and invariant 2
// forbids spending supervisor tokens on observability.
func (d *Driver) SetSystemPrompt(p string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.SystemPrompt = p
}

// systemPrompt snapshots SystemPrompt under the lock for a spawn.
func (d *Driver) systemPrompt() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.SystemPrompt
}

// env snapshots Env under the lock for a spawn.
func (d *Driver) env() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.Env...)
}

// Turn is one in-flight claude invocation. Read Events until it closes; the
// final event is always a TurnDoneEvent.
type Turn struct {
	Events <-chan Event

	cmd         *exec.Cmd
	interrupted chan struct{}
	done        chan struct{} // closed when the subprocess has exited
	once        sync.Once
}

// PID returns the subprocess pid (0 if not started).
func (t *Turn) PID() int {
	if t.cmd.Process == nil {
		return 0
	}
	return t.cmd.Process.Pid
}

// Interrupt sends SIGINT (esc-to-interrupt): the CLI ends the current turn
// but the session remains resumable.
func (t *Turn) Interrupt() {
	t.once.Do(func() {
		close(t.interrupted)
		if t.cmd.Process != nil {
			_ = t.cmd.Process.Signal(syscall.SIGINT)
		}
	})
}

// scrubEnv returns env without ANTHROPIC_API_KEY or ANTHROPIC_AUTH_TOKEN.
// Subscription auth only (invariant 1): both would take precedence over the
// claude.ai subscription login and start billing real dollars — the API key
// directly, the auth token as the bearer credential Claude Code sends in its
// place. Other ANTHROPIC_* vars (ANTHROPIC_BASE_URL, …) stay: they point the
// CLI at an endpoint, they are not credentials. herdr's pane context goes too
// (see herdr.StripEnv): the headless supervisor must not register itself as
// the pane's claude.
func scrubEnv(env []string) []string {
	env = herdr.StripEnv(env)
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") || strings.HasPrefix(kv, "ANTHROPIC_AUTH_TOKEN=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Start begins a turn with the given user prompt.
func (d *Driver) Start(prompt string) (*Turn, error) {
	bin := d.Command
	if bin == "" {
		bin = "claude"
	}
	args := []string{"-p", prompt,
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
	}
	if sid := d.SessionID(); sid != "" {
		args = append(args, "--resume", sid)
	}
	if d.Model != "" {
		args = append(args, "--model", d.Model)
	}
	if d.PermissionMode != "" {
		args = append(args, "--permission-mode", d.PermissionMode)
	}
	if len(d.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(d.AllowedTools, ","))
	}
	if len(d.DisallowedTools) > 0 {
		args = append(args, "--disallowedTools", strings.Join(d.DisallowedTools, ","))
	}
	if sp := d.systemPrompt(); sp != "" {
		args = append(args, "--append-system-prompt", sp)
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = d.Dir
	cmd.Env = append(scrubEnv(os.Environ()), d.env()...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("piping claude stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawning %s: %w", bin, err)
	}

	events := make(chan Event, 64)
	t := &Turn{Events: events, cmd: cmd, interrupted: make(chan struct{}), done: make(chan struct{})}

	go func() {
		defer close(events)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), maxLineBytes)
		for sc.Scan() {
			line := sc.Bytes()
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			ev, _ := ParseLine(line)
			if ev == nil {
				continue
			}
			if init, ok := ev.(InitEvent); ok && init.SessionID != "" {
				d.SetSessionID(init.SessionID)
			}
			events <- ev
		}
		scanErr := sc.Err()
		exitErr := cmd.Wait()
		close(t.done)
		interrupted := false
		select {
		case <-t.interrupted:
			interrupted = true
			exitErr = nil // an interrupt is a requested stop, not a failure
		default:
		}
		if exitErr == nil && scanErr != nil {
			exitErr = fmt.Errorf("reading claude stdout: %w", scanErr)
		}
		events <- TurnDoneEvent{ExitErr: exitErr, Stderr: stderr.String(), Interrupted: interrupted}
	}()

	return t, nil
}

// Shutdown terminates an in-flight turn gracefully (SIGTERM); the session
// stays resumable via SessionID. Like Interrupt, a shutdown is a requested
// stop — the TurnDoneEvent reports Interrupted, not an error.
func (t *Turn) Shutdown(grace time.Duration) {
	if t.cmd.Process == nil {
		return
	}
	t.once.Do(func() { close(t.interrupted) })
	_ = t.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-t.done:
	case <-time.After(grace):
		_ = t.cmd.Process.Kill()
	}
}
