package main

// strawboss mcp: a stdio MCP server that exposes delegate (and models) as
// tools, so a supervisor hosted elsewhere — e.g. a Claude Code session in
// kandev — can delegate without a Bash allowlist entry.
//
// Each tool call re-executes this binary's own subcommand, so the MCP path
// is exactly the CLI path: same routing, escalation, verify, registry
// events, and the same terse result (invariant 3). The server only frames
// it as JSON-RPC.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/live"
)

// mcpProtocols are the MCP revisions this server speaks; it answers with
// the client's version when listed, else the newest.
var mcpProtocols = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// delegateArgs is the delegate tool's input. One entry per task; tasks run
// in parallel, exactly like repeated --task flags.
type delegateArgs struct {
	Tasks []struct {
		Task  string `json:"task"`
		Model string `json:"model,omitempty"`
		Role  string `json:"role,omitempty"`
	} `json:"tasks"`
	Pipeline string `json:"pipeline,omitempty"`
	Dir      string `json:"dir,omitempty"`
	Worktree bool   `json:"worktree,omitempty"`
	Timeout  string `json:"timeout,omitempty"`
}

// mcpServer holds what every tool call needs. run executes a subcommand of
// this binary and returns its combined output and whether it succeeded;
// tests swap it out.
type mcpServer struct {
	dir   string
	run   func(ctx context.Context, dir string, env []string, args []string) (string, bool)
	env   []string
	out   io.Writer
	outMu sync.Mutex

	mu      sync.Mutex
	pending map[string]context.CancelFunc
	wg      sync.WaitGroup
}

func runMCP(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dir := fs.String("dir", "", "default worker directory for tool calls (default: current directory)")
	stateDir := fs.String("state-dir", "", "state directory (default ~/.strawboss)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("mcp: %w", err)
		}
		*dir = wd
	}
	if *stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("mcp: %w", err)
		}
		*stateDir = filepath.Join(home, ".strawboss")
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("mcp: locating own binary: %w", err)
	}
	// STRAWBOSS_RUN marks the caller as a supervisor: delegate then refuses
	// metered models named by --model (only roles reach them), and the
	// workers land in this project's run so a TUI in the same directory
	// replays them. A client-set value wins.
	env := []string{}
	if os.Getenv("STRAWBOSS_RUN") == "" {
		runID, err := live.RunID(*stateDir, *dir, false)
		if err != nil {
			runID = fmt.Sprintf("run-%d", time.Now().UnixNano())
		}
		env = append(env, "STRAWBOSS_RUN="+runID)
	}
	s := &mcpServer{dir: *dir, env: env, out: stdout, run: execSelf(exe)}
	return s.serve(stdin)
}

// execSelf runs `exe <args…>` and returns its combined output. Killing the
// context aborts it; delegate turns that into aborted workers, not orphans.
func execSelf(exe string) func(context.Context, string, []string, []string) (string, bool) {
	return func(ctx context.Context, dir string, env []string, args []string) (string, bool) {
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 30 * time.Second
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		if err != nil && buf.Len() == 0 {
			buf.WriteString(err.Error())
		}
		return buf.String(), err == nil
	}
}

func (s *mcpServer) serve(in io.Reader) error {
	if s.pending == nil {
		s.pending = map[string]context.CancelFunc{}
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m rpcMsg
		if err := json.Unmarshal(line, &m); err != nil {
			s.send(rpcMsg{ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		s.handle(m)
	}
	// stdin closed: the client is gone. Abort in-flight calls and let them
	// wind down so workers are not orphaned.
	s.mu.Lock()
	for _, cancel := range s.pending {
		cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
	if err := sc.Err(); err != nil {
		return fmt.Errorf("mcp: reading stdin: %w", err)
	}
	return nil
}

func (s *mcpServer) handle(m rpcMsg) {
	isRequest := len(m.ID) > 0
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		ver := mcpProtocols[0]
		for _, v := range mcpProtocols {
			if v == p.ProtocolVersion {
				ver = v
			}
		}
		s.reply(m.ID, map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "strawboss", "version": version},
		})
	case "ping":
		s.reply(m.ID, map[string]any{})
	case "tools/list":
		s.reply(m.ID, map[string]any{"tools": mcpTools()})
	case "tools/call":
		// Calls run concurrently: a delegate blocks for minutes and must
		// not stall pings, cancellations, or a parallel call.
		ctx, cancel := context.WithCancel(context.Background())
		key := string(m.ID)
		s.mu.Lock()
		s.pending[key] = cancel
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.pending, key)
				s.mu.Unlock()
				cancel()
			}()
			s.reply(m.ID, s.callTool(ctx, m.Params))
		}()
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		s.mu.Lock()
		if cancel, ok := s.pending[string(p.RequestID)]; ok {
			cancel()
		}
		s.mu.Unlock()
	default:
		if isRequest {
			s.send(rpcMsg{ID: m.ID, Error: &rpcError{-32601, "method not found: " + m.Method}})
		}
		// Other notifications (initialized, roots changes) need no answer.
	}
}

// callTool runs one tool and returns an MCP CallToolResult. Tool failures
// are results with isError, not JSON-RPC errors, so the model sees them.
func (s *mcpServer) callTool(ctx context.Context, raw json.RawMessage) map[string]any {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return toolResult("bad tools/call params: "+err.Error(), false)
	}
	switch p.Name {
	case "delegate":
		var a delegateArgs
		if len(p.Arguments) > 0 {
			if err := json.Unmarshal(p.Arguments, &a); err != nil {
				return toolResult("bad delegate arguments: "+err.Error(), false)
			}
		}
		argv, dir, err := s.delegateArgv(a)
		if err != nil {
			return toolResult(err.Error(), false)
		}
		return toolResult(s.run(ctx, dir, s.env, argv))
	case "models":
		return toolResult(s.run(ctx, s.dir, s.env, []string{"models"}))
	default:
		return toolResult("unknown tool: "+p.Name, false)
	}
}

// delegateArgv maps tool arguments onto delegate's flags. --model is
// sticky, so every task gets its own (auto when unset); --role likewise
// whenever any task names one, with "none" clearing it for the rest.
func (s *mcpServer) delegateArgv(a delegateArgs) ([]string, string, error) {
	if len(a.Tasks) == 0 {
		return nil, "", errors.New("delegate: tasks is empty — give at least one {\"task\": \"…\"}")
	}
	dir := s.dir
	if a.Dir != "" {
		dir = a.Dir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(s.dir, dir)
		}
	}
	argv := []string{"delegate", "--dir", dir}
	if a.Worktree {
		argv = append(argv, "--worktree")
	}
	if a.Timeout != "" {
		if _, err := time.ParseDuration(a.Timeout); err != nil {
			return nil, "", fmt.Errorf("delegate: timeout %q: %w", a.Timeout, err)
		}
		argv = append(argv, "--timeout", a.Timeout)
	}
	if a.Pipeline != "" {
		argv = append(argv, "--pipeline", a.Pipeline)
	}
	anyRole := false
	for _, t := range a.Tasks {
		if t.Role != "" {
			anyRole = true
		}
	}
	for i, t := range a.Tasks {
		if t.Task == "" {
			return nil, "", fmt.Errorf("delegate: task %d has an empty prompt", i+1)
		}
		model := t.Model
		if model == "" {
			model = "auto"
		}
		argv = append(argv, "--model", model)
		if anyRole {
			role := t.Role
			if role == "" {
				role = "none"
			}
			argv = append(argv, "--role", role)
		}
		argv = append(argv, "--task", t.Task)
	}
	return argv, dir, nil
}

func toolResult(text string, ok bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": !ok,
	}
}

func mcpTools() []map[string]any {
	return []map[string]any{
		{
			"name": "delegate",
			"description": "Run coding tasks on local AI workers (strawboss). Tasks in one call run in parallel. " +
				"Blocks until all finish; returns per worker: id, status, a short summary, and the full-log path. " +
				"Leave model unset (auto) to route by task weight; call the models tool to see what is up. " +
				"Metered frontier models are reachable only through a role. Use worktree for tasks that touch overlapping files.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"tasks"},
				"properties": map[string]any{
					"tasks": map[string]any{
						"type":     "array",
						"minItems": 1,
						"items": map[string]any{
							"type":     "object",
							"required": []string{"task"},
							"properties": map[string]any{
								"task":  map[string]any{"type": "string", "description": "the worker's prompt: self-contained, naming files and the acceptance check"},
								"model": map[string]any{"type": "string", "description": "models.toml entry name, or auto (default)"},
								"role":  map[string]any{"type": "string", "description": "roles.toml role (e.g. architect, reviewer)"},
							},
						},
					},
					"pipeline": map[string]any{"type": "string", "description": "roles.toml pipeline to run every task through"},
					"dir":      map[string]any{"type": "string", "description": "worker working directory (default: the server's directory)"},
					"worktree": map[string]any{"type": "boolean", "description": "run each worker in its own git worktree on a strawboss/* branch"},
					"timeout":  map[string]any{"type": "string", "description": "per-attempt deadline, e.g. 20m (default: the model's)"},
				},
			},
		},
		{
			"name":        "models",
			"description": "List strawboss worker models: tier, availability, and busy slots right now.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}

func (s *mcpServer) reply(id json.RawMessage, result any) {
	s.send(rpcMsg{ID: id, Result: result})
}

func (s *mcpServer) send(m rpcMsg) {
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		b, _ = json.Marshal(rpcMsg{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{-32603, "encoding result: " + err.Error()}})
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	s.out.Write(append(b, '\n'))
}
