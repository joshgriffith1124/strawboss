package live

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/joshgriffith1124/strawboss/internal/config"
	"github.com/joshgriffith1124/strawboss/internal/harness/opencode"
	"github.com/joshgriffith1124/strawboss/internal/supervisor"
	"github.com/joshgriffith1124/strawboss/internal/ui"
)

func tok(in, cacheRead, cacheWrite int) opencode.Tokens {
	t := opencode.Tokens{Input: in}
	t.Cache.Read = cacheRead
	t.Cache.Write = cacheWrite
	return t
}

func TestOpencodeCtx(t *testing.T) {
	assistant := func(id string, toks opencode.Tokens) opencode.Message {
		var m opencode.Message
		m.Info.ID, m.Info.Role, m.Info.Tokens = id, "assistant", toks
		return m
	}
	user := func(id string) opencode.Message {
		var m opencode.Message
		m.Info.ID, m.Info.Role = id, "user"
		return m
	}
	tests := []struct {
		name string
		msgs []opencode.Message
		want int
	}{
		{"no messages", nil, 0},
		{"only user messages", []opencode.Message{user("u1"), user("u2")}, 0},
		{"last assistant with tokens wins", []opencode.Message{
			user("u1"),
			assistant("a1", tok(1000, 200, 30)),
			user("u2"),
			assistant("a2", tok(2000, 400, 50)),
		}, 2450},
		{"streaming last assistant falls back to previous", []opencode.Message{
			assistant("a1", tok(1000, 200, 30)),
			assistant("a2", tok(0, 0, 0)),
		}, 1230},
		{"zero-token assistant only", []opencode.Message{assistant("a1", tok(0, 0, 0))}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := opencodeCtx(tt.msgs); got != tt.want {
				t.Errorf("opencodeCtx() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestPollWorkersUsesSlotRates: a model configured with Metrics reads the
// server's live /slots counters once per poll; the model rate is their sum
// and two open workers split it evenly, replacing usage-delta estimates.
func TestPollWorkersUsesSlotRates(t *testing.T) {
	var slotHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, _ *http.Request) {
		slotHits.Add(1)
		fmt.Fprint(w, `[{"id":0,"state":"decoding","is_processing":true,"tok_s":120.5},{"id":1,"state":"decoding","is_processing":true,"tok_s":80.25}]`)
	})
	mux.HandleFunc("GET /session/status", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"ses_a":{"type":"busy"},"ses_b":{"type":"busy"}}`)
	})
	mux.HandleFunc("GET /api/session/{sid}", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"ses_a","tokens":{"input":100,"output":50,"reasoning":0,"cache":{"read":0,"write":0}}}}`)
	})
	mux.HandleFunc("GET /session/{sid}/message", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	models := []config.ModelConfig{{
		Name: "m1", Endpoint: srv.URL, Model: "p/x", Harness: "opencode", Metrics: srv.URL,
		MaxConcurrent: 2,
	}}
	o := New(&supervisor.Driver{}, models, t.TempDir())
	o.RunID = "r1"
	o.mu.Lock()
	o.workerSession["w1"], o.workerModel["w1"], o.unfinished["w1"] = "ses_a", "m1", true
	o.workerSession["w2"], o.workerModel["w2"], o.unfinished["w2"] = "ses_b", "m1", true
	o.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.pollWorkers(ctx)

	msgs := drainUntil(t, o.Feed(), 5*time.Second, func(m tea.Msg) bool {
		_, ok := m.(ui.ModelStatMsg)
		return ok
	})

	var stat *ui.ModelStatMsg
	usage := map[string]ui.WorkerUsageMsg{}
	for _, m := range msgs {
		switch msg := m.(type) {
		case ui.ModelStatMsg:
			stat = &msg
		case ui.WorkerUsageMsg:
			usage[msg.ID] = msg
		}
	}
	if stat == nil || stat.Name != "m1" {
		t.Fatalf("model stat = %+v", stat)
	}
	if stat.TokSec != 200.75 {
		t.Errorf("model tok/s = %v, want server sum 200.75", stat.TokSec)
	}
	if stat.Active != 2 {
		t.Errorf("active = %d, want 2", stat.Active)
	}
	if stat.Slots != 2 {
		t.Errorf("slots = %d, want the configured max_concurrent 2", stat.Slots)
	}
	for _, wid := range []string{"w1", "w2"} {
		u, ok := usage[wid]
		if !ok {
			t.Fatalf("no usage msg for %s", wid)
		}
		if !u.LiveTokSSet {
			t.Errorf("%s LiveTokSSet = false, want the server rate", wid)
		}
		if u.LiveTokS != 100.375 {
			t.Errorf("%s live tok/s = %v, want 100.375 (half of 200.75)", wid, u.LiveTokS)
		}
	}
	if got := slotHits.Load(); got != 1 {
		t.Errorf("/slots hits = %d, want 1 per poll for the model", got)
	}
}
