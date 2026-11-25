package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDelegateArgv(t *testing.T) {
	s := &mcpServer{dir: "/proj"}
	type task = struct {
		Task  string `json:"task"`
		Model string `json:"model,omitempty"`
		Role  string `json:"role,omitempty"`
	}
	tests := []struct {
		name    string
		args    delegateArgs
		want    []string
		wantDir string
		wantErr string
	}{
		{
			name:    "single auto task",
			args:    delegateArgs{Tasks: []task{{Task: "fix it"}}},
			want:    []string{"delegate", "--dir", "/proj", "--model", "auto", "--task", "fix it"},
			wantDir: "/proj",
		},
		{
			name: "models are per task, roles cleared where unset",
			args: delegateArgs{Tasks: []task{{Task: "a", Model: "fast-local"}, {Task: "b", Role: "architect"}}},
			want: []string{"delegate", "--dir", "/proj",
				"--model", "fast-local", "--role", "none", "--task", "a",
				"--model", "auto", "--role", "architect", "--task", "b"},
			wantDir: "/proj",
		},
		{
			name: "options and relative dir",
			args: delegateArgs{Tasks: []task{{Task: "a"}}, Dir: "sub", Worktree: true, Timeout: "5m", Pipeline: "build"},
			want: []string{"delegate", "--dir", "/proj/sub", "--worktree", "--timeout", "5m", "--pipeline", "build",
				"--model", "auto", "--task", "a"},
			wantDir: "/proj/sub",
		},
		{name: "no tasks", args: delegateArgs{}, wantErr: "tasks is empty"},
		{name: "empty prompt", args: delegateArgs{Tasks: []task{{Task: "a"}, {}}}, wantErr: "task 2 has an empty prompt"},
		{name: "bad timeout", args: delegateArgs{Tasks: []task{{Task: "a"}}, Timeout: "soon"}, wantErr: `timeout "soon"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, dir, err := s.delegateArgv(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("argv =\n %q\nwant\n %q", got, tt.want)
			}
			if dir != tt.wantDir {
				t.Errorf("dir = %q, want %q", dir, tt.wantDir)
			}
		})
	}
}

// syncBuf is a goroutine-safe output sink for the server under test.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuf) lines(t *testing.T) map[string]map[string]any {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]map[string]any{}
	for _, l := range strings.Split(strings.TrimSpace(w.b.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad output line %q: %v", l, err)
		}
		id, _ := json.Marshal(m["id"])
		out[string(id)] = m
	}
	return out
}

func TestMCPServe(t *testing.T) {
	var calls [][]string
	var envSeen []string
	out := &syncBuf{}
	s := &mcpServer{
		dir: "/proj",
		env: []string{"STRAWBOSS_RUN=run-1"},
		out: out,
		run: func(ctx context.Context, dir string, env, args []string) (string, bool) {
			calls = append(calls, args)
			envSeen = env
			if args[0] == "models" {
				return "fast-local  up", true
			}
			return "w1 done: fixed it\nlog: /x.log", true
		},
	}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"delegate","arguments":{"tasks":[{"task":"fix it"}]}}}`,
		`not json`,
		`{"jsonrpc":"2.0","id":"x","method":"bogus"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"delegate","arguments":{"tasks":[]}}}`,
	}, "\n")
	if err := s.serve(strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	got := out.lines(t)

	init := got["1"]["result"].(map[string]any)
	if init["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want the client's", init["protocolVersion"])
	}
	tools := got["2"]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 2 {
		t.Errorf("tools/list returned %d tools, want 2", len(tools))
	}
	res := got["3"]["result"].(map[string]any)
	if res["isError"] != false || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "w1 done") {
		t.Errorf("delegate result = %v", res)
	}
	if len(calls) != 1 || calls[0][0] != "delegate" {
		t.Errorf("runner calls = %q, want one delegate", calls)
	}
	if !reflect.DeepEqual(envSeen, []string{"STRAWBOSS_RUN=run-1"}) {
		t.Errorf("env = %q, want the run id passed through", envSeen)
	}
	if got["null"]["error"].(map[string]any)["code"] != float64(-32700) {
		t.Errorf("parse error reply = %v", got["null"])
	}
	if got[`"x"`]["error"].(map[string]any)["code"] != float64(-32601) {
		t.Errorf("unknown method reply = %v", got[`"x"`])
	}
	for _, id := range []string{"4", "5"} {
		if got[id]["result"].(map[string]any)["isError"] != true {
			t.Errorf("call %s: want an isError result, got %v", id, got[id])
		}
	}
	if len(got) != 7 {
		t.Errorf("got %d replies, want 7 (notification answered?)", len(got))
	}
}

func TestMCPCancel(t *testing.T) {
	out := &syncBuf{}
	started := make(chan struct{})
	s := &mcpServer{
		dir: "/proj",
		out: out,
		run: func(ctx context.Context, dir string, env, args []string) (string, bool) {
			close(started)
			select {
			case <-ctx.Done():
				return "aborted", false
			case <-time.After(5 * time.Second):
				return "ran to completion", true
			}
		},
	}
	r, w := io.Pipe()
	done := make(chan error)
	go func() { done <- s.serve(r) }()
	w.Write([]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"delegate","arguments":{"tasks":[{"task":"a"}]}}}` + "\n"))
	<-started
	w.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}` + "\n"))
	w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	res := out.lines(t)["7"]["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "aborted") {
		t.Errorf("cancelled call result = %v, want aborted", res)
	}
}
