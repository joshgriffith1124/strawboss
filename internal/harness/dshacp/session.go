package dshacp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/harness"
	"github.com/joshgriffith1124/strawboss/internal/textutil"
)

// The dsh session log (uncompressed) is the worker's whole observable
// life: assistant output, tool calls/results, per-request usage, turn
// boundaries. Both the TUI transcript and Usage/Result detail come from
// here. Two formats: dsh 0.2's session.v4.jsonl, which writes each model
// step as ONE assistant/message record when the step completes (content
// blocks, usage, and the raw stream folded in), and dsh 0.1's
// session.jsonl, which streamed assistant/chunk deltas line by line —
// still parsed so older sessions replay.

// sessionEvent is one line of a session log.
type sessionEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type chunkData struct {
	Chunk struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Name   string `json:"name"`
		Usage  struct{ InputTokens, OutputTokens, CacheReadTokens int }
		Reason struct {
			Kind string `json:"kind"`
		} `json:"reason"`
	} `json:"chunk"`
}

type toolCallData struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type messageData struct {
	Message struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			IsError bool   `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"content"`
	} `json:"message"`
	Error json.RawMessage `json:"error"`
}

// assistantMessageData is a v4 assistant/message record: one completed
// model step.
type assistantMessageData struct {
	Message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	Usage  *struct{ InputTokens, OutputTokens, CacheReadTokens int } `json:"usage"`
	Stream []struct {
		Chunk struct {
			Type   string `json:"type"`
			Reason struct {
				Kind string `json:"kind"`
			} `json:"reason"`
		} `json:"chunk"`
	} `json:"stream"`
}

type turnEndData struct {
	Reason struct {
		Kind string `json:"kind"`
	} `json:"reason"`
}

// TailItem is one observed change in a worker's session log.
type TailItem struct {
	Event     *harness.Event // transcript line/delta; nil for usage/turn items
	Usage     *harness.Usage // cumulative usage, present when it changed
	TurnEnded bool
	EndReason string // turn/end reason kind, e.g. "completed"
	// Ctx is the prompt size of the request this usage chunk closed
	// (input + cache reads) — the worker's CURRENT context footprint,
	// distinct from the cumulative Usage. 0 on non-usage items.
	Ctx int
	// Replay marks items parsed from content that already existed when the
	// tail began — history repopulating a transcript, not live activity.
	// Consumers should render but not log or alert on these.
	Replay bool

	at int64 // byte offset of the source line, for the replay boundary
}

// SessionInfo is the folded state of a session log.
type SessionInfo struct {
	Usage        harness.Usage
	LastText     string // last assistant text block seen
	FinishReason string // last model finish reason kind, e.g. "stop", "length"
	TurnEnded    bool
	EndReason    string
}

// FindSessionLog locates a session's JSONL under the persistence root.
// dsh nests logs as <persistenceRoot>/<mangled-cwd>/<sessionID>/
// session.v4.jsonl (session.jsonl before dsh 0.2), and each worker gets
// its own persistence subtree under the shared root (see Spawn), so the
// log sits one OR two levels down. The session id is globally unique:
// glob for it rather than reimplementing the cwd mangling
// (docs/NOTES.md).
func FindSessionLog(root, sessionID string) (string, error) {
	var patterns []string
	for _, name := range []string{"session.v4.jsonl", "session.jsonl"} {
		patterns = append(patterns,
			filepath.Join(root, "*", "*", sessionID, name),
			filepath.Join(root, "*", sessionID, name))
	}
	for _, pattern := range patterns {
		if matches, err := filepath.Glob(pattern); err == nil && len(matches) > 0 {
			return matches[0], nil
		}
	}
	return "", fmt.Errorf("no session log for %s under %s", sessionID, root)
}

// parseLine turns one session.jsonl line into tail items (usually 0 or 1;
// a line can carry both a transcript event and a usage change).
func parseLine(line []byte, cum *harness.Usage, info *SessionInfo) []TailItem {
	var ev sessionEvent
	if json.Unmarshal(line, &ev) != nil {
		return nil
	}
	switch ev.Type {
	case "assistant/message":
		var d assistantMessageData
		// dsh 0.1 wrote this record too, but streamed the same step as
		// assistant/chunk lines (counted below); only v4 inlines the
		// stream, so a stream-less record is a 0.1 duplicate.
		if json.Unmarshal(ev.Data, &d) != nil || d.Stream == nil {
			return nil
		}
		var items []TailItem
		for _, c := range d.Message.Content {
			if strings.TrimSpace(c.Text) == "" {
				continue
			}
			switch c.Type {
			case "text":
				if info != nil {
					info.LastText = c.Text
				}
				items = append(items, TailItem{Event: &harness.Event{Time: time.Now(), Kind: "text", Text: c.Text}})
			case "reasoning", "thinking":
				items = append(items, TailItem{Event: &harness.Event{Time: time.Now(), Kind: "reasoning", Text: c.Text}})
			}
		}
		for _, st := range d.Stream {
			if st.Chunk.Type == "finish" && info != nil {
				info.FinishReason = st.Chunk.Reason.Kind
			}
		}
		if u := d.Usage; u != nil {
			cum.InputTokens += u.InputTokens
			cum.CacheReadTokens += u.CacheReadTokens
			cum.OutputTokens += u.OutputTokens
			cu := *cum
			if info != nil {
				info.Usage = cu
			}
			items = append(items, TailItem{Usage: &cu, Ctx: u.InputTokens + u.CacheReadTokens})
		}
		return items
	case "assistant/chunk":
		var d chunkData
		if json.Unmarshal(ev.Data, &d) != nil {
			return nil
		}
		switch d.Chunk.Type {
		case "text-delta":
			return []TailItem{{Event: &harness.Event{Time: time.Now(), Kind: "text", Text: d.Chunk.Text}}}
		case "reasoning-delta", "reasoning":
			return []TailItem{{Event: &harness.Event{Time: time.Now(), Kind: "reasoning", Text: d.Chunk.Text}}}
		case "usage":
			// Fresh input and cache reads stay separate so the token
			// economy compares fresh work to fresh work on both sides.
			cum.InputTokens += d.Chunk.Usage.InputTokens
			cum.CacheReadTokens += d.Chunk.Usage.CacheReadTokens
			cum.OutputTokens += d.Chunk.Usage.OutputTokens
			u := *cum
			if info != nil {
				info.Usage = u
			}
			return []TailItem{{Usage: &u, Ctx: d.Chunk.Usage.InputTokens + d.Chunk.Usage.CacheReadTokens}}
		case "finish":
			if info != nil {
				info.FinishReason = d.Chunk.Reason.Kind
			}
		case "block-end":
			// The completed text block is authoritative for the summary
			// fallback; deltas already streamed it for the transcript.
			var d struct {
				Chunk struct {
					Block struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"block"`
				} `json:"chunk"`
			}
			if info != nil && json.Unmarshal(ev.Data, &d) == nil &&
				d.Chunk.Block.Type == "text" && strings.TrimSpace(d.Chunk.Block.Text) != "" {
				info.LastText = d.Chunk.Block.Text
			}
		}
	case "tool/call":
		var d toolCallData
		if json.Unmarshal(ev.Data, &d) != nil {
			return nil
		}
		args := d.Arguments
		if len(args) > 160 {
			args = textutil.Trunc(args, 160)
		}
		return []TailItem{{Event: &harness.Event{Time: time.Now(), Kind: "tool", Text: d.Name + " " + args}}}
	case "tool/result":
		var d messageData
		if json.Unmarshal(ev.Data, &d) != nil {
			return nil
		}
		if d.Message.IsError {
			// v4: the error flag sits on the tool message itself, its
			// content plain text blocks.
			text := "tool error"
			for _, c := range d.Message.Content {
				if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
					text = c.Text
					break
				}
			}
			if len(text) > 200 {
				text = textutil.Trunc(text, 200)
			}
			return []TailItem{{Event: &harness.Event{Time: time.Now(), Kind: "error", Text: text}}}
		}
		for _, c := range d.Message.Content {
			if c.Type != "tool-result" || !c.IsError {
				continue
			}
			text := "tool error"
			if len(c.Content) > 0 {
				text = c.Content[0].Text
			}
			if len(text) > 200 {
				text = textutil.Trunc(text, 200)
			}
			return []TailItem{{Event: &harness.Event{Time: time.Now(), Kind: "error", Text: text}}}
		}
	case "turn/end":
		var d turnEndData
		_ = json.Unmarshal(ev.Data, &d)
		if info != nil {
			info.TurnEnded, info.EndReason = true, d.Reason.Kind
		}
		return []TailItem{{TurnEnded: true, EndReason: d.Reason.Kind}}
	}
	return nil
}

// ReadSession folds a whole session log into its current state.
func ReadSession(path string) (SessionInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return SessionInfo{}, fmt.Errorf("reading session log: %w", err)
	}
	defer f.Close()
	var info SessionInfo
	var cum harness.Usage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		parseLine(sc.Bytes(), &cum, &info)
	}
	if err := sc.Err(); err != nil {
		return info, fmt.Errorf("reading session log: %w", err)
	}
	return info, nil
}

// TailSession follows a session log as it grows, emitting transcript
// events and usage updates. The channel closes when ctx is cancelled or
// after the turn ends (with a short grace read for trailing lines). The
// log file may not exist yet at call time — the tailer waits for it.
func TailSession(ctx context.Context, root, sessionID string, interval time.Duration) <-chan TailItem {
	if interval <= 0 {
		interval = 400 * time.Millisecond
	}
	out := make(chan TailItem, 64)
	go func() {
		defer close(out)
		var path string
		var offset int64
		var initialSize int64 = -1
		var cum harness.Usage
		ended := false
		for {
			if path == "" {
				path, _ = FindSessionLog(root, sessionID)
				if path != "" {
					if fi, err := os.Stat(path); err == nil {
						initialSize = fi.Size()
					}
				}
			}
			if path != "" {
				var items []TailItem
				items, offset = readFrom(path, offset, &cum)
				for i := range items {
					items[i].Replay = items[i].at < initialSize
				}
				for _, it := range items {
					if it.TurnEnded {
						ended = true
					}
					select {
					case out <- it:
					case <-ctx.Done():
						return
					}
				}
				if ended {
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
	return out
}

// readFrom parses complete lines appended since offset; an unfinished
// trailing line stays unconsumed (the offset is not advanced past it) and
// is retried whole on the next poll.
func readFrom(path string, offset int64, cum *harness.Usage) ([]TailItem, int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, offset
	}
	defer f.Close()
	if _, err := f.Seek(offset, 0); err != nil {
		return nil, offset
	}
	var items []TailItem
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			return items, offset
		}
		lineStart := offset
		offset += int64(len(line))
		for _, it := range parseLine(line, cum, nil) {
			it.at = lineStart
			items = append(items, it)
		}
	}
}
