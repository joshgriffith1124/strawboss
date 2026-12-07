package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/config"
	"github.com/joshgriffith1124/strawboss/internal/live"
	"github.com/joshgriffith1124/strawboss/internal/registry"
	"github.com/joshgriffith1124/strawboss/internal/slots"
)

// fakeOpencode serves the minimal API surface delegate exercises. mode
// selects the worker outcome: "done", "failed", or "hang" (never finishes).
type fakeOpencode struct {
	mode       string
	aborts     atomic.Int32
	created    atomic.Int32
	lastPrompt atomic.Value // raw prompt_async request body
}

const testSID = "ses_delegate_test_1"

func (f *fakeOpencode) handler() http.Handler {
	assistant := func(sid, errField string) string {
		return fmt.Sprintf(`{
			"info":{"id":"msg_2","sessionID":%[1]q,"role":"assistant","time":{"created":1,"completed":2}%[2]s},
			"parts":[{"type":"text","text":"summary: did the thing"}]
		}`, sid, errField)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/session", func(w http.ResponseWriter, r *http.Request) {
		n := f.created.Add(1)
		fmt.Fprintf(w, `{"data":{"id":"ses_delegate_test_%d"}}`, n)
	})
	mux.HandleFunc("POST /session/{sid}/prompt_async", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.lastPrompt.Store(string(body))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /session/{sid}/abort", func(w http.ResponseWriter, r *http.Request) {
		f.aborts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /session/status", func(w http.ResponseWriter, r *http.Request) {
		if f.mode == "hang" {
			fmt.Fprintf(w, `{"ses_delegate_test_1":{"type":"busy"},"ses_delegate_test_2":{"type":"busy"}}`)
			return
		}
		w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /session/{sid}/message", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("sid")
		errField := ""
		if f.mode == "failed" {
			errField = `,"error":{"name":"UnknownError","data":{"message":"it broke"}}`
		}
		w.Write([]byte(`[{"info":{"id":"msg_1","sessionID":"` + sid + `","role":"user","time":{"created":1}},"parts":[{"type":"text","text":"the task"}]},` + assistant(sid, errField) + `]`))
	})
	mux.HandleFunc("GET /api/session/{sid}", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"id":"` + r.PathValue("sid") + `","tokens":{"input":500,"output":90,"reasoning":0,"cache":{"read":1500,"write":0}}}}`))
	})
	return mux
}

// setup writes a models.toml pointing at the fake server and returns
// delegate args plus the state dir.
func setup(t *testing.T, f *fakeOpencode) (stateDir string, baseArgs []string) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	stateDir = t.TempDir()
	models := filepath.Join(stateDir, "models.toml")
	toml := "[models.qwen-coder]\nendpoint = \"" + srv.URL + "\"\nmodel = \"spark-a/qwen3.8-27b\"\n"
	if err := os.WriteFile(models, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	return stateDir, []string{"--state-dir", stateDir, "--dir", t.TempDir(), "--model", "qwen-coder"}
}

func TestDelegateDone(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setup(t, f)
	t.Setenv("STRAWBOSS_RUN", "run-env")

	var out strings.Builder
	err := runDelegate(append(args, "--task", "build the thing"), &out)
	if err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}

	got := out.String()
	if !strings.HasPrefix(got, "w1 done ") {
		t.Errorf("output = %q", got)
	}
	if !strings.Contains(got, "summary: did the thing") {
		t.Errorf("output missing summary: %q", got)
	}
	logPath := filepath.Join(stateDir, "logs", testSID+".jsonl")
	if !strings.Contains(got, logPath) {
		t.Errorf("output missing log path %s: %q", logPath, got)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("transcript log: %v", err)
	}

	reg := &registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}
	events, err := reg.Load()
	if err != nil {
		t.Fatal(err)
	}
	workers := registry.Reduce(events)
	if len(workers) != 1 {
		t.Fatalf("workers = %+v", workers)
	}
	w := workers[0]
	if w.ID != "w1" || w.Status != "done" || w.Session != testSID {
		t.Errorf("worker = %+v", w)
	}
	for _, ev := range events {
		if ev.Run != "run-env" {
			t.Errorf("event run = %q, want run-env (from $STRAWBOSS_RUN)", ev.Run)
		}
	}
	if w.Task != "build the thing" || w.Model != "qwen-coder" {
		t.Errorf("worker = %+v", w)
	}
	// fake session: input 500, cache read 1500, output 90 — fresh and
	// cache recorded separately.
	if w.InputTokens != 500 || w.CacheReadTokens != 1500 || w.OutputTokens != 90 {
		t.Errorf("tokens = %d/%d/%d", w.InputTokens, w.CacheReadTokens, w.OutputTokens)
	}
}

func TestDelegateFailedWorker(t *testing.T) {
	f := &fakeOpencode{mode: "failed"}
	stateDir, args := setup(t, f)

	var out strings.Builder
	err := runDelegate(append(args, "--task", "break the thing"), &out)
	if err == nil {
		t.Fatal("want error for failed worker")
	}
	if !strings.Contains(err.Error(), "1 of 1 workers failed") {
		t.Errorf("err = %v", err)
	}
	// The terse result still prints — the supervisor needs it either way.
	got := out.String()
	if !strings.HasPrefix(got, "w1 failed ") {
		t.Errorf("output = %q", got)
	}
	if !strings.Contains(got, "UnknownError") || !strings.Contains(got, "it broke") {
		t.Errorf("output = %q", got)
	}
	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 1 || workers[0].Status != "failed" {
		t.Errorf("workers = %+v", workers)
	}
}

func TestDelegateTimeoutAborts(t *testing.T) {
	f := &fakeOpencode{mode: "hang"}
	stateDir, args := setup(t, f)

	var out strings.Builder
	err := runDelegate(append(args, "--task", "never finishes", "--timeout", "300ms"), &out)
	if err == nil {
		t.Fatal("want error on timeout")
	}
	if f.aborts.Load() == 0 {
		t.Error("worker was not aborted")
	}
	got := out.String()
	if !strings.HasPrefix(got, "w1 failed ") || !strings.Contains(got, "aborted") {
		t.Errorf("output = %q", got)
	}
	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 1 || workers[0].Status != "failed" {
		t.Errorf("workers = %+v", workers)
	}
}

func TestDelegateBadArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"missing task", []string{"--model", "x"}, "at least one --task"},
		// No --model is no longer an error: it routes each task with auto.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runDelegate(tt.args, &strings.Builder{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestDelegateUnknownModel(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	_, args := setup(t, f)
	err := runDelegate(append(args[:len(args)-1], "nope", "--task", "x"), &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), `no model "nope"`) {
		t.Errorf("err = %v", err)
	}
}

func TestDelegateParallelTasks(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setup(t, f)

	var out strings.Builder
	err := runDelegate(append(args, "--task", "task alpha", "--task", "task beta"), &out)
	if err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	got := out.String()
	// One terse block per worker, in task order.
	if !strings.Contains(got, "w1 done ") || !strings.Contains(got, "w2 done ") {
		t.Errorf("output = %q", got)
	}
	if strings.Count(got, "summary: did the thing") != 2 {
		t.Errorf("output = %q", got)
	}
	if f.created.Load() != 2 {
		t.Errorf("sessions created = %d", f.created.Load())
	}

	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 2 {
		t.Fatalf("workers = %+v", workers)
	}
	tasks := map[string]bool{}
	for _, w := range workers {
		if w.Status != "done" {
			t.Errorf("worker = %+v", w)
		}
		tasks[w.Task] = true
	}
	if !tasks["task alpha"] || !tasks["task beta"] {
		t.Errorf("tasks = %v", tasks)
	}
}

// TestDelegateDsh runs a delegation end-to-end over the dsh harness
// against a fake dsh-acp-demo bin, checking the terse result and that the
// registry recorded the worker subprocess pid for TUI kill.
func TestDelegateDsh(t *testing.T) {
	dir := t.TempDir()
	fixture, err := filepath.Abs(filepath.Join("..", "..", "internal", "harness", "dshacp", "testdata", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	const sid = "ses_dsh_e2e"
	script := `#!/bin/sh
mkdir -p "$STRAWBOSS_DSH_SESSIONS/proj/` + sid + `"
cp "` + fixture + `" "$STRAWBOSS_DSH_SESSIONS/proj/` + sid + `/session.jsonl"
while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}';;
    *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"` + sid + `"}}';;
    *'"session/prompt"'*)
      echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + sid + `","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"dsh worker all done."}}}}'
      echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}';;
  esac
done
`
	bin := filepath.Join(dir, "dsh-acp-demo")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "cordis.yml")
	if err := os.WriteFile(cfg, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STRAWBOSS_DSH_BIN", bin)
	t.Setenv("STRAWBOSS_DSH_CONFIG", cfg)

	stateDir := t.TempDir()
	models := filepath.Join(stateDir, "models.toml")
	toml := "[models.ds-worker]\nendpoint = \"http://fake:1/v1\"\nmodel = \"fake-model\"\nharness = \"dsh\"\n"
	if err := os.WriteFile(models, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	err = runDelegate([]string{"--state-dir", stateDir, "--dir", t.TempDir(),
		"--model", "ds-worker", "--task", "do the dsh thing"}, &out)
	if err != nil {
		t.Fatalf("delegate: %v\n%s", err, out.String())
	}
	got := out.String()
	for _, want := range []string{"done", "dsh worker all done."} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}

	reg := &registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}
	events, err := reg.Load()
	if err != nil {
		t.Fatal(err)
	}
	sawSpawn := false
	for _, ev := range events {
		if ev.Type == "spawned" {
			sawSpawn = true
			if ev.PID <= 0 {
				t.Errorf("spawned event pid = %d, want the dsh subprocess pid", ev.PID)
			}
		}
	}
	if !sawSpawn {
		t.Error("no spawned event recorded")
	}
}

// TestDelegateWorktree: with --worktree the worker runs in an isolated
// git worktree, its output is committed on a strawboss/* branch named in
// the terse result, and the main checkout stays untouched.
func TestDelegateWorktree(t *testing.T) {
	// A repo with one commit as the shared working dir.
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "t")
	run("config", "user.email", "t@t")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "base")

	// A fake dsh bin whose "worker" actually writes a file into its cwd
	// (the worktree) before finishing.
	fixture, err := filepath.Abs(filepath.Join("..", "..", "internal", "harness", "dshacp", "testdata", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	const sid = "ses_wt_e2e"
	binDir := t.TempDir()
	script := `#!/bin/sh
mkdir -p "$STRAWBOSS_DSH_SESSIONS/proj/` + sid + `"
cp "` + fixture + `" "$STRAWBOSS_DSH_SESSIONS/proj/` + sid + `/session.jsonl"
echo "made by worker" > worker-output.txt
while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}';;
    *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"` + sid + `"}}';;
    *'"session/prompt"'*)
      echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + sid + `","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"wrote worker-output.txt"}}}}'
      echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}';;
  esac
done
`
	bin := filepath.Join(binDir, "dsh-acp-demo")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(binDir, "cordis.yml")
	if err := os.WriteFile(cfg, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STRAWBOSS_DSH_BIN", bin)
	t.Setenv("STRAWBOSS_DSH_CONFIG", cfg)

	stateDir := t.TempDir()
	models := filepath.Join(stateDir, "models.toml")
	toml := "[models.ds]\nendpoint = \"http://fake:1/v1\"\nmodel = \"m\"\nharness = \"dsh\"\n"
	if err := os.WriteFile(models, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	err = runDelegate([]string{"--state-dir", stateDir, "--dir", repo,
		"--worktree", "--model", "ds", "--task", "write worker-output.txt"}, &out)
	if err != nil {
		t.Fatalf("delegate: %v\n%s", err, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "work committed on branch strawboss/") {
		t.Errorf("result missing branch note:\n%s", got)
	}
	// Main checkout untouched; branch carries the file.
	if _, err := os.Stat(filepath.Join(repo, "worker-output.txt")); !os.IsNotExist(err) {
		t.Error("worker output leaked into the main checkout")
	}
	branches := exec.Command("git", "branch", "--list", "strawboss/*", "--contains")
	branches.Dir = repo
	bout, _ := branches.CombinedOutput()
	if !strings.Contains(string(bout), "strawboss/") {
		t.Errorf("no strawboss branch: %s", bout)
	}

	// A second run whose worker writes nothing removes its worktree.
	noWrite := strings.Replace(script, "echo \"made by worker\" > worker-output.txt\n", "", 1)
	if err := os.WriteFile(bin, []byte(noWrite), 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = runDelegate([]string{"--state-dir", stateDir, "--dir", repo,
		"--worktree", "--model", "ds", "--task", "do nothing"}, &out)
	if err != nil {
		t.Fatalf("delegate: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "no file changes; worktree removed") {
		t.Errorf("result missing removal note:\n%s", out.String())
	}
}

// claudeFixture is the captured turn a fake `claude` binary replays.
func claudeFixture(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "internal", "supervisor", "testdata", "turn2.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeClaudeWorker writes a fake `claude` script that runs body and puts it
// first on PATH, so live.Available's LookPath and the claude harness both
// find it.
func fakeClaudeWorker(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// claudeDoneScript touches marker when the worker spawns (so a test can
// prove whether the top tier was reached), optionally writes outFile into
// the worker's cwd, then replays the captured successful turn.
func claudeDoneScript(t *testing.T, marker, outFile string) string {
	t.Helper()
	var b strings.Builder
	if marker != "" {
		fmt.Fprintf(&b, "touch %q\n", marker)
	}
	if outFile != "" {
		fmt.Fprintf(&b, "echo \"top retry\" > %q\n", outFile)
	}
	fmt.Fprintf(&b, "cat %q\n", claudeFixture(t))
	return b.String()
}

// claudeFailedScript reports a failed claude worker without spending quota.
func claudeFailedScript(t *testing.T, marker string) string {
	t.Helper()
	var b strings.Builder
	if marker != "" {
		fmt.Fprintf(&b, "touch %q\n", marker)
	}
	b.WriteString(`echo '{"type":"system","subtype":"init","session_id":"ses_top_fail","apiKeySource":"none"}'
echo '{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"top attempt failed"}],"usage":{"input_tokens":1,"output_tokens":2}}}'
echo '{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":1,"usage":{"input_tokens":1,"output_tokens":2}}'
`)
	return b.String()
}

// captureDelegateStderr runs fn with os.Stderr redirected to a pipe and
// returns everything it wrote — the delegate warn() lines.
func captureDelegateStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() {
		os.Stderr = old
		r.Close()
	}()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestDelegateTop: "--model top" resolves to the entry marked top = true,
// its own name works too, a file without one fails clearly, and
// STRAWBOSS_RUN allows the top entry while still refusing other metered
// models.
func TestDelegateTop(t *testing.T) {
	local := func(u string) string {
		return "[models.qwen-coder]\nendpoint = \"" + u + "\"\nmodel = \"spark-a/qwen3.8-27b\"\n"
	}
	top := func(u string) string {
		return local(u) + "[models.frontier]\nharness = \"claude\"\nmodel = \"claude-opus-5-5\"\ntop = true\n"
	}
	topPlusOtherMetered := func(u string) string {
		return top(u) + "[models.opus]\nharness = \"claude\"\nmodel = \"claude-sonnet-5\"\n"
	}
	type workerWant struct{ model, status string }
	tests := []struct {
		name         string
		localMode    string
		models       func(string) string
		args         []string
		envRun       bool
		claude       bool
		wantErr      string
		wantOut      []string
		wantNoOut    []string
		wantWorkers  []workerWant
		wantTopCalls int
	}{
		{
			name:         "top resolves to the flagged entry",
			localMode:    "done",
			models:       top,
			args:         []string{"--model", "top"},
			claude:       true,
			wantOut:      []string{"w1 done "},
			wantWorkers:  []workerWant{{"frontier", "done"}},
			wantTopCalls: 1,
		},
		{
			name:         "naming the top entry by its own name works",
			localMode:    "done",
			models:       top,
			args:         []string{"--model", "frontier"},
			claude:       true,
			wantOut:      []string{"w1 done "},
			wantWorkers:  []workerWant{{"frontier", "done"}},
			wantTopCalls: 1,
		},
		{
			name:      "top with no top entry errors",
			localMode: "done",
			models:    local,
			args:      []string{"--model", "top"},
			wantErr:   "no model has top = true in models.toml",
		},
		{
			name:         "top is allowed under STRAWBOSS_RUN",
			localMode:    "done",
			models:       top,
			args:         []string{"--model", "top"},
			envRun:       true,
			claude:       true,
			wantOut:      []string{"w1 done "},
			wantWorkers:  []workerWant{{"frontier", "done"}},
			wantTopCalls: 1,
		},
		{
			name:      "another metered model is still refused under STRAWBOSS_RUN",
			localMode: "done",
			models:    topPlusOtherMetered,
			args:      []string{"--model", "opus"},
			envRun:    true,
			wantErr:   "is a metered model",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeOpencode{mode: tt.localMode}
			srv := httptest.NewServer(f.handler())
			t.Cleanup(srv.Close)
			stateDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(stateDir, "models.toml"), []byte(tt.models(srv.URL)), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("STRAWBOSS_RUN", "")
			if tt.envRun {
				t.Setenv("STRAWBOSS_RUN", "run-top")
			}
			marker := filepath.Join(t.TempDir(), "top-called")
			if tt.claude {
				fakeClaudeWorker(t, claudeDoneScript(t, marker, ""))
			} else {
				// No fake claude, and no real one either: availability must
				// not depend on the developer's PATH.
				t.Setenv("PATH", t.TempDir())
			}

			args := append([]string{"--state-dir", stateDir, "--dir", t.TempDir()}, tt.args...)
			args = append(args, "--task", "build the thing")
			var out strings.Builder
			err := runDelegate(args, &out)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q; out = %s", err, tt.wantErr, out.String())
				}
			} else if err != nil {
				t.Fatalf("err = %v, out = %s", err, out.String())
			}
			got := out.String()
			for _, want := range tt.wantOut {
				if !strings.Contains(got, want) {
					t.Errorf("output missing %q:\n%s", want, got)
				}
			}
			for _, no := range tt.wantNoOut {
				if strings.Contains(got, no) {
					t.Errorf("output unexpectedly contains %q:\n%s", no, got)
				}
			}
			_, statErr := os.Stat(marker)
			if tt.wantTopCalls > 0 && statErr != nil {
				t.Errorf("top entry never spawned: %v", statErr)
			}
			if tt.wantTopCalls == 0 && !os.IsNotExist(statErr) {
				t.Error("top entry spawned when it should not have been")
			}
			events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
			workers := registry.Reduce(events)
			if len(workers) != len(tt.wantWorkers) {
				t.Fatalf("workers = %+v, want %+v", workers, tt.wantWorkers)
			}
			for i, want := range tt.wantWorkers {
				if workers[i].Model != want.model || workers[i].Status != want.status {
					t.Errorf("worker %d = %+v, want model %q status %q", i, workers[i], want.model, want.status)
				}
			}
		})
	}
}

// TestDelegateTopEscalation: a failed task climbs the local ladder once, and
// when that retry ALSO fails it gets exactly one final attempt on the top
// entry. A task already on top does not escalate, --escalate=false never
// reaches it, and a models.toml without top = true stops at the local ladder.
func TestDelegateTopEscalation(t *testing.T) {
	local := func(name, u string, tier int) string {
		return fmt.Sprintf("[models.%s]\nendpoint = %q\nmodel = %q\ntier = %d\n", name, u, "p/"+name, tier)
	}
	type workerWant struct{ model, status string }
	tests := []struct {
		name            string
		tier1Mode       string
		tier2Mode       string
		withTop         bool
		topFail         bool
		args            []string
		wantErr         bool
		wantOut         []string
		wantNoOut       []string
		wantOutCount    map[string]int
		wantStderr      []string
		noStderr        []string
		wantStderrCount map[string]int
		wantWorkers     []workerWant
		wantTopCalls    int
	}{
		{
			name:      "tier1 fails, tier2 fails, top runs once and succeeds",
			tier1Mode: "failed",
			tier2Mode: "failed",
			withTop:   true,
			args:      []string{"--model", "tier1"},
			wantOut: []string{
				"w3 done ",
				"[escalated to top: frontier]",
				"[escalated from tier2, which failed:",
				"[escalated from tier1, which failed:",
			},
			wantOutCount: map[string]int{
				"[escalated to top: frontier]":         1,
				"[escalated from tier2, which failed:": 1,
				"[escalated from tier1, which failed:": 1,
			},
			wantStderr: []string{
				"strawboss: escalating failed task to tier2",
				"strawboss: escalating failed task to top: frontier",
			},
			wantStderrCount: map[string]int{"escalating failed task to": 2},
			wantWorkers:     []workerWant{{"tier1", "failed"}, {"tier2", "failed"}, {"frontier", "done"}},
			wantTopCalls:    1,
		},
		{
			name:      "tier1 fails, tier2 succeeds, top never runs",
			tier1Mode: "failed",
			tier2Mode: "done",
			withTop:   true,
			args:      []string{"--model", "tier1"},
			wantOut: []string{
				"w2 done ",
				"[escalated from tier1, which failed:",
			},
			wantNoOut:    []string{"[escalated to top", "w3 "},
			wantStderr:   []string{"strawboss: escalating failed task to tier2"},
			noStderr:     []string{"top"},
			wantWorkers:  []workerWant{{"tier1", "failed"}, {"tier2", "done"}},
			wantTopCalls: 0,
		},
		{
			name:      "task on the highest local tier fails and escalates to top once",
			tier1Mode: "done",
			tier2Mode: "failed",
			withTop:   true,
			args:      []string{"--model", "tier2"},
			wantOut: []string{
				"w2 done ",
				"[escalated to top: frontier]",
				"[escalated from tier2, which failed:",
			},
			wantNoOut:    []string{"[escalated from tier1", "w3 "},
			wantStderr:   []string{"strawboss: escalating failed task to top: frontier"},
			wantWorkers:  []workerWant{{"tier2", "failed"}, {"frontier", "done"}},
			wantTopCalls: 1,
		},
		{
			name:      "top itself fails, no further attempts",
			tier1Mode: "failed",
			tier2Mode: "failed",
			withTop:   true,
			topFail:   true,
			args:      []string{"--model", "tier1"},
			wantErr:   true,
			wantOut: []string{
				"w3 failed ",
				"top attempt failed",
				"[escalated to top: frontier]",
				"[escalated from tier2, which failed:",
				"[escalated from tier1, which failed:",
			},
			wantOutCount: map[string]int{
				"[escalated to top: frontier]":         1,
				"[escalated from tier2, which failed:": 1,
				"[escalated from tier1, which failed:": 1,
			},
			wantNoOut:       []string{"w4 "},
			wantStderr:      []string{"strawboss: escalating failed task to top: frontier"},
			wantStderrCount: map[string]int{"escalating failed task to": 2},
			wantWorkers:     []workerWant{{"tier1", "failed"}, {"tier2", "failed"}, {"frontier", "failed"}},
			wantTopCalls:    1,
		},
		{
			name:         "a task already on top does not escalate",
			tier1Mode:    "done",
			tier2Mode:    "done",
			withTop:      true,
			topFail:      true,
			args:         []string{"--model", "top"},
			wantErr:      true,
			wantOut:      []string{"w1 failed ", "top attempt failed"},
			wantNoOut:    []string{"escalated", "w2 "},
			noStderr:     []string{"escalating failed task"},
			wantWorkers:  []workerWant{{"frontier", "failed"}},
			wantTopCalls: 1,
		},
		{
			name:         "--escalate=false never reaches top",
			tier1Mode:    "failed",
			tier2Mode:    "failed",
			withTop:      true,
			args:         []string{"--model", "tier1", "--escalate=false"},
			wantErr:      true,
			wantOut:      []string{"w1 failed "},
			wantNoOut:    []string{"escalated", "w2 "},
			noStderr:     []string{"escalating failed task"},
			wantWorkers:  []workerWant{{"tier1", "failed"}},
			wantTopCalls: 0,
		},
		{
			name:      "no top entry stops after tier2 as before",
			tier1Mode: "failed",
			tier2Mode: "failed",
			withTop:   false,
			args:      []string{"--model", "tier1"},
			wantErr:   true,
			wantOut: []string{
				"w2 failed ",
				"[escalated from tier1, which failed:",
			},
			wantNoOut:    []string{"[escalated to top", "w3 "},
			noStderr:     []string{"top"},
			wantWorkers:  []workerWant{{"tier1", "failed"}, {"tier2", "failed"}},
			wantTopCalls: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var toml strings.Builder
			for _, m := range []struct {
				name, mode string
				tier       int
			}{
				{"tier1", tt.tier1Mode, 1},
				{"tier2", tt.tier2Mode, 2},
			} {
				if m.mode == "" {
					continue
				}
				f := &fakeOpencode{mode: m.mode}
				srv := httptest.NewServer(f.handler())
				t.Cleanup(srv.Close)
				toml.WriteString(local(m.name, srv.URL, m.tier))
			}
			if tt.withTop {
				toml.WriteString("[models.frontier]\nharness = \"claude\"\nmodel = \"claude-opus-5-5\"\ntop = true\ntier = 3\n")
			}
			stateDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(stateDir, "models.toml"), []byte(toml.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "top-called")
			if tt.withTop {
				script := claudeDoneScript(t, marker, "")
				if tt.topFail {
					script = claudeFailedScript(t, marker)
				}
				fakeClaudeWorker(t, script)
			} else {
				// No fake claude, and no real one either.
				t.Setenv("PATH", t.TempDir())
			}

			args := append([]string{"--state-dir", stateDir, "--dir", t.TempDir()}, tt.args...)
			args = append(args, "--task", "fix the thing")
			var out strings.Builder
			var err error
			stderr := captureDelegateStderr(t, func() { err = runDelegate(args, &out) })
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v; out = %s; stderr = %s", err, tt.wantErr, out.String(), stderr)
			}
			got := out.String()
			for _, want := range tt.wantOut {
				if !strings.Contains(got, want) {
					t.Errorf("output missing %q:\n%s", want, got)
				}
			}
			for _, no := range tt.wantNoOut {
				if strings.Contains(got, no) {
					t.Errorf("output unexpectedly contains %q:\n%s", no, got)
				}
			}
			for want, n := range tt.wantOutCount {
				if got := strings.Count(out.String(), want); got != n {
					t.Errorf("output names %q %d times, want %d:\n%s", want, got, n, out.String())
				}
			}
			for _, want := range tt.wantStderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr missing %q:\n%s", want, stderr)
				}
			}
			for _, no := range tt.noStderr {
				if strings.Contains(stderr, no) {
					t.Errorf("stderr unexpectedly contains %q:\n%s", no, stderr)
				}
			}
			for want, n := range tt.wantStderrCount {
				if got := strings.Count(stderr, want); got != n {
					t.Errorf("stderr names %q %d times, want %d:\n%s", want, got, n, stderr)
				}
			}
			_, statErr := os.Stat(marker)
			if tt.wantTopCalls > 0 && statErr != nil {
				t.Errorf("top entry never spawned: %v", statErr)
			}
			if tt.wantTopCalls == 0 && !os.IsNotExist(statErr) {
				t.Error("top entry spawned when it should not have been")
			}
			events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
			workers := registry.Reduce(events)
			if len(workers) != len(tt.wantWorkers) {
				t.Fatalf("workers = %+v, want %+v", workers, tt.wantWorkers)
			}
			for i, want := range tt.wantWorkers {
				if workers[i].Model != want.model || workers[i].Status != want.status {
					t.Errorf("worker %d = %+v, want model %q status %q", i, workers[i], want.model, want.status)
				}
			}
		})
	}
}

// TestDelegateWorktreeEscalatesToTop: each failed --worktree attempt is
// finalized on its own branch, and every escalation runs in a FRESH worktree
// from the same base commit — first the next local tier, then top. The three
// worktrees and branches are distinct, so no retry inherits partial state.
func TestDelegateWorktreeEscalatesToTop(t *testing.T) {
	repo := t.TempDir()
	gitRun := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q", "-b", "main")
	gitRun("config", "user.name", "t")
	gitRun("config", "user.email", "t@t")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "-A")
	gitRun("commit", "-q", "-m", "base")

	// The local dsh worker writes a file and then reports a failed stop,
	// exactly the partial-work case a worktree finalize must preserve.
	dshFixture, err := filepath.Abs(filepath.Join("..", "..", "internal", "harness", "dshacp", "testdata", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	const sid = "ses_wt_top_escalate"
	binDir := t.TempDir()
	dshScript := fmt.Sprintf(`#!/bin/sh
mkdir -p "$STRAWBOSS_DSH_SESSIONS/proj/%[1]s"
cp %[2]q "$STRAWBOSS_DSH_SESSIONS/proj/%[1]s/session.jsonl"
echo "partial from first attempt" > partial.txt
while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}';;
    *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"%[1]s"}}';;
    *'"session/prompt"'*)
      echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%[1]s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"first attempt failed"}}}}'
      echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"max_tokens"}}';;
  esac
done
`, sid, dshFixture)
	dshBin := filepath.Join(binDir, "dsh-acp-demo")
	if err := os.WriteFile(dshBin, []byte(dshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(binDir, "cordis.yml")
	if err := os.WriteFile(cfg, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STRAWBOSS_DSH_BIN", dshBin)
	t.Setenv("STRAWBOSS_DSH_CONFIG", cfg)

	// The top worker writes its own file into the retry worktree and
	// succeeds.
	fakeClaudeWorker(t, claudeDoneScript(t, "", "top-output.txt"))

	// Both local tiers must be probe-reachable or routing would reroute the
	// task or router.Next would skip a rung and jump straight to top; their
	// actual workers are still the fake dsh above.
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
	}))
	t.Cleanup(probe.Close)

	stateDir := t.TempDir()
	models := fmt.Sprintf(`[models.ds-fail]
endpoint = %[1]q
model = "m"
harness = "dsh"
tier = 1

[models.ds-fail2]
endpoint = %[1]q
model = "m"
harness = "dsh"
tier = 2

[models.frontier]
harness = "claude"
model = "claude-opus-5-5"
top = true
tier = 3
`, probe.URL)
	if err := os.WriteFile(filepath.Join(stateDir, "models.toml"), []byte(models), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	err = runDelegate([]string{"--state-dir", stateDir, "--dir", repo,
		"--worktree", "--model", "ds-fail", "--task", "write the thing"}, &out)
	if err != nil {
		t.Fatalf("delegate: %v\n%s", err, out.String())
	}
	got := out.String()
	for _, want := range []string{
		"w3 done ",
		"[escalated to top: frontier]",
		"[escalated from ds-fail2, which failed:",
		"[escalated from ds-fail, which failed:",
		"work committed on branch strawboss/",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	for _, want := range []string{
		"[escalated to top: frontier]",
		"[escalated from ds-fail2, which failed:",
		"[escalated from ds-fail, which failed:",
	} {
		if n := strings.Count(got, want); n != 1 {
			t.Errorf("output names %q %d times, want once:\n%s", want, n, got)
		}
	}

	// Three worktrees: the failed first attempt, the failed local retry,
	// and the top attempt.
	entries, err := os.ReadDir(filepath.Join(stateDir, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	var firstName, retryName, topName string
	for _, e := range entries {
		switch {
		case strings.HasSuffix(e.Name(), "-t1-r2"):
			topName = e.Name()
		case strings.HasSuffix(e.Name(), "-t1-r"):
			retryName = e.Name()
		case strings.HasSuffix(e.Name(), "-t1"):
			firstName = e.Name()
		}
	}
	if firstName == "" || retryName == "" || topName == "" {
		t.Fatalf("worktrees = %v; want first attempt, local retry and top attempt", entries)
	}
	firstBranch := "strawboss/" + firstName
	retryBranch := "strawboss/" + retryName
	topBranch := "strawboss/" + topName
	if firstName == retryName || firstName == topName || retryName == topName {
		t.Fatalf("worktree names are not distinct: %q, %q, %q", firstName, retryName, topName)
	}

	// Each attempt's partial work was finalized on its own branch, before
	// the next one; every retry branched from the same base commit and holds
	// only its own work.
	show := func(branch, file string) (string, error) {
		cmd := exec.Command("git", "show", branch+":"+file)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if b, err := show(firstBranch, "partial.txt"); err != nil || b != "partial from first attempt" {
		t.Errorf("first attempt not finalized on %s: %q, %v", firstBranch, b, err)
	}
	if b, err := show(retryBranch, "partial.txt"); err != nil || b != "partial from first attempt" {
		t.Errorf("local retry not finalized on %s: %q, %v", retryBranch, b, err)
	}
	if b, err := show(topBranch, "top-output.txt"); err != nil || b != "top retry" {
		t.Errorf("top attempt's work not committed on %s: %q, %v", topBranch, b, err)
	}
	if _, err := show(retryBranch, "top-output.txt"); err == nil {
		t.Errorf("retry worktree on %s inherited the top attempt's state", retryBranch)
	}
	if _, err := show(topBranch, "partial.txt"); err == nil {
		t.Errorf("top worktree on %s inherited the local attempts' partial state", topBranch)
	}
	for _, branch := range []string{firstBranch, retryBranch, topBranch} {
		if subject := gitRun("log", "-1", "--format=%s", branch); !strings.HasPrefix(subject, "strawboss ") ||
			!strings.Contains(subject, "write the thing") {
			t.Errorf("branch %s commit = %q, want a strawboss finalize commit for the task", branch, subject)
		}
	}
	if !strings.Contains(got, "work committed on branch "+topBranch) {
		t.Errorf("result does not name the top branch %s:\n%s", topBranch, got)
	}

	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 3 {
		t.Fatalf("workers = %+v, want first attempt + local retry + top", workers)
	}
	for i, want := range []struct{ model, status string }{
		{"ds-fail", "failed"}, {"ds-fail2", "failed"}, {"frontier", "done"},
	} {
		if workers[i].Model != want.model || workers[i].Status != want.status {
			t.Errorf("worker %d = %+v, want model %q status %q", i, workers[i], want.model, want.status)
		}
	}
}

// TestWorktreeEscalationRetryRunsVerify: a --worktree task fails on the
// first model and escalates; the retry finishes as a worker but leaves the
// project failing its check in the retry's own worktree. The escalation's
// decorate hook must run gate.Decorate before finalizing, so the terse
// result carries the retry's own verify verdict — the same marker a
// first-attempt verify failure produces.
func TestWorktreeEscalationRetryRunsVerify(t *testing.T) {
	repo := t.TempDir()
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitRun("init", "-q", "-b", "main")
	gitRun("config", "user.name", "t")
	gitRun("config", "user.email", "t@t")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "-A")
	gitRun("commit", "-q", "-m", "base")

	// The dsh worker branches on a call counter: the first attempt writes
	// partial.txt and reports a failed stop; the retry writes poison.txt —
	// which the check refuses — and finishes cleanly.
	dshFixture, err := filepath.Abs(filepath.Join("..", "..", "internal", "harness", "dshacp", "testdata", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	const sid = "ses_wt_verify_retry"
	countFile := filepath.Join(t.TempDir(), "attempts")
	t.Setenv("STRAWBOSS_TEST_ATTEMPTS", countFile)
	binDir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
mkdir -p "$STRAWBOSS_DSH_SESSIONS/proj/%[1]s"
cp %[2]q "$STRAWBOSS_DSH_SESSIONS/proj/%[1]s/session.jsonl"
n=$(cat "$STRAWBOSS_TEST_ATTEMPTS" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$STRAWBOSS_TEST_ATTEMPTS"
if [ "$n" -eq 1 ]; then
  echo "partial from first attempt" > partial.txt
  stop=max_tokens
  text="first attempt failed"
else
  echo "poison" > poison.txt
  stop=end_turn
  text="retry worker finished"
fi
while read line; do
  case "$line" in
    *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}';;
    *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"%[1]s"}}';;
    *'"session/prompt"'*)
      echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%[1]s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"'"$text"'"}}}}'
      echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"'"$stop"'"}}';;
  esac
done
`, sid, dshFixture)
	dshBin := filepath.Join(binDir, "dsh-acp-demo")
	if err := os.WriteFile(dshBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(binDir, "cordis.yml")
	if err := os.WriteFile(cfg, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STRAWBOSS_DSH_BIN", dshBin)
	t.Setenv("STRAWBOSS_DSH_CONFIG", cfg)

	// Both local tiers probe-reachable so router.Next lands on the second
	// one; no top entry, so the failed retry is the final word.
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
	}))
	t.Cleanup(probe.Close)

	stateDir := t.TempDir()
	models := fmt.Sprintf(`[models.ds-fail]
endpoint = %[1]q
model = "m"
harness = "dsh"
tier = 1

[models.ds-fail2]
endpoint = %[1]q
model = "m"
harness = "dsh"
tier = 2
`, probe.URL)
	if err := os.WriteFile(filepath.Join(stateDir, "models.toml"), []byte(models), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	err = runDelegate([]string{"--state-dir", stateDir, "--dir", repo,
		"--worktree", "--model", "ds-fail",
		"--verify", "test ! -f poison.txt",
		"--task", "write partial.txt and poison.txt so the check passes"}, &out)
	if err == nil {
		t.Fatalf("want error for the retry's failed check, out = %s", out.String())
	}
	if !strings.Contains(err.Error(), "1 of 1 workers failed") {
		t.Errorf("err = %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"w2 failed ",
		"[escalated from ds-fail, which failed:",
		"[verify FAILED: `test ! -f poison.txt`",
		"work committed on branch strawboss/",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "w1 done") {
		t.Errorf("output reports the first attempt as the result:\n%s", got)
	}

	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 2 {
		t.Fatalf("workers = %+v, want first attempt + retry", workers)
	}
	for i, want := range []struct{ model, status string }{
		{"ds-fail", "failed"}, {"ds-fail2", "failed"},
	} {
		if workers[i].Model != want.model || workers[i].Status != want.status {
			t.Errorf("worker %d = %+v, want model %q status %q", i, workers[i], want.model, want.status)
		}
	}
}

// TestDelegateRefusesOnBudgetStop: the stop marker turns delegation into
// a terse refusal before anything spawns.
func TestDelegateRefusesOnBudgetStop(t *testing.T) {
	stateDir := t.TempDir()
	dir := t.TempDir()
	stop := live.BudgetStopFile(stateDir, dir)
	if err := os.MkdirAll(filepath.Dir(stop), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stop, []byte("notional cost $5.00 reached the $5.00 ceiling\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := runDelegate([]string{"--state-dir", stateDir, "--dir", dir,
		"--model", "anything", "--task", "t"}, &out)
	if err == nil {
		t.Fatal("delegate did not refuse")
	}
	got := out.String()
	for _, want := range []string{"blocked by the budget guard", "$5.00 ceiling", "Do NOT retry"} {
		if !strings.Contains(got, want) {
			t.Errorf("refusal missing %q:\n%s", want, got)
		}
	}
}

// TestDelegateRefusesRepeatedFailedTask: the classic supervisor loop —
// resubmitting the exact task that already failed twice — is refused
// before anything spawns.
func TestDelegateRefusesRepeatedFailedTask(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setup(t, f)
	t.Setenv("STRAWBOSS_RUN", "run-loop")

	reg := &registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl"), Run: "run-loop"}
	for i := 0; i < 2; i++ {
		wid, err := reg.Allocate(fmt.Sprintf("ses_prev_%d", i), "qwen-coder", "build the doomed thing", "/repo", 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.Finish(wid, "", "failed", "boom", "/l", 0, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	}

	var out strings.Builder
	err := runDelegate(append(args, "--task", "build the doomed thing"), &out)
	if err == nil {
		t.Fatal("refused task should count as failed")
	}
	got := out.String()
	if !strings.Contains(got, "refused: this exact task has already failed 2 times") {
		t.Errorf("output missing refusal:\n%s", got)
	}
	if f.created.Load() != 0 {
		t.Errorf("worker spawned despite refusal: %d", f.created.Load())
	}

	// A different task on the same model still runs.
	out.Reset()
	if err := runDelegate(append(args, "--task", "a different task"), &out); err != nil {
		t.Fatalf("different task refused: %v\n%s", err, out.String())
	}
}

// setupCapped is setup with max_concurrent = 1 on qwen-coder, so the test
// itself can hold the model's only slot and force the delegate's worker to
// queue.
func setupCapped(t *testing.T, f *fakeOpencode) (stateDir string, baseArgs []string) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	stateDir = t.TempDir()
	models := filepath.Join(stateDir, "models.toml")
	toml := "[models.qwen-coder]\nendpoint = \"" + srv.URL + "\"\nmodel = \"spark-a/qwen3.8-27b\"\nmax_concurrent = 1\n"
	if err := os.WriteFile(models, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	return stateDir, []string{"--state-dir", stateDir, "--dir", t.TempDir(), "--model", "qwen-coder"}
}

// TestDelegateQueuesAtCap: with the model's only slot held, the worker is
// registered as queued, then spawns on the same id once the slot frees.
func TestDelegateQueuesAtCap(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setupCapped(t, f)

	// Hold the model's only slot so the delegate's worker must queue.
	release, ok, err := slots.TryAcquire(filepath.Join(stateDir, "slots"), "qwen-coder", 1)
	if err != nil {
		t.Fatalf("slot acquire: %v", err)
	}
	if !ok {
		t.Fatal("model's only slot not available for the test itself")
	}
	oldPoll := slots.PollEvery
	slots.PollEvery = 20 * time.Millisecond
	t.Cleanup(func() { slots.PollEvery = oldPoll })
	go func() {
		time.Sleep(300 * time.Millisecond)
		release()
	}()

	var out strings.Builder
	if err := runDelegate(append(args, "--task", "build the thing"), &out); err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	if !strings.HasPrefix(out.String(), "w1 done ") {
		t.Errorf("output = %q", out.String())
	}

	reg := &registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}
	events, err := reg.Load()
	if err != nil {
		t.Fatal(err)
	}
	queuedIdx, spawnedIdx := -1, -1
	for i, ev := range events {
		if ev.Worker != "w1" {
			continue
		}
		if ev.Type == "queued" && queuedIdx < 0 {
			queuedIdx = i
		}
		if ev.Type == "spawned" && spawnedIdx < 0 {
			spawnedIdx = i
		}
	}
	if queuedIdx < 0 || spawnedIdx < 0 || queuedIdx >= spawnedIdx {
		t.Fatalf("want queued event for w1 before its spawned event: %+v", events)
	}
	workers := registry.Reduce(events)
	if len(workers) != 1 || workers[0].ID != "w1" || workers[0].Status != "done" {
		t.Errorf("workers = %+v", workers)
	}
}

// TestDelegateQueuedTimeout: the slot never frees, so the worker times out
// while still queued — no session is created, and the queued row is closed
// as failed.
func TestDelegateQueuedTimeout(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setupCapped(t, f)

	// Hold the model's only slot for the whole test.
	release, ok, err := slots.TryAcquire(filepath.Join(stateDir, "slots"), "qwen-coder", 1)
	if err != nil {
		t.Fatalf("slot acquire: %v", err)
	}
	if !ok {
		t.Fatal("model's only slot not available for the test itself")
	}
	t.Cleanup(release)
	oldPoll := slots.PollEvery
	slots.PollEvery = 20 * time.Millisecond
	t.Cleanup(func() { slots.PollEvery = oldPoll })

	var out strings.Builder
	err = runDelegate(append(args, "--timeout", "300ms", "--task", "build the thing"), &out)
	if err == nil {
		t.Fatalf("want error, out = %s", out.String())
	}
	if !strings.Contains(out.String(), "aborted while queued") {
		t.Errorf("output = %q", out.String())
	}

	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 1 || workers[0].Status != "failed" {
		t.Errorf("workers = %+v", workers)
	}
	if f.created.Load() != 0 {
		t.Errorf("sessions created = %d, want 0 (worker never spawned)", f.created.Load())
	}
}

// TestDelegateFreeLine: the terse result closes with one line of free
// worker capacity — unmetered capped models in models.toml order with live
// free counts from the slot files, nothing when no model qualifies, metered
// models never named, and the line printed even when the call fails.
func TestDelegateFreeLine(t *testing.T) {
	tests := []struct {
		name    string
		mode    string // fake worker outcome
		toml    func(serverURL string) string
		hold    string // model whose slots the test holds for the whole run
		holds   int    // how many of its slots the test holds
		want    string // expected closing line; "" = no line at all
		wantErr bool
	}{
		{
			name: "capped unmetered models in config order with live free counts",
			mode: "done",
			toml: func(u string) string {
				return "[models.alpha]\nendpoint = \"" + u + "\"\nmodel = \"p/a\"\nmax_concurrent = 2\n" +
					"[models.beta]\nendpoint = \"" + u + "\"\nmodel = \"p/b\"\nmax_concurrent = 3\n"
			},
			hold:  "alpha",
			holds: 1,
			want:  "free: alpha 1/2 · beta 3/3",
		},
		{
			name: "no line when no model has a cap",
			mode: "done",
			toml: func(u string) string {
				return "[models.alpha]\nendpoint = \"" + u + "\"\nmodel = \"p/a\"\n"
			},
			want: "",
		},
		{
			name: "metered models never appear",
			mode: "done",
			toml: func(u string) string {
				return "[models.alpha]\nendpoint = \"" + u + "\"\nmodel = \"p/a\"\nmax_concurrent = 2\n" +
					"[models.opus]\nharness = \"claude\"\nmodel = \"claude-opus-5-5\"\nmax_concurrent = 1\n"
			},
			want: "free: alpha 2/2",
		},
		{
			name: "the line prints even when the call fails",
			mode: "failed",
			toml: func(u string) string {
				return "[models.alpha]\nendpoint = \"" + u + "\"\nmodel = \"p/a\"\nmax_concurrent = 2\n"
			},
			want:    "free: alpha 2/2",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeOpencode{mode: tt.mode}
			srv := httptest.NewServer(f.handler())
			t.Cleanup(srv.Close)
			stateDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(stateDir, "models.toml"), []byte(tt.toml(srv.URL)), 0o644); err != nil {
				t.Fatal(err)
			}
			if tt.hold != "" {
				release, ok, err := slots.TryAcquire(filepath.Join(stateDir, "slots"), tt.hold, tt.holds)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					t.Fatal("test could not hold its slots")
				}
				t.Cleanup(release)
			}

			var out strings.Builder
			err := runDelegate([]string{"--state-dir", stateDir, "--dir", t.TempDir(),
				"--model", "alpha", "--task", "build the thing"}, &out)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v, out = %s", err, tt.wantErr, out.String())
			}
			got := out.String()
			if tt.want == "" {
				if strings.Contains(got, "free:") {
					t.Errorf("unexpected free line:\n%s", got)
				}
				return
			}
			if !strings.HasSuffix(got, tt.want+"\n") {
				t.Errorf("output does not end with %q:\n%s", tt.want, got)
			}
		})
	}
}

// gitRepoDir makes a --dir that is a git repo with one tracked file, so
// the repo map has something to say.
func gitRepoDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "lock.go"), []byte("package p\n\nfunc SlotLock() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	add := exec.Command("git", "add", "-A")
	add.Dir = dir
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	return dir
}

// TestDelegateEscalation: a failure on the requested model re-dispatches
// once to the NEXT config in models.toml, inside the same call — one
// terse result telling the whole story, both attempts in the registry.
func TestDelegateEscalation(t *testing.T) {
	cheap := &fakeOpencode{mode: "failed"}
	strong := &fakeOpencode{mode: "done"}
	srvCheap := httptest.NewServer(cheap.handler())
	srvStrong := httptest.NewServer(strong.handler())
	t.Cleanup(srvCheap.Close)
	t.Cleanup(srvStrong.Close)
	stateDir := t.TempDir()
	toml := "[models.cheap]\nendpoint = \"" + srvCheap.URL + "\"\nmodel = \"p/cheap\"\n" +
		"[models.strong]\nendpoint = \"" + srvStrong.URL + "\"\nmodel = \"p/strong\"\n"
	if err := os.WriteFile(filepath.Join(stateDir, "models.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"--state-dir", stateDir, "--dir", t.TempDir(), "--model", "cheap", "--task", "fix the thing"}

	var out strings.Builder
	if err := runDelegate(args, &out); err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "w2 done ") {
		t.Errorf("output = %q", got)
	}
	if !strings.Contains(got, "[escalated from cheap, which failed:") || !strings.Contains(got, "it broke") {
		t.Errorf("escalation note missing: %q", got)
	}
	// Exactly one terse result — the supervisor never sees two.
	if strings.Contains(got, "w1 failed") {
		t.Errorf("first attempt leaked into supervisor output: %q", got)
	}
	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 2 {
		t.Fatalf("workers = %+v", workers)
	}
	byID := map[string]registry.Worker{}
	for _, w := range workers {
		byID[w.ID] = w
	}
	if byID["w1"].Status != "failed" || byID["w1"].Model != "cheap" {
		t.Errorf("w1 = %+v", byID["w1"])
	}
	if byID["w2"].Status != "done" || byID["w2"].Model != "strong" {
		t.Errorf("w2 = %+v", byID["w2"])
	}

	// --escalate=false keeps the old single-attempt behavior.
	cheap2 := &fakeOpencode{mode: "failed"}
	srv2 := httptest.NewServer(cheap2.handler())
	t.Cleanup(srv2.Close)
	state2 := t.TempDir()
	toml2 := "[models.cheap]\nendpoint = \"" + srv2.URL + "\"\nmodel = \"p/cheap\"\n" +
		"[models.strong]\nendpoint = \"" + srv2.URL + "\"\nmodel = \"p/strong\"\n"
	if err := os.WriteFile(filepath.Join(state2, "models.toml"), []byte(toml2), 0o644); err != nil {
		t.Fatal(err)
	}
	var out2 strings.Builder
	err := runDelegate([]string{"--state-dir", state2, "--dir", t.TempDir(),
		"--model", "cheap", "--escalate=false", "--task", "fix the thing"}, &out2)
	if err == nil || !strings.Contains(out2.String(), "w1 failed") {
		t.Errorf("escalate=false: err=%v out=%q", err, out2.String())
	}
}

// TestDelegatePromptGetsRepoMap: workers receive map + task; the
// registry records the bare task (loop-guard identity, TUI display).
func TestDelegatePromptGetsRepoMap(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setup(t, f)
	repo := gitRepoDir(t)
	// setup's --dir is args[3]; override with the git repo.
	for i, a := range args {
		if a == "--dir" {
			args[i+1] = repo
		}
	}
	var out strings.Builder
	if err := runDelegate(append(args, "--task", "add tests"), &out); err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	body, _ := f.lastPrompt.Load().(string)
	if !strings.Contains(body, "Repository map") || !strings.Contains(body, "lock.go: SlotLock") {
		t.Errorf("worker prompt missing repo map: %q", body)
	}
	if !strings.Contains(body, "Your task:") || !strings.Contains(body, "add tests") {
		t.Errorf("worker prompt missing task: %q", body)
	}
	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	for _, ev := range events {
		if ev.Type == "spawned" && ev.Task != "add tests" {
			t.Errorf("registry task = %q, want bare task", ev.Task)
		}
	}

	// --repomap=false sends the bare task.
	f2 := &fakeOpencode{mode: "done"}
	_, args2 := setup(t, f2)
	for i, a := range args2 {
		if a == "--dir" {
			args2[i+1] = repo
		}
	}
	var out2 strings.Builder
	if err := runDelegate(append(args2, "--repomap=false", "--task", "add tests"), &out2); err != nil {
		t.Fatal(err)
	}
	if body, _ := f2.lastPrompt.Load().(string); strings.Contains(body, "Repository map") {
		t.Errorf("--repomap=false still injected the map: %q", body)
	}
}

// TestTaskFileFlag: task prose containing $( ), backticks, or < > reads to
// Claude Code's Bash allowlist as a compound command and gets the whole
// delegate call denied — three real denials in the transcripts. A file
// path carries none of that, so --task-file must accept exactly what
// --task would have.
func TestTaskFileFlag(t *testing.T) {
	dir := t.TempDir()
	hostile := "REPLACE index.html with <style> blocks and a <script src=x> tag; run $(date) first"
	path := filepath.Join(dir, "task.md")
	if err := os.WriteFile(path, []byte("  "+hostile+"\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var tasks []string
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	registerTaskFlags(fs, &tasks)
	if err := fs.Parse([]string{"--task", "inline one", "--task-file", path}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	if tasks[0] != "inline one" {
		t.Errorf("inline task = %q", tasks[0])
	}
	if tasks[1] != hostile {
		t.Errorf("file task = %q, want the trimmed file body", tasks[1])
	}
}

func TestTaskFileErrors(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.md")
	if err := os.WriteFile(empty, []byte("   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path, want string
	}{
		{"missing file", filepath.Join(dir, "nope.md"), "reading task file"},
		{"empty file", empty, "is empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readTaskFile(tt.path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

// TestPinFor: --model is sticky for the tasks after it; tasks before the
// first --model bind to it; no --model at all means auto.
func TestPinFor(t *testing.T) {
	tests := []struct {
		name string
		pins []modelPin
		want []string // per task index
	}{
		{"no model flag routes automatically", nil, []string{"auto", "auto"}},
		{"one model covers every task", []modelPin{{"big", 0}}, []string{"big", "big"}},
		{"task before the first model binds to it", []modelPin{{"big", 1}}, []string{"big", "big"}},
		{"sticky per group", []modelPin{{"fast", 0}, {"big", 2}}, []string{"fast", "fast", "big"}},
		{"auto mixes with pins", []modelPin{{"auto", 0}, {"big", 1}}, []string{"auto", "big"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i, want := range tt.want {
				if got := pinFor(tt.pins, i); got != want {
					t.Errorf("task %d: pinFor = %q, want %q", i, got, want)
				}
			}
		})
	}
}

// TestRouteTasks: auto tasks land on the tier their weight maps to, pinned
// tasks on the model named, and either routes around a model that is down
// — with a note only when the supervisor needs to know.
func TestRouteTasks(t *testing.T) {
	models := []config.ModelConfig{
		{Name: "fast", Tier: 1},
		{Name: "spark-a", Tier: 2},
		{Name: "spark-b", Tier: 2},
	}
	light := "rename foo to bar in main.go"
	heavy := "refactor and debug the parser across a.go, b.go and c.go; investigate the root cause"
	availFn := func(down ...string) func(context.Context, config.ModelConfig) (bool, string) {
		return func(_ context.Context, mc config.ModelConfig) (bool, string) {
			for _, d := range down {
				if d == mc.Name {
					return false, "endpoint unreachable"
				}
			}
			return true, ""
		}
	}
	tests := []struct {
		name     string
		task     string
		pins     []modelPin
		down     []string
		want     string
		wantNote string // substring; "" = no note at all
	}{
		{"auto light task starts on the fast tier", light, nil, nil, "fast", "[auto → fast"},
		{"auto heavy task starts on the big tier", heavy, nil, nil, "spark-a", "[auto → spark-a"},
		{"auto routes around a dead fast model", light, nil, []string{"fast"}, "spark-a", "[fast unavailable (endpoint unreachable); ran on spark-a]"},
		{"pinned and available says nothing", light, []modelPin{{"spark-a", 0}}, nil, "spark-a", ""},
		{"pinned but down falls to its same-tier sibling", light, []modelPin{{"spark-a", 0}}, []string{"spark-a"}, "spark-b", "ran on spark-b"},
		{"nothing available keeps the want so the real error surfaces", light, []modelPin{{"fast", 0}}, []string{"fast", "spark-a", "spark-b"}, "fast", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes, err := routeTasks(models, []string{tt.task}, tt.pins, "models.toml", availFn(tt.down...), nil)
			if err != nil {
				t.Fatal(err)
			}
			if routes[0].mc.Name != tt.want {
				t.Errorf("model = %q, want %q", routes[0].mc.Name, tt.want)
			}
			if tt.wantNote == "" && routes[0].note != "" {
				t.Errorf("note = %q, want none", routes[0].note)
			}
			if !strings.Contains(routes[0].note, tt.wantNote) {
				t.Errorf("note = %q, want containing %q", routes[0].note, tt.wantNote)
			}
		})
	}

	if _, err := routeTasks(models, []string{light}, []modelPin{{"nope", 0}}, "models.toml", availFn(), nil); err == nil ||
		!strings.Contains(err.Error(), `no model "nope"`) {
		t.Errorf("unknown model: err = %v", err)
	}

	// Each model is probed at most once per call, however many tasks.
	probes := 0
	counting := func(context.Context, config.ModelConfig) (bool, string) { probes++; return true, "" }
	if _, err := routeTasks(models, []string{light, light, light}, nil, "models.toml", counting, nil); err != nil {
		t.Fatal(err)
	}
	if probes != 1 {
		t.Errorf("probes = %d, want 1 (memoized per model)", probes)
	}
}

// TestRouteTasksFreeSlot: a pick at its max_concurrent cap routes to the
// first free same-tier sibling instead of queueing; tasks inside the same
// call count against the cap too.
func TestRouteTasksFreeSlot(t *testing.T) {
	availFn := func(_ context.Context, mc config.ModelConfig) (bool, string) { return true, "" }

	t.Run("saturated pinned model routes to a free sibling", func(t *testing.T) {
		models := []config.ModelConfig{
			{Name: "a", Tier: 1, MaxConcurrent: 1},
			{Name: "b", Tier: 1},
		}
		busy := func(m config.ModelConfig) int {
			if m.Name == "a" {
				return 1
			}
			return 0
		}
		routes, err := routeTasks(models, []string{"task"}, []modelPin{{"a", 0}}, "models.toml", availFn, busy)
		if err != nil {
			t.Fatal(err)
		}
		if routes[0].mc.Name != "b" {
			t.Errorf("model = %q, want b", routes[0].mc.Name)
		}
		if !strings.Contains(routes[0].note, "slots full") {
			t.Errorf("note = %q, want it containing slots full", routes[0].note)
		}
	})

	t.Run("tasks in the same call count against the cap", func(t *testing.T) {
		models := []config.ModelConfig{
			{Name: "a", Tier: 1, MaxConcurrent: 2},
			{Name: "b", Tier: 1},
		}
		routes, err := routeTasks(models, []string{"t1", "t2", "t3"}, []modelPin{{"a", 0}}, "models.toml", availFn, nil)
		if err != nil {
			t.Fatal(err)
		}
		if routes[0].mc.Name != "a" || routes[1].mc.Name != "a" {
			t.Errorf("first two = %q, %q, want a, a", routes[0].mc.Name, routes[1].mc.Name)
		}
		if routes[2].mc.Name != "b" {
			t.Errorf("third = %q, want b", routes[2].mc.Name)
		}
		if !strings.Contains(routes[2].note, "slots full") {
			t.Errorf("third note = %q, want it containing slots full", routes[2].note)
		}
	})
}

// TestRouteTasksPool: pool members share work evenly — a pinned task on a
// pool member lands on the least-loaded member (file order breaking ties),
// and auto routing through a pool alternates instead of filling the first
// member. Models without a pool keep fill-first behavior.
func TestRouteTasksPool(t *testing.T) {
	availFn := func(_ context.Context, mc config.ModelConfig) (bool, string) { return true, "" }
	poolAB := []config.ModelConfig{
		{Name: "a", Tier: 1, Pool: "qwen", MaxConcurrent: 2},
		{Name: "b", Tier: 1, Pool: "qwen", MaxConcurrent: 2},
	}

	t.Run("pinned tasks alternate across the pool", func(t *testing.T) {
		routes, err := routeTasks(poolAB, []string{"t1", "t2", "t3", "t4"}, []modelPin{{"a", 0}}, "models.toml", availFn, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := routes[0].mc.Name + routes[1].mc.Name + routes[2].mc.Name + routes[3].mc.Name
		if got != "abab" {
			t.Errorf("models = %q, want abab", got)
		}
		if !strings.Contains(routes[1].note, "ran on b (pool qwen)") {
			t.Errorf("note = %q, want it naming the pool member", routes[1].note)
		}
	})

	t.Run("busy on one member sheds to the idle one", func(t *testing.T) {
		busy := func(m config.ModelConfig) int {
			if m.Name == "a" {
				return 1
			}
			return 0
		}
		routes, err := routeTasks(poolAB, []string{"t1"}, []modelPin{{"a", 0}}, "models.toml", availFn, busy)
		if err != nil {
			t.Fatal(err)
		}
		if routes[0].mc.Name != "b" {
			t.Errorf("model = %q, want b", routes[0].mc.Name)
		}
	})

	t.Run("auto routing alternates through the pool", func(t *testing.T) {
		models := []config.ModelConfig{
			{Name: "a", Tier: 2, Pool: "qwen", MaxConcurrent: 2},
			{Name: "b", Tier: 2, Pool: "qwen", MaxConcurrent: 2},
			{Name: "fast", Tier: 1},
		}
		heavy := "refactor the parser; debug and investigate the root cause across a.go, b.go, c.go"
		routes, err := routeTasks(models, []string{heavy, heavy, heavy, heavy}, []modelPin{{"auto", 0}}, "models.toml", availFn, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := routes[0].mc.Name + routes[1].mc.Name + routes[2].mc.Name + routes[3].mc.Name
		if got != "abab" {
			t.Errorf("models = %q, want abab", got)
		}
		if !strings.HasPrefix(routes[0].note, "[auto → a") || !strings.HasPrefix(routes[1].note, "[auto → b") {
			t.Errorf("notes = %q, %q; want auto notes naming the member used", routes[0].note, routes[1].note)
		}
	})

	t.Run("models without a pool keep fill-first behavior", func(t *testing.T) {
		models := []config.ModelConfig{
			{Name: "a", Tier: 1, MaxConcurrent: 2},
			{Name: "b", Tier: 1},
		}
		routes, err := routeTasks(models, []string{"t1", "t2", "t3", "t4"}, []modelPin{{"a", 0}}, "models.toml", availFn, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := routes[0].mc.Name + routes[1].mc.Name + routes[2].mc.Name + routes[3].mc.Name
		if got != "aabb" {
			t.Errorf("models = %q, want aabb (fill first, then spill)", got)
		}
	})
}

// TestDelegateVerifyPasses: a passing --verify check keeps the done status
// and appends the verified note to the terse result.
func TestDelegateVerifyPasses(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	_, args := setup(t, f)

	var out strings.Builder
	err := runDelegate(append(args, "--verify", "true", "--task", "build the thing"), &out)
	if err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	got := out.String()
	for _, want := range []string{"w1 done ", "[verified: `true` passed"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

// TestDelegateVerifyFailsWorker: a failed check on a single-task run flips
// the done worker to failed (per-worker judging), with the check's output
// excerpted into the terse result and the registry.
func TestDelegateVerifyFailsWorker(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setup(t, f)

	var out strings.Builder
	err := runDelegate(append(args, "--verify", "echo nope-from-check; exit 1",
		"--escalate=false", "--task", "build the thing"), &out)
	if err == nil {
		t.Fatalf("want error, out = %s", out.String())
	}
	got := out.String()
	for _, want := range []string{
		"w1 failed ",
		"[verify FAILED: `echo nope-from-check; exit 1` exit 1",
		"nope-from-check",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 1 || workers[0].Status != "failed" {
		t.Errorf("workers = %+v", workers)
	}
}

// TestDelegateVerifySkippedWhenUnchanged: the check judges the tree the
// worker left behind — if the worker changed nothing (read-only task),
// running the project's check is pure waste. Fingerprint unchanged means
// the check is skipped entirely: the done status stands and the terse
// result never mentions the check, even when it would have failed.
func TestDelegateVerifySkippedWhenUnchanged(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	stateDir, args := setup(t, f)
	repo := gitRepoDir(t)
	// setup's --dir is args[3]; override with the git repo.
	for i, a := range args {
		if a == "--dir" {
			args[i+1] = repo
		}
	}

	var out strings.Builder
	err := runDelegate(append(args, "--verify", "exit 1",
		"--escalate=false", "--task", "read the code and report"), &out)
	if err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "w1 done ") {
		t.Errorf("output = %q", got)
	}
	if strings.Contains(got, "verify") {
		t.Errorf("output mentions the skipped check: %q", got)
	}
	events, _ := (&registry.Registry{Path: filepath.Join(stateDir, "workers.jsonl")}).Load()
	workers := registry.Reduce(events)
	if len(workers) != 1 || workers[0].Status != "done" {
		t.Errorf("workers = %+v", workers)
	}
}

// TestDelegateVerifyEscalates: a check that fails the first time and passes
// the second drives cheap→strong escalation; the escalated worker is told
// that a previous attempt left the project failing its check.
func TestDelegateVerifyEscalates(t *testing.T) {
	cheap := &fakeOpencode{mode: "done"}
	strong := &fakeOpencode{mode: "done"}
	srvCheap := httptest.NewServer(cheap.handler())
	srvStrong := httptest.NewServer(strong.handler())
	t.Cleanup(srvCheap.Close)
	t.Cleanup(srvStrong.Close)
	stateDir := t.TempDir()
	toml := "[models.cheap]\nendpoint = \"" + srvCheap.URL + "\"\nmodel = \"p/cheap\"\n" +
		"[models.strong]\nendpoint = \"" + srvStrong.URL + "\"\nmodel = \"p/strong\"\n"
	if err := os.WriteFile(filepath.Join(stateDir, "models.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	// Fails while .count is 0 (first run), passes once it is 1: the
	// counter file lives in --dir, which is where the check runs.
	dir := t.TempDir()
	check := "n=$(cat .count 2>/dev/null || echo 0); echo $((n+1)) > .count; [ \"$n\" -ge 1 ]"
	args := []string{"--state-dir", stateDir, "--dir", dir, "--model", "cheap",
		"--verify", check, "--task", "fix the thing"}

	var out strings.Builder
	if err := runDelegate(args, &out); err != nil {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	got := out.String()
	for _, want := range []string{"escalated from cheap", "[verified:"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	body, _ := strong.lastPrompt.Load().(string)
	if !strings.Contains(body, "failing its check") {
		t.Errorf("escalated prompt missing the verify-failure context: %q", body)
	}
}

// TestDelegateVerifyFromProjectFile: with no --verify flag the project's
// .strawboss.toml supplies the check; --verify off disables it entirely.
func TestDelegateVerifyFromProjectFile(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	_, args := setup(t, f)
	dir := t.TempDir()
	for i, a := range args {
		if a == "--dir" {
			args[i+1] = dir
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".strawboss.toml"), []byte("verify = \"exit 1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	err := runDelegate(append(args, "--escalate=false", "--task", "build the thing"), &out)
	if err == nil {
		t.Fatalf("want error, out = %s", out.String())
	}
	if !strings.Contains(out.String(), "[verify FAILED: `exit 1`") {
		t.Errorf("output = %q", out.String())
	}

	// --verify off skips the project file's check.
	out.Reset()
	if err := runDelegate(append(args, "--verify", "off", "--escalate=false", "--task", "build it again"), &out); err != nil {
		t.Fatalf("verify off: err = %v, out = %s", err, out.String())
	}
	if strings.Contains(out.String(), "verify") {
		t.Errorf("verify off still mentioned the check: %q", out.String())
	}
}

// TestTimeoutFor: explicit --timeout > model's timeout > default.
func TestTimeoutFor(t *testing.T) {
	tests := []struct {
		name  string
		flag  time.Duration
		model config.ModelConfig
		want  time.Duration
	}{
		{"no flag, unset model value: default", 0, config.ModelConfig{}, defaultWorkerTimeout},
		{"no flag, model value set: model", 0, config.ModelConfig{Timeout: 40 * time.Minute}, 40 * time.Minute},
		{"flag beats model value", 300 * time.Millisecond, config.ModelConfig{Timeout: 40 * time.Minute}, 300 * time.Millisecond},
		{"flag with unset model value", time.Minute, config.ModelConfig{}, time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := timeoutFor(tt.flag, tt.model); got != tt.want {
				t.Errorf("timeoutFor(%v, %+v) = %v, want %v", tt.flag, tt.model, got, tt.want)
			}
		})
	}
}

// TestDelegateVerifyBatch: parallel tasks share one directory, so the check
// runs once after all of them; a failure cannot blame a worker, so their
// statuses stand and the call as a whole fails.
func TestDelegateVerifyBatch(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	_, args := setup(t, f)

	var out strings.Builder
	err := runDelegate(append(args, "--verify", "exit 1",
		"--task", "task alpha", "--task", "task beta"), &out)
	if err == nil {
		t.Fatalf("want error, out = %s", out.String())
	}
	got := out.String()
	for _, want := range []string{"w1 done", "w2 done", "after all 2 workers"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

// TestDelegateVerifyBadProjectFile: a broken .strawboss.toml is an error
// before anything spawns — silently skipping the check would pass off
// unverified work as verified.
func TestDelegateVerifyBadProjectFile(t *testing.T) {
	f := &fakeOpencode{mode: "done"}
	_, args := setup(t, f)
	dir := t.TempDir()
	for i, a := range args {
		if a == "--dir" {
			args[i+1] = dir
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".strawboss.toml"), []byte("bogus = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := runDelegate(append(args, "--task", "build the thing"), &out)
	if err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("err = %v, out = %s", err, out.String())
	}
	if n := f.created.Load(); n != 0 {
		t.Errorf("sessions created = %d, want 0", n)
	}
}
