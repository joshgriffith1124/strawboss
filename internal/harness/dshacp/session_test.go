package dshacp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/harness"
)

// The fixture is a real session.jsonl captured from dsh-acp-demo
// 0.1.1-rc.2, kept so pre-0.2 session logs still replay (one turn: bash tool call → errored tool result → final
// text; per-step usage 900/40 and 1000/12).
const fixtureSession = "bbe8a47e-16af-4aa1-aafc-b7a0d1ba19e3"

func fixturePath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadSessionFixture(t *testing.T) {
	info, err := ReadSession(fixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if info.Usage.InputTokens != 1900 || info.Usage.OutputTokens != 52 {
		t.Errorf("usage = %+v, want 1900/52", info.Usage)
	}
	if info.LastText != "Created dsh-spike.txt with the expected content." {
		t.Errorf("last text = %q", info.LastText)
	}
	if info.FinishReason != "stop" {
		t.Errorf("finish = %q", info.FinishReason)
	}
	if !info.TurnEnded || info.EndReason != "completed" {
		t.Errorf("turn end = %v %q", info.TurnEnded, info.EndReason)
	}
}

func TestFindSessionLog(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "--some-mangled-cwd--", "ses_x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := FindSessionLog(root, "ses_x")
	if err != nil || !strings.HasSuffix(got, filepath.Join("ses_x", "session.jsonl")) {
		t.Errorf("got %q err %v", got, err)
	}
	if _, err := FindSessionLog(root, "ses_missing"); err == nil {
		t.Error("want error for unknown session")
	}

	// Per-worker persistence subtrees put logs one level deeper.
	deep := filepath.Join(root, "w-123-abc", "--mangled--", "ses_deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "session.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = FindSessionLog(root, "ses_deep")
	if err != nil || !strings.HasSuffix(got, filepath.Join("ses_deep", "session.jsonl")) {
		t.Errorf("deep: got %q err %v", got, err)
	}

	// dsh 0.2 names the log session.v4.jsonl.
	v4 := filepath.Join(root, "w-456-def", "--mangled--", fixtureV4Session)
	if err := os.MkdirAll(v4, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v4, "session.v4.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = FindSessionLog(root, fixtureV4Session)
	if err != nil || !strings.HasSuffix(got, filepath.Join(fixtureV4Session, "session.v4.jsonl")) {
		t.Errorf("v4: got %q err %v", got, err)
	}
}

// The v4 fixture is a real session.v4.jsonl from dsh 0.2.1-rc.2 against
// deepseek-v4.1-flash with reasoning high (paths rewritten to /work): a
// failing `cat`, an ls check, a write, a read-back, the final answer —
// five model steps, two of them carrying reasoning blocks.
const fixtureV4Session = "1993b32c-8d81-4b33-8433-f475ec3bdd8d"

func TestReadSessionV4Fixture(t *testing.T) {
	info, err := ReadSession(filepath.Join("testdata", "session.v4.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	want := harness.Usage{InputTokens: 11668, CacheReadTokens: 18432, OutputTokens: 410}
	if info.Usage != want {
		t.Errorf("usage = %+v, want %+v", info.Usage, want)
	}
	if !strings.HasPrefix(info.LastText, "`cat missing.txt` failed with exit code 1") {
		t.Errorf("last text = %q", info.LastText)
	}
	if info.FinishReason != "stop" {
		t.Errorf("finish = %q", info.FinishReason)
	}
	if !info.TurnEnded || info.EndReason != "completed" {
		t.Errorf("turn end = %v %q", info.TurnEnded, info.EndReason)
	}

	// One usage item per model step (the TUI counts them as steps), the
	// reasoning blocks surface as reasoning events, tool calls as tool.
	data, err := os.ReadFile(filepath.Join("testdata", "session.v4.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var cum harness.Usage
	counts := map[string]int{}
	for _, line := range strings.SplitAfter(string(data), "\n") {
		for _, it := range parseLine([]byte(line), &cum, nil) {
			switch {
			case it.Event != nil:
				counts[it.Event.Kind]++
			case it.Usage != nil:
				counts["usage"]++
			}
		}
	}
	if counts["usage"] != 5 || counts["reasoning"] != 2 || counts["tool"] != 4 || counts["text"] != 3 {
		t.Errorf("item counts = %v", counts)
	}
}

// v4 flags a failed tool on the tool message itself.
func TestParseV4ToolError(t *testing.T) {
	line := `{"type":"tool/result","data":{"message":{"role":"tool","isError":true,"content":[{"type":"text","text":"Error: invalid arguments"}]}}}`
	items := parseLine([]byte(line), &harness.Usage{}, nil)
	if len(items) != 1 || items[0].Event == nil || items[0].Event.Kind != "error" || items[0].Event.Text != "Error: invalid arguments" {
		t.Errorf("items = %+v", items)
	}
	ok := `{"type":"tool/result","data":{"message":{"role":"tool","isError":false,"content":[{"type":"text","text":"fine"}]}}}`
	if items := parseLine([]byte(ok), &harness.Usage{}, nil); len(items) != 0 {
		t.Errorf("non-error result produced %+v", items)
	}
}

// TestTailSessionIncremental writes the fixture in two halves and checks
// the tailer emits transcript events, cumulative usage, and terminates at
// turn/end.
func TestTailSessionIncremental(t *testing.T) {
	data, err := os.ReadFile(fixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	root := t.TempDir()
	dir := filepath.Join(root, "proj", fixtureSession)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session.jsonl")
	half := len(lines) / 2
	if err := os.WriteFile(path, []byte(strings.Join(lines[:half], "")), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ch := TailSession(ctx, root, fixtureSession, 50*time.Millisecond)

	go func() {
		time.Sleep(200 * time.Millisecond)
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		f.WriteString(strings.Join(lines[half:], ""))
		f.Close()
	}()

	var kinds []string
	var lastUsage, lastCtx int
	ended := false
	for it := range ch {
		switch {
		case it.Event != nil:
			kinds = append(kinds, it.Event.Kind)
		case it.Usage != nil:
			lastUsage = it.Usage.OutputTokens
			lastCtx = it.Ctx
		case it.TurnEnded:
			ended = true
		}
	}
	if !ended {
		t.Error("tailer did not see turn/end")
	}
	if lastUsage != 52 {
		t.Errorf("cumulative output = %d, want 52", lastUsage)
	}
	if lastCtx != 1000 {
		t.Errorf("last step ctx = %d, want 1000", lastCtx)
	}
	joined := strings.Join(kinds, ",")
	// tool call, errored tool result, then the final text deltas.
	for _, want := range []string{"tool", "error", "text"} {
		if !strings.Contains(joined, want) {
			t.Errorf("kinds %v missing %q", kinds, want)
		}
	}
}
