package dshacp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/config"
	"github.com/joshgriffith1124/strawboss/internal/harness"
)

// fakeBin writes a shell script speaking just enough ACP: initialize and
// session/new replies, then a mode-dependent prompt outcome. mode:
// "done" (update chunk + end_turn, copies the fixture session log),
// "hang" (no prompt reply; cancel settles it), "rpcerr", "empty"
// (end_turn with no chunks and no session log).
func fakeBin(t *testing.T, mode string) string {
	t.Helper()
	dir := t.TempDir()
	copyLog := ""
	if mode == "done" {
		copyLog = fmt.Sprintf("mkdir -p \"$STRAWBOSS_DSH_SESSIONS/proj/%s\"\ncp %q \"$STRAWBOSS_DSH_SESSIONS/proj/%s/session.jsonl\"\n",
			fixtureSession, fixturePath(t), fixtureSession)
	}
	prompt := ""
	switch mode {
	case "done":
		// A step preamble under its own messageId, then the final answer
		// in two chunks: only the last message is the summary.
		prompt = `echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + fixtureSession + `","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"type":"text","text":"I will write the file first."}}}}'
      echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + fixtureSession + `","update":{"sessionUpdate":"agent_message_chunk","messageId":"m2","content":{"type":"text","text":"Created dsh-spike.txt "}}}}'
      echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + fixtureSession + `","update":{"sessionUpdate":"agent_message_chunk","messageId":"m2","content":{"type":"text","text":"with the expected content."}}}}'
      echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}'`
	case "hang":
		prompt = `:`
	case "rpcerr":
		prompt = `echo '{"jsonrpc":"2.0","id":3,"error":{"code":-32000,"message":"model route exploded"}}'`
	case "empty":
		prompt = `echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}'`
	}
	script := `#!/bin/sh
` + copyLog + `while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{}}}';;
    *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"` + fixtureSession + `"}}';;
    *'"session/prompt"'*) ` + prompt + `;;
    *'"session/cancel"'*) echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}';;
  esac
done
`
	bin := filepath.Join(dir, "dsh-acp-demo")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func testHarness(t *testing.T, mode string) *Harness {
	t.Helper()
	state := t.TempDir()
	cfg := filepath.Join(state, "cordis.yml")
	if err := os.WriteFile(cfg, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := New(t.TempDir(), state)
	h.Bin = fakeBin(t, mode)
	h.Config = cfg
	h.BootTimeout = 10 * time.Second
	return h
}

func mc() config.ModelConfig {
	return config.ModelConfig{Name: "ds", Endpoint: "http://fake:1/v1", Model: "fake-model", Harness: "dsh"}
}

func TestSpawnResultDone(t *testing.T) {
	h := testHarness(t, "done")
	ctx := context.Background()
	wid, err := h.Spawn(ctx, "do the thing", mc())
	if err != nil {
		t.Fatal(err)
	}
	if wid != fixtureSession {
		t.Errorf("worker id = %q", wid)
	}
	if pid := h.PID(wid); pid <= 0 {
		t.Errorf("pid = %d", pid)
	}
	res, err := h.Result(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != harness.StatusDone {
		t.Errorf("status = %s (%s)", res.Status, res.Summary)
	}
	if res.Summary != "Created dsh-spike.txt with the expected content." {
		t.Errorf("summary = %q", res.Summary)
	}
	if res.LogPath == "" {
		t.Fatal("no log path")
	}
	if _, err := os.Stat(res.LogPath); err != nil {
		t.Errorf("log missing: %v", err)
	}
	u, err := h.Usage(ctx, wid)
	if err != nil || u.InputTokens != 1900 || u.OutputTokens != 52 {
		t.Errorf("usage = %+v err %v", u, err)
	}
}

func TestStatusTransitions(t *testing.T) {
	h := testHarness(t, "done")
	wid, err := h.Spawn(context.Background(), "task", mc())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Result(context.Background(), wid); err != nil {
		t.Fatal(err)
	}
	st, err := h.Status(context.Background(), wid)
	if err != nil || st != harness.StatusDone {
		t.Errorf("status = %s err %v", st, err)
	}
}

func TestResultAbortedOnCtxCancel(t *testing.T) {
	h := testHarness(t, "hang")
	wid, err := h.Spawn(context.Background(), "task", mc())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res, err := h.Result(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != harness.StatusFailed || !strings.Contains(res.Summary, "aborted") {
		t.Errorf("res = %+v", res)
	}
}

func TestPromptRPCErrorFails(t *testing.T) {
	h := testHarness(t, "rpcerr")
	wid, err := h.Spawn(context.Background(), "task", mc())
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.Result(context.Background(), wid)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != harness.StatusFailed || !strings.Contains(res.Summary, "model route exploded") {
		t.Errorf("res = %+v", res)
	}
}

// A clean end_turn with no committed text and no transcript is the
// output-budget signature — must FAIL with advice, never report done
// (docs/NOTES.md retry-loop incident).
func TestEmptyAnswerFailsWithAdvice(t *testing.T) {
	h := testHarness(t, "empty")
	wid, err := h.Spawn(context.Background(), "task", mc())
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.Result(context.Background(), wid)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != harness.StatusFailed || !strings.Contains(res.Summary, "Do NOT retry") {
		t.Errorf("res = %+v", res)
	}
}

func TestSpawnMissingBinExplains(t *testing.T) {
	h := testHarness(t, "done")
	h.Bin = filepath.Join(t.TempDir(), "nope")
	if _, err := h.Spawn(context.Background(), "task", mc()); err == nil ||
		!strings.Contains(err.Error(), "dsh launcher not found") {
		t.Errorf("err = %v", err)
	}
}

// TestToolsModeReachesSubprocess: models.toml tools_mode flows to the dsh
// subprocess env, where the patch overlay reads it — the 0.1 name "code"
// mapped onto dsh 0.2's "ptc". The launcher gets the profile, the patch,
// and the never-block / no-telemetry env.
func TestToolsModeReachesSubprocess(t *testing.T) {
	h := testHarness(t, "done")
	envDump := filepath.Join(t.TempDir(), "env")
	script := `#!/bin/sh
echo "$STRAWBOSS_DSH_TOOLS_MODE" > ` + envDump + `
echo "$* $DSH_PERMISSION_MODE $DSH_TELEMETRY_MODE" >> ` + envDump + `
while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}';;
    *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"ses_mode"}}';;
    *'"session/prompt"'*) echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}';;
  esac
done
`
	if err := os.WriteFile(h.Bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := mc()
	m.ToolsMode = "code"
	wid, err := h.Spawn(context.Background(), "task", m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Result(context.Background(), wid); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(envDump)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if err != nil || len(lines) != 2 || lines[0] != "ptc" {
		t.Fatalf("subprocess saw tools mode %q err %v", got, err)
	}
	if want := "--profile acp --patch " + h.Config + " danger-full-access DISABLED"; lines[1] != want {
		t.Errorf("launcher args/env = %q, want %q", lines[1], want)
	}
}

// TestParallelSpawnsGetIsolatedSessionRoots: concurrent dsh workers must
// not share a persistence root — the acp app's derived session-query.db
// (SQLite) at that root is single-writer, and sharing it killed 3 of 4
// parallel workers live ("database is locked").
func TestParallelSpawnsGetIsolatedSessionRoots(t *testing.T) {
	dumpDir := t.TempDir()
	script := `#!/bin/sh
echo "$STRAWBOSS_DSH_SESSIONS" > ` + dumpDir + `/root-$$
while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}';;
    *'"session/new"'*) echo "{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"ses-$$\"}}";;
    *'"session/prompt"'*) echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}';;
  esac
done
`
	roots := map[string]bool{}
	for i := 0; i < 2; i++ {
		h := testHarness(t, "empty")
		if err := os.WriteFile(h.Bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		wid, err := h.Spawn(context.Background(), "task", mc())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Result(context.Background(), wid); err != nil {
			t.Fatal(err)
		}
	}
	dumps, err := filepath.Glob(filepath.Join(dumpDir, "root-*"))
	if err != nil || len(dumps) != 2 {
		t.Fatalf("dumps = %v err %v", dumps, err)
	}
	for _, d := range dumps {
		b, err := os.ReadFile(d)
		if err != nil {
			t.Fatal(err)
		}
		roots[strings.TrimSpace(string(b))] = true
	}
	if len(roots) != 2 {
		t.Errorf("workers shared a persistence root: %v", roots)
	}
}

// TestLoopWatchdogAborts: a worker repeating the same tool call past the
// threshold is aborted with loop advice instead of burning the timeout.
func TestLoopWatchdogAborts(t *testing.T) {
	h := testHarness(t, "hang")
	h.LoopThreshold = 5
	// The fake writes a session log full of one repeated tool call, then
	// the prompt hangs; only the watchdog can end this.
	toolLine := `{"type":"tool/call","seq":9,"time":1,"data":{"turn":1,"step":1,"callId":"c","name":"bash","arguments":"{\"command\":\"npm test\"}"}}`
	logDir := filepath.Join(t.TempDir(), "seed")
	_ = logDir
	script := `#!/bin/sh
mkdir -p "$STRAWBOSS_DSH_SESSIONS/proj/` + fixtureSession + `"
for i in 1 2 3 4 5 6 7; do echo '` + toolLine + `' >> "$STRAWBOSS_DSH_SESSIONS/proj/` + fixtureSession + `/session.jsonl"; done
while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}';;
    *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"` + fixtureSession + `"}}';;
    *'"session/cancel"'*) echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}';;
  esac
done
`
	if err := os.WriteFile(h.Bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	wid, err := h.Spawn(context.Background(), "task", mc())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := h.Result(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != harness.StatusFailed || !strings.Contains(res.Summary, "looping") ||
		!strings.Contains(res.Summary, "npm test") {
		t.Fatalf("res = %+v", res)
	}
	if ctx.Err() != nil {
		t.Fatal("watchdog did not fire before the deadline")
	}
}

// ensureConfig writes the embedded overlay into a missing profile dir
// (dsh fills in the rest on boot), keeps a user-edited one, and refuses a
// stale dsh 0.1 profile with advice instead of a boot-time loader error.
func TestEnsureConfigProfiles(t *testing.T) {
	h := &Harness{ProfileDir: filepath.Join(t.TempDir(), "profiles", "acp")}
	path, err := h.ensureConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(patchTemplate) {
		t.Errorf("overlay not written to %s", path)
	}
	if err := os.WriteFile(path, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ensureConfig(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "[]\n" {
		t.Error("user-edited overlay was overwritten")
	}

	old := `{"dependencies":{"@deepseek-ai/dsh-acp-demo":"0.1.1-rc.2"}}`
	if err := os.WriteFile(filepath.Join(h.ProfileDir, "package.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ensureConfig(); err == nil || !strings.Contains(err.Error(), "move it aside") {
		t.Errorf("stale profile: err = %v", err)
	}
}
