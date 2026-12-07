package ui

import (
	"errors"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The feed vocabulary. Every external source (supervisor driver, harness
// poller, replay) emits these; the UI knows nothing about where they come
// from.

// SupInitMsg announces the supervisor subprocess/session.
type SupInitMsg struct {
	SessionID string
	Model     string
	Auth      string // "subscription" or a warning
	PID       int
	// SlashCommands is what the supervisor CLI expands when a message
	// starts with "/name" (skills + built-ins, terminal-only ones already
	// dropped). Drives the chat input's "/" completion.
	SlashCommands []string
}

// SupNoteMsg puts an informational line from the supervisor feed into
// the chat: compact results, scheduled-job caveats — things that are not
// the model speaking but that the operator should see inline.
type SupNoteMsg struct {
	Text    string
	IsError bool
}

// SupUserMsg echoes a user prompt into the chat (replay uses it; live mode
// adds the user's own input directly).
type SupUserMsg struct {
	Text string
	Time time.Time
}

// SupTextDeltaMsg is streamed assistant text.
type SupTextDeltaMsg struct{ Text string }

// SupTextDoneMsg finalizes the in-progress assistant message.
type SupTextDoneMsg struct {
	Text string // authoritative full text (replaces accumulated deltas)
	Time time.Time
}

// SupToolMsg is a supervisor tool call shown inline in chat. For
// delegations, Delegate carries the parsed model+task.
type SupToolMsg struct {
	ToolID   string
	Name     string
	Command  string
	Delegate *DelegateInfo
}

// DelegateInfo is a parsed `strawboss delegate` invocation.
type DelegateInfo struct {
	Model string
	Task  string
	// TaskFile is set when the supervisor used --task-file instead of an
	// inline --task: the prompt lives on disk, so this is what the chat
	// can show for it.
	TaskFile string
}

// SupToolResultMsg closes a tool call.
type SupToolResultMsg struct {
	ToolID  string
	Content string
	IsError bool
}

// SupStatusMsg drives the "✻ thinking…" line ("" clears it).
type SupStatusMsg struct{ Status string }

// SupUsageMsg accumulates supervisor token totals (per completed turn —
// the authoritative numbers from the result event; arriving, it replaces
// the live-turn estimate built from SupTurnUsageMsg).
type SupUsageMsg struct {
	Input, Output         int
	CacheRead, CacheWrite int
	CostUSD               float64
	// ModelCosts splits CostUSD by model (session model vs the CLI's
	// helper), additive like CostUSD; nil = no split reported.
	ModelCosts map[string]float64
	Turns      int // increment
	// Ctx is the supervisor's last known context footprint (one API
	// call's full prompt incl. cache reads) — carried by the seed msg so
	// a resumed session shows its context BEFORE the first token burns.
	// 0 = unknown, keeps existing.
	Ctx int
	// CtxWindow is the session model's real context window, resolved from
	// the result event's modelUsage (or the persisted ledger on a seed).
	// 0 = unknown, keeps existing — never assume a size.
	CtxWindow int
}

// SupCtxWindowMsg names the session model's context window, resolved at
// system/init from windows remembered in earlier runs. It carries no
// usage, so it must not disturb the turn counters the way SupUsageMsg
// does.
type SupCtxWindowMsg struct {
	Model  string
	Window int
}

// SupTurnUsageMsg is one API call's usage WITHIN the running turn (from
// each complete assistant message) — without it the supervisor counter
// would sit at zero for the whole length of a long turn.
type SupTurnUsageMsg struct {
	Input, Output         int
	CacheRead, CacheWrite int
}

// SupRateLimitMsg is live plan-window utilization (0..1).
type SupRateLimitMsg struct{ FiveHour, SevenDay float64 }

// SupTurnDoneMsg ends a turn (error text is displayed state).
type SupTurnDoneMsg struct {
	Err         string
	Interrupted bool
}

// WorkerUpsertMsg creates or updates a worker row.
type WorkerUpsertMsg struct {
	ID      string
	Model   string // model config name; "" keeps existing
	Task    string // "" keeps existing
	Status  string // queued/running/done/failed; "" keeps existing
	Summary string
	LogPath string
	Dir     string    // working directory; "" keeps existing
	Started time.Time // zero keeps existing
	Ended   time.Time // when the worker finished; zero means "now" on a
	// done/failed transition (live events) vs. the recorded time (replay)
	// Replay marks an event read back from history rather than one
	// happening now. Replayed failures must not ring the bell or raise a
	// toast: restarting after a crash otherwise announces every worker the
	// crash killed, as if it were failing again right then.
	Replay bool
	// Deadline is the worker's current per-attempt deadline; zero keeps
	// existing so usage/status upserts don't wipe a known one.
	Deadline time.Time
	// Role is the roles.toml role the worker runs in; "" keeps existing.
	Role string
	// Pipeline and Step place a pipeline step's worker in its chain
	// ("feature", "2/3" / "fix 1 · security"); "" keeps existing.
	Pipeline, Step string
	// Metered marks a worker on a metered model (a Claude Code worker);
	// false keeps existing.
	Metered bool
}

// WorkerUsageMsg updates a worker's token counts. Input is fresh;
// prefix re-reads ride separately in CacheRead.
type WorkerUsageMsg struct {
	ID                       string
	Input, CacheRead, Output int
	// Ctx is the worker's current context footprint (last request's
	// prompt size incl. cache reads); 0 = unknown, keeps existing.
	Ctx int
	// LiveTokS, when LiveTokSSet, is the inference server's own live
	// decode rate for this worker (from Basalt-style /slots). It replaces
	// the usage-delta estimate; LiveTokSSet distinguishes an idle 0 from
	// "no server rate", which keeps the delta behaviour unchanged.
	LiveTokS    float64
	LiveTokSSet bool
}

// WorkerEventMsg appends a transcript line to the worker detail pane.
type WorkerEventMsg struct {
	ID   string
	Kind string // "tool", "text", "reasoning", "error"
	Text string
	// Replay: history repopulating a transcript after a restart — render
	// it, but keep it out of the logs tab (it did not just happen).
	Replay bool
}

// BatchMsg applies several feed msgs in one Update so the screen renders
// once: history (registry replay, tailer backfill) arrives folded instead
// of popping tiles and scrolling transcripts one msg at a time.
type BatchMsg struct {
	Msgs []tea.Msg
}

// ModelStatMsg updates one model config's endpoint stats.
type ModelStatMsg struct {
	Name   string
	TokSec float64
	Active int
	Queue  int
	Note   string // e.g. "vllm · 2×GX10 split"
	// ContextWindow is the model's context length as the endpoint reports
	// it (sglang max_model_len); 0 = unknown.
	ContextWindow int
	// Slots is the model's configured max_concurrent; 0 = uncapped.
	Slots int
}

// ReviewBranchesMsg reports the strawboss/* worker branches waiting for
// review in the project repo: how many, and the newest one's name.
type ReviewBranchesMsg struct {
	Count  int
	Newest string
}

// ScoreRow is one model's row of the historical scorecard (all runs):
// finished workers, outcomes, and the median duration of its done workers.
type ScoreRow struct {
	Model    string
	Attempts int
	Done     int
	Failed   int
	Rescued  int // failed here, later finished done on a different model
	Median   time.Duration
}

// ModelSetMsg names the current model configs after a models.toml reload:
// Models-pane rows for any other name are dropped (stats for new names
// arrive as ModelStatMsgs on the next poll).
type ModelSetMsg struct {
	Names []string
}

// RawLogMsg appends to the logs tab.
type RawLogMsg struct {
	Source string // "sup", "wrk", "app"
	Line   string
}

// ToastMsg shows a transient status line (no bell) — feedback for
// user-initiated worker actions.
type ToastMsg struct{ Text string }

// SessionInfo is one entry in the session picker (this project only).
type SessionInfo struct {
	ID      string
	Run     string
	Started time.Time
	Label   string // first prompt of the session
	Workers int
	Done    int
	Failed  int
	Current bool
}

// BranchInfo is one worker branch in the review overlay (strawboss/* only).
type BranchInfo struct {
	Name    string
	Ahead   int
	Files   int
	Added   int
	Deleted int
	Subject string
	When    time.Time
}

// SessionSwitchedMsg announces a completed session switch: the UI resets
// chat and worker state; the conversation resumes on the next prompt.
// ID "" means a fresh session — the next prompt starts a new conversation.
type SessionSwitchedMsg struct{ ID string }

// NewSessionMsg is emitted by the UI when the user asks for a fresh
// supervisor session (`/new` in chat, `n` elsewhere) — the in-TUI
// equivalent of restarting with --new, for shedding a bloated context.
type NewSessionMsg struct{}

// Image is a pasted image attached to a prompt.
type Image struct {
	MediaType     string
	Data          []byte
	Width, Height int
}

// SendPromptMsg is emitted BY the UI when the user submits input; the
// program driver (demo or live) subscribes and acts.
type SendPromptMsg struct {
	Text   string
	Images []Image
}

// ImagePastedMsg is emitted by the paste cmd (ctrl+v / alt+v in chat) with
// the captured + fitted clipboard image, or the error from the clipboard
// read/fit. Arrives from outside the Update loop — never read the
// clipboard synchronously inside Update.
//
// Key is the key that asked for it: a ctrl+v that found no image
// (ErrNoImage) falls back to the input's own text paste.
type ImagePastedMsg struct {
	Image Image
	Err   error
	Key   string
}

// ErrNoImage is what OnPasteImage returns (wrapped or not) when the
// clipboard holds no image.
var ErrNoImage = errors.New("no image on the clipboard")

// ShellCommandMsg is emitted BY the UI when the user submits a "!cmd"
// line; the program driver (live) runs it in the project directory. The
// UI never starts processes itself.
type ShellCommandMsg struct{ Command string }

// ShellOutputMsg is one chunk of a running "!cmd" command's combined
// stdout+stderr, appended to the current shell chat item.
type ShellOutputMsg struct{ Text string }

// ShellDoneMsg ends a "!cmd" command: its exit code (or the spawn error),
// how long it took, and whether it was killed (Esc or the timeout).
type ShellDoneMsg struct {
	ExitCode int
	Err      string
	Duration time.Duration
	Killed   bool
}

// InterruptMsg is emitted by the UI on esc.
type InterruptMsg struct{}

// KillWorkerMsg is emitted by the UI when the user asks to kill the
// selected running worker (dashboard `x`).
type KillWorkerMsg struct{ ID string }

// RetryWorkerMsg is emitted by the UI when the user asks to re-run the
// selected finished worker's task as a new worker (dashboard `r`).
type RetryWorkerMsg struct{ ID string }

// ExtendWorkerMsg is emitted by the UI when the user asks to push a
// running worker's deadline out (dashboard/agent pane `+`).
type ExtendWorkerMsg struct{ ID string }

// WorkerCostMsg is a metered worker's notional cost (a Claude Code worker
// on the subscription), recorded when it finished. Local workers never
// send one.
type WorkerCostMsg struct {
	ID      string
	Model   string
	CostUSD float64
}

// ToggleRolesMsg is emitted by the UI when the user flips the roles mode
// (ctrl+r); On is the requested state.
type ToggleRolesMsg struct{ On bool }

// RolesModeMsg reports the orchestrator's roles mode: at startup (the
// configured value) and after every toggle.
type RolesModeMsg struct{ On bool }

// RepoInfoMsg reports the git repo the supervisor (Driver.Dir) works in —
// name, current branch, dirty flag — probed by the orchestrator (UI code
// never runs git) and emitted only when something changes. Branch is the
// short commit on a detached head.
type RepoInfoMsg struct {
	Repo   string
	Branch string
	Dirty  bool
}

// tickMsg drives the run clock, pulse animation, and toast expiry.
type tickMsg time.Time

func tick() tea.Cmd {
	return tea.Tick(600*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// feedBatch carries every feed message already buffered when the
// listener woke: startup replay floods hundreds of msgs, and rendering
// them one per update cycle makes totals visibly "climb" while history
// loads. A batch folds in one render.
type feedBatch []tea.Msg

// Listen adapts a feed channel into Bubble Tea's message loop; Update
// re-arms it after every batch. It blocks for the first message, then
// greedily drains whatever else is pending (capped so a firehose can't
// starve keystrokes).
func Listen(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		batch := feedBatch{msg}
		for len(batch) < 512 {
			select {
			case more, ok := <-ch:
				if !ok {
					return batch
				}
				batch = append(batch, more)
			default:
				return batch
			}
		}
		return batch
	}
}
