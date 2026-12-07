package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/config"
	"github.com/joshgriffith1124/strawboss/internal/deadline"
	"github.com/joshgriffith1124/strawboss/internal/harness"
	"github.com/joshgriffith1124/strawboss/internal/live"
	"github.com/joshgriffith1124/strawboss/internal/registry"
	"github.com/joshgriffith1124/strawboss/internal/repomap"
	"github.com/joshgriffith1124/strawboss/internal/router"
	"github.com/joshgriffith1124/strawboss/internal/runner"
	"github.com/joshgriffith1124/strawboss/internal/slots"
	"github.com/joshgriffith1124/strawboss/internal/verify"
	"github.com/joshgriffith1124/strawboss/internal/worktree"
)

// defaultWorkerTimeout is the per-attempt worker deadline when neither an
// explicit --timeout flag nor the model's own `timeout` applies.
const defaultWorkerTimeout = 20 * time.Minute

// runDelegate is the command the supervisor calls to spawn workers. Its
// stdout is the ONLY thing that enters supervisor context (invariant 3):
// per worker, one header line and a few-line summary — target ≤ ~250
// tokens each. Everything else (live transcripts, registry events) flows
// to the TUI locally.
//
// --task (or --task-file) may repeat: each task becomes its own worker and
// they all run in parallel inside this one invocation (a single Bash call
// on the supervisor side — compound shell commands don't pass the
// allowlist).
// registerTaskFlags wires --task and --task-file onto fs, appending to
// tasks in the order the flags appear so the two forms interleave freely.
//
// --task-file exists to keep task prose out of the shell. A task
// containing $( ), backticks, or < > reads to Claude Code's Bash
// allowlist as a compound command, and the whole delegate call is denied
// however correct the prefix is — three real denials in the transcripts
// (docs/NOTES.md). A file path carries no metacharacters.
func registerTaskFlags(fs *flag.FlagSet, tasks *[]string) {
	fs.Func("task", "task prompt for a worker (repeat for parallel workers)", func(s string) error {
		*tasks = append(*tasks, s)
		return nil
	})
	fs.Func("task-file", "read a task prompt from a file (repeat for parallel workers)", func(path string) error {
		task, err := readTaskFile(path)
		if err != nil {
			return err
		}
		*tasks = append(*tasks, task)
		return nil
	})
}

// readTaskFile loads one task prompt from disk. Surrounding whitespace is
// trimmed (a heredoc or editor leaves a trailing newline); an empty file
// is an error rather than a worker spawned with nothing to do.
func readTaskFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading task file: %w", err)
	}
	task := strings.TrimSpace(string(b))
	if task == "" {
		return "", fmt.Errorf("task file %s is empty", path)
	}
	return task, nil
}

func runDelegate(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("delegate", flag.ContinueOnError)
	var tasks []string
	registerTaskFlags(fs, &tasks)
	// --model is sticky: it binds the tasks that FOLLOW it, so one call can
	// fan out across tiers (--model fast --task a --model big --task b).
	var pins []modelPin
	fs.Func("model", "model config name from models.toml, or \"auto\" (the default) to let strawboss route each task by weight; applies to the tasks that follow it", func(s string) error {
		pins = append(pins, modelPin{name: s, from: len(tasks)})
		return nil
	})
	// --role and --pipeline are sticky like --model ("none" clears). Both
	// are opt-in: a task without them runs exactly as a plain delegation.
	var rolePins, pipePins []modelPin
	fs.Func("role", "roles.toml role for the tasks that follow (\"none\" clears): its prompt, default model and read-only rule", func(s string) error {
		rolePins = append(rolePins, modelPin{name: s, from: len(tasks)})
		return nil
	})
	fs.Func("pipeline", "roles.toml pipeline for the tasks that follow (\"none\" clears): runs the task through its role steps in order", func(s string) error {
		pipePins = append(pipePins, modelPin{name: s, from: len(tasks)})
		return nil
	})
	rolesPath := fs.String("roles", "", "roles.toml path (default <state-dir>/roles.toml)")
	dir := fs.String("dir", "", "worker working directory (default: current directory)")
	useWorktree := fs.Bool("worktree", false, "run each worker in an isolated git worktree on its own strawboss/* branch")
	escalate := fs.Bool("escalate", true, "on worker failure, retry the task once on the next model config in models.toml — the next tier up when tiers are set — then once on the top = true entry if every local tier ran out (with --worktree each attempt gets a fresh worktree from the same base commit)")
	useRepoMap := fs.Bool("repomap", true, "prepend a compact repo map (files + top-level symbols) to worker prompts")
	timeout := fs.Duration("timeout", 0, "abort each worker attempt after this long; an explicit value overrides every model — default 0 uses the model's timeout from models.toml, else 20m")
	stateDir := fs.String("state-dir", "", "state directory (default ~/.strawboss)")
	modelsPath := fs.String("models", "", "models.toml path (default <state-dir>/models.toml)")
	verifyFlag := fs.String("verify", "", "check command run after each worker, overriding the project's "+verify.FileName+" verify; \"off\" skips the check")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(tasks) == 0 {
		return errors.New("delegate: at least one --task or --task-file is required")
	}

	if *stateDir == "" {
		var err error
		if *stateDir, err = config.DefaultStateDir(); err != nil {
			return err
		}
	}
	if *modelsPath == "" {
		*modelsPath = filepath.Join(*stateDir, "models.toml")
	}
	if *dir == "" {
		var err error
		if *dir, err = os.Getwd(); err != nil {
			return fmt.Errorf("delegate: %w", err)
		}
	}

	// Budget guard: the TUI writes a stop marker when the run's ceiling is
	// hit; refusing here is a terse tool result the supervisor reads —
	// stopping costs almost nothing in its context.
	if reason, err := os.ReadFile(live.BudgetStopFile(*stateDir, *dir)); err == nil {
		fmt.Fprintf(stdout, "delegation blocked by the budget guard: %s\nDo NOT retry or work around this. Report current status to the user and wait.\n",
			strings.TrimSpace(string(reason)))
		return errors.New("budget ceiling reached")
	}

	models, err := config.LoadModels(*modelsPath)
	if err != nil {
		return err
	}
	check, err := verifySpec(*dir, *verifyFlag)
	if err != nil {
		return fmt.Errorf("delegate: %w", err)
	}
	if *rolesPath == "" {
		*rolesPath = filepath.Join(*stateDir, "roles.toml")
	}
	roles, err := config.LoadRoles(*rolesPath, models)
	if err != nil {
		return err
	}
	// Per task: its role or pipeline, and the model it wants — an explicit
	// --model wins, else the role's (a pipeline's first step) default.
	taskRoles := make([]config.RoleConfig, len(tasks))
	taskPipes := make([]config.PipelineConfig, len(tasks))
	explicit := make([]string, len(tasks))
	wants := make([]modelPin, len(tasks))
	for i := range tasks {
		want := pinFor(pins, i)
		// "top" is the reserved name of the single entry marked top = true
		// (config.TopModel): the explicit frontier tier. Naming that entry by
		// its own name works too; --model top without one is an error, not a
		// silent fallback.
		if want == "top" {
			top, ok := config.TopModel(models)
			if !ok {
				return fmt.Errorf("delegate: --model top: no model has top = true in models.toml")
			}
			want = top.Name
		}
		if want != router.Auto {
			explicit[i] = want
		}
		if name := stickyAt(pipePins, i); name != "" {
			p, ok := roles.Pipeline(name)
			if !ok {
				return fmt.Errorf("delegate: no pipeline %q in %s", name, *rolesPath)
			}
			taskPipes[i] = p
			if want == router.Auto {
				first, _ := roles.Role(p.Steps[0])
				want = roleWant(first, models)
			}
		} else if name := stickyAt(rolePins, i); name != "" {
			rc, ok := roles.Role(name)
			if !ok {
				return fmt.Errorf("delegate: no role %q in %s", name, *rolesPath)
			}
			taskRoles[i] = rc
			if want == router.Auto {
				want = roleWant(rc, models)
			}
		}
		wants[i] = modelPin{name: want, from: i}
	}
	// A metered model (a Claude Code worker) is reachable from the
	// supervisor only through a role that names it, an explicit --model top
	// (the one entry marked top = true), or an explicit --model naming that
	// top entry: where frontier spend goes is the operator's choice. Other
	// metered entries stay role-only. STRAWBOSS_RUN marks a call from the
	// TUI's supervisor; a human at a shell may name any metered entry.
	if os.Getenv("STRAWBOSS_RUN") != "" {
		for i, name := range explicit {
			for _, mc := range models {
				if mc.Name == name && mc.Metered() && !mc.Top {
					return fmt.Errorf("delegate: task %d: %s is a metered model — use a role that names it (roles.toml), not --model", i+1, name)
				}
			}
		}
	}
	busy := func(m config.ModelConfig) int {
		return slots.Busy(filepath.Join(*stateDir, "slots"), m.Name, m.MaxConcurrent)
	}
	routes, err := routeTasks(models, tasks, wants, *modelsPath, live.Available, busy)
	if err != nil {
		return err
	}

	// Delegation-loop guard: a task identical to one that already failed
	// twice this run gets refused, not retried — re-delegating the same
	// task into the same wall is the classic supervisor loop. Counted per
	// model the task actually lands on.
	refusedBy := map[string]map[string]int{}
	for _, r := range routes {
		if _, ok := refusedBy[r.mc.Name]; !ok {
			refusedBy[r.mc.Name] = failedTaskCounts(filepath.Join(*stateDir, "workers.jsonl"), os.Getenv("STRAWBOSS_RUN"), r.mc.Name)
		}
	}

	warn := func(s string) { fmt.Fprintf(os.Stderr, "strawboss: %s\n", s) }

	// Worktree isolation: every task gets its own checkout + branch
	// BEFORE anything spawns, so a failure here aborts the whole call. The
	// base commit is captured once: an escalated retry later branches from
	// the same commit as its first attempt, never from whatever HEAD has
	// become in the meantime.
	var wts []wtInfo
	wtRoot, wtStamp, wtBase := "", "", ""
	if *useWorktree {
		if !worktree.IsRepo(*dir) {
			return fmt.Errorf("delegate: --worktree: %s is not a git repository", *dir)
		}
		wtRoot = filepath.Join(*stateDir, "worktrees")
		if err := os.MkdirAll(wtRoot, 0o755); err != nil {
			return fmt.Errorf("delegate: %w", err)
		}
		now := time.Now()
		wtStamp = fmt.Sprintf("%s-%s", now.Format("20060102-150405"),
			strconv.FormatInt(now.UnixNano()%1e9, 36))
		var err error
		if wtBase, err = worktreeBase(*dir); err != nil {
			return fmt.Errorf("delegate: %w", err)
		}
		wts = make([]wtInfo, len(tasks))
		for i := range tasks {
			path, branch, err := createWorktreeAt(*dir, wtRoot, fmt.Sprintf("%s-t%d", wtStamp, i+1), wtBase)
			if err != nil {
				return fmt.Errorf("delegate: %w", err)
			}
			wts[i] = wtInfo{path, branch}
			// Gitignored-but-needed files (.env, local certs) named in
			// .worktreeinclude; without them a task "works in the main
			// checkout, fails in the worktree". Non-fatal: the worker may
			// not need them.
			if _, err := worktree.CopyIncludes(*dir, path); err != nil {
				warn(err.Error())
			}
		}
	}

	// STRAWBOSS_RUN is set by the TUI on the supervisor subprocess and
	// inherited here; it scopes these workers to that run.
	reg := &registry.Registry{Path: filepath.Join(*stateDir, "workers.jsonl"), Run: os.Getenv("STRAWBOSS_RUN")}

	// Supervisor interrupt (SIGINT/SIGTERM when the Bash call is killed)
	// cancels the whole call; the per-attempt worker deadline is set per
	// attempt inside each worker goroutine, so a batch of slow workers no
	// longer shares one call-wide clock and an escalation retry gets a
	// fresh one. Interrupted workers are aborted, not left running
	// unobserved.
	ctx, cancelSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancelSignals()

	// One map for the whole call: worktrees are branches of the same
	// HEAD, so the main checkout's map serves every worker.
	repoMap := ""
	if *useRepoMap {
		repoMap = repomap.Build(*dir, 0)
	}

	// Verify gate. Per worker when each worker has a directory to itself
	// (a worktree, or the only task in the call): the check then judges
	// exactly that worker's changes, and a failure escalates like any
	// other. Parallel workers sharing one directory would each be judged
	// on the others' half-finished edits, so there the check runs once,
	// after all of them.
	perWorker := check.Command != "" && (wts != nil || len(tasks) == 1)
	batchCheck := check.Command != "" && !perWorker
	batchBase, haveBatchBase := "", false
	if batchCheck {
		batchBase, haveBatchBase = verify.Fingerprint(*dir)
	}

	outcomes := make([]runner.Outcome, len(tasks))
	var wg sync.WaitGroup
	for i, task := range tasks {
		mc := routes[i].mc
		refused := refusedBy[mc.Name]
		if refused[task] >= 2 {
			outcomes[i] = runner.Outcome{Res: harness.Result{
				Status: harness.StatusFailed,
				Summary: "refused: this exact task has already failed " + strconv.Itoa(refused[task]) +
					" times this run. Do NOT resubmit it — change the approach, split it, or ask the user.",
			}}
			if wts != nil {
				if rmErr := worktree.Remove(*dir, wts[i].path, wts[i].branch); rmErr != nil {
					warn(rmErr.Error())
				}
			}
			continue
		}
		workerDir := *dir
		var finalize func(*harness.Result)
		if wts != nil {
			workerDir = wts[i].path
			wt := wts[i]
			finalize = func(res *harness.Result) { finalizeWorktree(res, *dir, wt.path, wt.branch, task) }
		}
		// Per-worker verify gate (shared with the TUI's retry path). A
		// zero spec never checks — the batch path owns shared-dir calls.
		gateSpec := verify.Spec{}
		if perWorker {
			gateSpec = check
		}
		gate := verify.NewGate(ctx, workerDir, gateSpec)
		decorate := func(res *harness.Result) {
			gate.Decorate(res)
			if finalize != nil {
				finalize(res) // commit after the check: the branch note must be last
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			cleanedWT := false // the first attempt's worktree was already dropped
			if p := taskPipes[i]; p.Name != "" {
				// A pipeline runs its steps in order in this task's own
				// directory and returns one outcome for the chain. The
				// verify gate judges each writing step; a worktree commits
				// once, after the last step.
				env := pipelineEnv{
					roles: roles, models: models, stateDir: *stateDir,
					dir: workerDir, repoMap: repoMap, reg: *reg, timeout: *timeout, model: explicit[i],
					route: func(want, task string) (config.ModelConfig, error) {
						rs, err := routeTasks(models, []string{task}, []modelPin{{name: want}}, *modelsPath, live.Available, busy)
						if err != nil {
							return config.ModelConfig{}, err
						}
						return rs[0].mc, nil
					},
					decorate: gate.Decorate,
					warn:     warn,
				}
				outcomes[i] = runPipeline(ctx, env, p, task)
				if finalize != nil && outcomes[i].Err == nil {
					finalize(&outcomes[i].Res)
				}
			} else {
				prompt := repomap.Prompt(repoMap, task)
				// A role frames the task and stamps the worker; a read-only
				// role's edits are reverted and fail the attempt.
				rc := taskRoles[i]
				taskReg := reg
				if rc.Name != "" {
					prompt = repomap.Prompt(repoMap, rolePrompt(rc, task))
					r := *reg
					r.Role = rc.Name
					taskReg = &r
				}
				policy := func(c context.Context) context.Context {
					if rc.ReadOnly {
						return runner.WithReadOnly(c)
					}
					return c
				}
				// Per-worker harness: with worktrees every worker has its own
				// working directory, which the harness carries.
				h, err := runner.NewHarness(mc, workerDir, *stateDir)
				if err != nil {
					outcomes[i] = runner.Outcome{Err: err}
					return
				}
				// Per-attempt deadline (flag > model > default), created when
				// the attempt starts and cancelled when it returns, so a slow
				// worker spends only its own clock, never the batch's. A
				// deadline (not a plain ctx) so the operator can push it back
				// mid-run; the runner records and watches for extensions.
				attemptCtx, cancelAttempt := deadline.WithTimeout(ctx, timeoutFor(*timeout, mc))
				outcomes[i] = runner.Run(policy(attemptCtx), h, taskReg, mc, prompt, task, workerDir, warn, decorate)
				cancelAttempt()
				// The runner only runs decorate when an attempt returned a
				// result; an Err means the attempt never got that far, so
				// nothing of value is in its worktree — drop it now, before a
				// retry might claim a fresh one.
				if outcomes[i].Err != nil && wts != nil {
					if rmErr := worktree.Remove(*dir, wts[i].path, wts[i].branch); rmErr != nil {
						warn(rmErr.Error())
					}
					cleanedWT = true
				}
				// Cheap-first escalation: a failure on the requested (cheap)
				// model re-dispatches ONCE to the next config in models.toml
				// (the next tier up when tiers are set), inside this call — the
				// supervisor still reads a single terse result instead of
				// hand-retrying. When that retry ALSO fails and no local rung
				// is left, one last attempt goes to the entry marked top = true.
				// Availability is probed fresh: minutes have passed since
				// dispatch, and escalating into a dead model burns a guaranteed
				// failure. At most three attempts ever run: requested, next
				// local tier, top — and never more than one on top.
				if *escalate && ctx.Err() == nil && !succeeded(outcomes[i]) {
					up := func(m config.ModelConfig) bool { ok, _ := live.Available(ctx, m); return ok }
					next, ok := router.Next(models, mc.Name, up)
					toTop := false
					if !ok {
						if top, found := config.TopModel(models); found && top.Name != mc.Name && up(top) {
							next, ok, toTop = top, true, true
						}
					}
					if ok {
						if toTop {
							warn("escalating failed task to top: " + next.Name)
						} else {
							warn("escalating failed task to " + next.Name)
						}
						es := escalationState{
							dir: *dir, wtRoot: wtRoot, wtStamp: wtStamp, wtBase: wtBase,
							taskIdx: i, task: task, checkSpec: gateSpec, stateDir: *stateDir,
							reg: taskReg, timeout: *timeout, warn: warn, policy: policy,
							gate: gate, decorate: decorate, workerDir: workerDir, model: mc.Name,
						}
						out, ran := es.escalateAttempt(ctx, outcomes[i], next, toTop, "r", prompt)
						outcomes[i] = out
						// The local ladder is spent: one last attempt on top,
						// unless the retry could not even start or was already
						// on top (toTop).
						if ran && !toTop && ctx.Err() == nil && !succeeded(outcomes[i]) {
							if top, found := config.TopModel(models); found &&
								top.Name != mc.Name && top.Name != next.Name && up(top) {
								warn("escalating failed task to top: " + top.Name)
								out, _ = es.escalateAttempt(ctx, outcomes[i], top, true, "r2", prompt)
								outcomes[i] = out
							}
						}
					}
				}
			}
			// The routing note rides on the supervisor-facing summary only:
			// the registry and TUI already show which model each worker ran on.
			if note := routes[i].note; note != "" && outcomes[i].Err == nil {
				outcomes[i].Res.Summary = note + "\n" + outcomes[i].Res.Summary
			}
			if outcomes[i].Err != nil && wts != nil && !cleanedWT {
				// The worker never ran or couldn't be tracked: nothing of
				// value in the worktree; drop it.
				if rmErr := worktree.Remove(*dir, wts[i].path, wts[i].branch); rmErr != nil {
					warn(rmErr.Error())
				}
			}
		}()
	}
	wg.Wait()

	// Stray-file check: name the files a worker created that no task in
	// this call mentions, so the supervisor sees leftovers without burning
	// tokens discovering them itself.
	for i, oc := range outcomes {
		if oc.Err != nil {
			continue
		}
		if note := strayNote(strayFiles(oc.Added, tasks)); note != "" {
			outcomes[i].Res.Summary += "\n" + note
		}
	}

	failed := 0
	for i, oc := range outcomes {
		if oc.Err != nil {
			failed++
			fmt.Fprintf(stdout, "task %d error: %v\n", i+1, oc.Err)
			continue
		}
		// The terse result. Keep this format stable: the TUI pairs the
		// supervisor's tool_result against it, and the supervisor reads it.
		fmt.Fprintf(stdout, "%s %s %s · log %s\n%s\n",
			oc.WorkerID, oc.Res.Status, oc.Duration.Round(time.Second), oc.Res.LogPath, oc.Res.Summary)
		if oc.Res.Status != harness.StatusDone {
			failed++
		}
	}
	// Shared-directory batch: one check over everyone's combined changes.
	// Worker statuses stand, but when the check fails the call as a whole
	// fails and blame attributes it to the workers whose touched files —
	// or, when nothing matches a file, whose packages — the failure
	// output points at, crediting the rest as not implicated.
	batchFailed := false
	var batchErr error
	if haveBatchBase {
		if now, ok := verify.Fingerprint(*dir); ok && now == batchBase {
			batchCheck = false // nobody changed anything: nothing to check
		}
	}
	if batchCheck && failed < len(tasks) {
		vctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		r := verify.Run(vctx, *dir, check)
		cancel()
		batchFailed = !r.OK
		suffix := fmt.Sprintf(" (after all %d workers — it cannot tell which one broke it)", len(tasks))
		if batchFailed {
			ids := make([]string, len(tasks))
			for i, oc := range outcomes {
				ids[i] = oc.WorkerID
			}
			culprits, ok := blame(r.Output, changedOf(outcomes), tasks)
			if ok {
				var culpritIDs []string
				for i := range tasks {
					if _, isCulprit := culprits[i]; isCulprit {
						culpritIDs = append(culpritIDs, ids[i])
					}
				}
				batchErr = fmt.Errorf("verify check failed after the workers finished; broken by %s",
					strings.Join(culpritIDs, ", "))
				suffix = " " + blameNote(culprits, ids)
			} else {
				batchErr = errors.New("verify check failed after the workers finished")
			}
		}
		fmt.Fprintf(stdout, "%s%s\n", verify.Note(check, r), suffix)
	}
	// Free capacity closes the terse result — after every worker result and
	// the verify line, before any error return: the supervisor reads the
	// whole output whether the call succeeded or not.
	if line := freeCapacity(models, *stateDir); line != "" {
		fmt.Fprintf(stdout, "%s\n", line)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d workers failed", failed, len(tasks))
	}
	if batchErr != nil {
		return batchErr
	}
	return nil
}

// freeCapacity is the one-line free-worker-capacity report that closes the
// terse result: per unmetered model with a cap, "<name> <free>/<max>" in
// models.toml order, free counted from the slot files alone (no endpoint
// probes). The supervisor reads it to see idle slots it could fill. "" when
// no model qualifies — the caller skips the line entirely.
func freeCapacity(models []config.ModelConfig, stateDir string) string {
	var parts []string
	slotDir := filepath.Join(stateDir, "slots")
	for _, mc := range models {
		if mc.Metered() || mc.MaxConcurrent <= 0 {
			continue
		}
		free := mc.MaxConcurrent - slots.Busy(slotDir, mc.Name, mc.MaxConcurrent)
		parts = append(parts, fmt.Sprintf("%s %d/%d", mc.Name, free, mc.MaxConcurrent))
	}
	if len(parts) == 0 {
		return ""
	}
	return "free: " + strings.Join(parts, " · ")
}

// verifySpec resolves the check for a call: --verify wins ("off" disables),
// else the project's .strawboss.toml. A broken settings file is an error —
// silently skipping the check would pass off unverified work as verified.
func verifySpec(dir, flagValue string) (verify.Spec, error) {
	switch flagValue {
	case "off":
		return verify.Spec{}, nil
	case "":
		return verify.Find(dir)
	}
	spec, err := verify.Find(dir)
	if err != nil {
		spec = verify.Spec{} // the flag replaces the file; its timeout is lost with it
	}
	spec.Command, spec.Source = flagValue, "--verify"
	return spec, nil
}

// succeeded reports whether an outcome is a completed, non-failed worker.
func succeeded(oc runner.Outcome) bool {
	return oc.Err == nil && oc.Res.Status == harness.StatusDone
}

// changedOf collects each outcome's touched files for the blame
// attribution; an outcome that errored has no snapshot pair, so its entry
// is nil.
func changedOf(outcomes []runner.Outcome) [][]string {
	changed := make([][]string, len(outcomes))
	for i, oc := range outcomes {
		if oc.Err == nil {
			changed[i] = oc.Changed
		}
	}
	return changed
}

// timeoutFor resolves one attempt's deadline: an explicit --timeout
// overrides every model, then the model's own `timeout` from models.toml,
// then the 20m default.
func timeoutFor(flagTimeout time.Duration, mc config.ModelConfig) time.Duration {
	if flagTimeout > 0 {
		return flagTimeout
	}
	if mc.Timeout > 0 {
		return mc.Timeout
	}
	return defaultWorkerTimeout
}

// modelPin is one --model flag: name binds the tasks from index from on,
// until the next pin.
type modelPin struct {
	name string
	from int
}

// pinFor returns the --model value governing task i. Tasks written before
// the first --model bind to it too (the supervisor sometimes puts --task
// first); no --model at all means auto.
func pinFor(pins []modelPin, i int) string {
	if len(pins) == 0 {
		return router.Auto
	}
	name := pins[0].name
	for _, p := range pins {
		if p.from <= i {
			name = p.name
		}
	}
	return name
}

// route is where one task runs, plus the one-line note that tells the
// supervisor when that was not simply the model it named.
type route struct {
	mc   config.ModelConfig
	note string
}

// routeTasks decides each task's model before anything spawns. A pinned
// task wants the model it names; an auto task wants whatever tier its
// weight maps to (router.Pick). Either way the want is then resolved
// against availability, so a task aimed at a model that is down or not
// loaded runs on the nearest live one instead of failing on arrival. When
// the pick is at its max_concurrent cap, a free same-tier sibling takes the
// task instead of making it queue. Pool members share work evenly (see
// router.Balance). Each model is probed at most once per call. When nothing
// is available the task keeps its want and surfaces the real error. busy
// reports, per model, how many of its slots are held by other processes
// (nil counts zero).
func routeTasks(models []config.ModelConfig, tasks []string, pins []modelPin, modelsPath string,
	available func(context.Context, config.ModelConfig) (bool, string),
	busy func(config.ModelConfig) int) ([]route, error) {
	type probe struct {
		ok  bool
		why string
	}
	probes := map[string]probe{}
	check := func(mc config.ModelConfig) probe {
		p, seen := probes[mc.Name]
		if !seen {
			p.ok, p.why = available(context.Background(), mc)
			probes[mc.Name] = p
		}
		return p
	}
	availFn := func(m config.ModelConfig) bool { return check(m).ok }

	// planned counts the tasks THIS call already routed to each model, so
	// the cap applies to them too (busy covers other processes only).
	planned := map[string]int{}
	free := func(m config.ModelConfig) bool {
		if m.MaxConcurrent <= 0 {
			return true
		}
		b := 0
		if busy != nil {
			b = busy(m)
		}
		return b+planned[m.Name] < m.MaxConcurrent
	}
	// Pool members share work: load is busy (other processes) plus what
	// this call already planned. busy is only counted for capped models
	// (see slots.Busy), so cross-process balance needs max_concurrent on
	// pool members — within a call, planned always counts.
	load := func(m config.ModelConfig) int {
		b := 0
		if m.MaxConcurrent > 0 && busy != nil {
			b = busy(m)
		}
		return b + planned[m.Name]
	}

	routes := make([]route, len(tasks))
	for i, task := range tasks {
		name := pinFor(pins, i)
		var want config.ModelConfig
		note := ""
		if name == router.Auto {
			var why string
			want, why = router.Pick(models, task)
			if cut := strings.Index(why, " ("); cut >= 0 {
				why = why[:cut] // the signals are for tests and humans, not supervisor tokens
			}
			note = "[auto → " + want.Name + ": " + why + "]"
		} else {
			found := false
			for _, m := range models {
				if m.Name == name {
					want, found = m, true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("delegate: no model %q in %s", name, modelsPath)
			}
		}
		got, ok := router.Resolve(models, want, availFn)
		if ok && got.Name != want.Name {
			note = "[" + want.Name + " unavailable (" + check(want).why + "); ran on " + got.Name + "]"
		}
		if ok {
			if alt := router.PreferFree(models, got, availFn, free); alt.Name != got.Name {
				note = "[" + got.Name + " slots full; ran on " + alt.Name + "]"
				got = alt
			}
			// Pool members share work evenly; a pinned task that gets
			// re-balanced, and an auto task, both say which member ran it.
			if alt := router.Balance(models, got, availFn, load, free); alt.Name != got.Name {
				if name != router.Auto {
					note = "[" + name + " busier; ran on " + alt.Name + " (pool " + alt.Pool + ")]"
				} else {
					note = "[auto → " + alt.Name + "]"
				}
				got = alt
			}
		}
		planned[got.Name]++
		routes[i] = route{mc: got, note: note}
	}
	return routes, nil
}

// wtInfo is one worktree attempt: its checkout path and strawboss branch.
type wtInfo struct{ path, branch string }

// escalationState carries the per-task context an escalated attempt needs:
// where the task runs, its worktree coordinates, the verify gate, and the
// decorate hook that finalizes an attempt's work. It also tracks the model
// that owns the current outcome and the note chain built so far (newest
// first), so every step that ran is named exactly once in the terse result.
type escalationState struct {
	dir, wtRoot, wtStamp, wtBase string
	taskIdx                      int
	task                         string
	checkSpec                    verify.Spec
	stateDir                     string
	reg                          *registry.Registry
	timeout                      time.Duration
	warn                         func(string)
	policy                       func(context.Context) context.Context
	gate                         *verify.Gate
	decorate                     func(*harness.Result)
	workerDir                    string
	model                        string
	chain                        []string
}

// escalateAttempt re-dispatches the failed outcome prev once on next. With
// --worktree it runs in a FRESH worktree named <stamp>-t<N>-<suffix>,
// branched from the same base commit as the first attempt, and finalized
// like the others; an attempt that never produced a result has its worktree
// removed. The bool reports whether the attempt was dispatched (a worktree
// that could not be created is not).
func (e *escalationState) escalateAttempt(ctx context.Context, prev runner.Outcome,
	next config.ModelConfig, toTop bool, suffix, prompt string) (runner.Outcome, bool) {
	verifyFail := e.gate.LastFailure()
	retryPrompt := prompt
	if verifyFail != "" {
		if e.wtRoot != "" {
			// The retry starts clean from the same base, so the first
			// attempt's edits are not in its tree; tell it what failed.
			retryPrompt += "\n\nA previous attempt at this task failed its check (`" +
				e.checkSpec.Command + "`) in a separate worktree; your worktree starts clean from the same base commit. The failing output was:\n" +
				verifyFail
		} else {
			retryPrompt += "\n\nA previous attempt at this task left the project failing its check (`" +
				e.checkSpec.Command + "`). Its changes are still in the working tree — fix them or redo the task so the check passes:\n" +
				verifyFail
		}
	}
	workerDir := e.workerDir
	retryWT := wtInfo{}
	retryFinalized := false
	if e.wtRoot != "" {
		// Worktree runs retry in a fresh worktree from the same base commit:
		// the previous attempt's partial state stays isolated on its own
		// finalized branch, and this attempt starts clean.
		name := fmt.Sprintf("%s-t%d-%s", e.wtStamp, e.taskIdx+1, suffix)
		path, branch, werr := createWorktreeAt(e.dir, e.wtRoot, name, e.wtBase)
		if werr != nil {
			e.warn(werr.Error())
			target := next.Name
			if toTop {
				target = "top: " + next.Name
			}
			if prev.Err == nil {
				prev.Res.Summary += "\n[escalation to " + target + " skipped: " + werr.Error() + "]"
			} else {
				prev.Err = fmt.Errorf("%v; escalation to %s skipped: %w", prev.Err, target, werr)
			}
			return prev, false
		}
		retryWT = wtInfo{path: path, branch: branch}
		workerDir = path
		if _, err := worktree.CopyIncludes(e.dir, path); err != nil {
			e.warn(err.Error())
		}
		e.gate = verify.NewGate(ctx, workerDir, e.checkSpec)
		wt := retryWT
		gate := e.gate
		e.decorate = func(res *harness.Result) {
			// Verify first, then commit: the retry's result must carry its
			// own check verdict, exactly like a first attempt's.
			gate.Decorate(res)
			finalizeWorktree(res, e.dir, wt.path, wt.branch, e.task)
			retryFinalized = true
		}
	}
	// The retry's clock is created now: the previous attempt's deadline is
	// already spent, so this model's timeout is measured from here.
	retryCtx, cancelRetry := deadline.WithTimeout(ctx, timeoutFor(e.timeout, next))
	out, chain, produced := runEscalated(e.policy(retryCtx), prev, next, e.model, toTop, e.chain,
		retryPrompt, e.task, workerDir, e.stateDir, e.reg, e.warn, e.decorate)
	cancelRetry()
	e.workerDir = workerDir
	e.chain = chain
	if produced {
		e.model = next.Name
	}
	if retryWT.path != "" && !retryFinalized {
		// The retry never produced a result: its fresh worktree has nothing
		// of value either.
		if rmErr := worktree.Remove(e.dir, retryWT.path, retryWT.branch); rmErr != nil {
			e.warn(rmErr.Error())
		}
	}
	return out, true
}

// runEscalated re-dispatches a failed task once on the next model config.
// The final terse result must tell the whole story in one place: what the
// cheap model did, and how the escalation went. chain holds the notes from
// earlier escalation steps (newest first), each naming a step exactly once.
// toTop marks the final escalation to the one top = true entry. The returns
// are the outcome, the updated chain, and whether the retry produced its own
// result; a retry that never ran keeps the previous, richer outcome.
func runEscalated(ctx context.Context, first runner.Outcome, next config.ModelConfig, firstModel string,
	toTop bool, chain []string, prompt, task, workerDir, stateDir string, reg *registry.Registry,
	warn func(string), decorate func(*harness.Result)) (runner.Outcome, []string, bool) {
	firstDesc := ""
	if first.Err != nil {
		firstDesc = "error: " + first.Err.Error()
	} else {
		// first's summary may already carry the chain from earlier steps:
		// its own failure is what this note must describe.
		own := first.Res.Summary
		if len(chain) > 0 {
			own = strings.TrimPrefix(own, strings.Join(chain, "\n")+"\n")
		}
		firstDesc = firstLineN(own, 120)
	}
	note := "[escalated from " + firstModel + ", which failed: " + firstDesc + "]"
	var nextChain []string
	if toTop {
		nextChain = append([]string{"[escalated to top: " + next.Name + "]", note}, chain...)
	} else {
		nextChain = append([]string{note}, chain...)
	}

	h, err := runner.NewHarness(next, workerDir, stateDir)
	if err == nil {
		oc := runner.Run(ctx, h, reg, next, prompt, task, workerDir, warn, decorate)
		if oc.Err == nil {
			oc.Res.Summary = strings.Join(nextChain, "\n") + "\n" + oc.Res.Summary
			// The previous attempts' files are still in the tree: the stray
			// check and the blame attribution must see them too.
			oc.Added = unionAdded(first.Added, oc.Added)
			oc.Changed = unionAdded(first.Changed, oc.Changed)
			return oc, nextChain, true
		}
		err = oc.Err
	}
	// Escalation never produced a result: report the previous attempt, noting
	// the dead end so the supervisor doesn't re-dispatch to that model.
	target := next.Name
	if toTop {
		target = "top: " + next.Name
	}
	errLine := "[escalation to " + target + " errored: " + err.Error() + "]"
	if first.Err != nil {
		first.Err = fmt.Errorf("%s failed (%s); escalation to %s errored: %v", firstModel, firstDesc, target, err)
		return first, chain, false
	}
	first.Res.Summary += "\n" + errLine
	return first, append(chain, errLine), false
}

// worktreeBase returns repoDir's current HEAD commit. Every attempt for a
// delegate call branches from this one base, so an escalated retry in
// --worktree mode starts from the same commit as the first attempt rather
// than from whatever HEAD has become while the first attempt ran.
func worktreeBase(repoDir string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repoDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// createWorktreeAt adds a worktree at <root>/<name> on a new branch
// strawboss/<name>, branched from the given base commit. It mirrors
// worktree.Create, but pins the base commit so a retry cannot drift.
func createWorktreeAt(repoDir, root, name, base string) (path, branch string, err error) {
	path = filepath.Join(root, name)
	branch = worktree.BranchPrefix + name
	cmd := exec.Command("git", "worktree", "add", "-b", branch, path, base)
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("creating worktree: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return path, branch, nil
}

// finalizeWorktree commits whatever the worker left in its worktree onto
// its strawboss/* branch (partial work from failures included) and amends
// the terse summary with where the work lives. A worktree with no changes
// is removed — nothing of value is lost. Merging into the user's branch
// is never done here (the branch is the deliverable).
func finalizeWorktree(res *harness.Result, repoDir, path, branch, task string) {
	msg := "strawboss " + res.WorkerID + ": " + firstLineN(task, 60)
	committed, err := worktree.CommitAll(path, msg)
	switch {
	case err != nil:
		res.Summary += "\n[worktree " + path + ": " + err.Error() + "]"
	case committed:
		res.Summary += "\n[work committed on branch " + branch + " — review/merge it; worktree at " + path + "]"
	default:
		note := "\n[no file changes; worktree removed]"
		if rmErr := worktree.Remove(repoDir, path, branch); rmErr != nil {
			note = "\n[no file changes; " + rmErr.Error() + "]"
		}
		res.Summary += note
	}
}

func firstLineN(s string, n int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// failedTaskCounts maps task text to how many workers already FAILED it
// in this run for this model — the input to the delegation-loop guard.
func failedTaskCounts(registryPath, run, model string) map[string]int {
	events, err := (&registry.Registry{Path: registryPath}).Load()
	if err != nil {
		return nil
	}
	taskOf := map[string]string{}
	counts := map[string]int{}
	for _, ev := range events {
		if ev.Run != run {
			continue
		}
		switch ev.Type {
		case "spawned":
			if ev.Model == model {
				taskOf[ev.Worker] = ev.Task
			}
		case "finished":
			if ev.Status == "failed" {
				if task, ok := taskOf[ev.Worker]; ok {
					counts[task]++
				}
			}
		}
	}
	return counts
}
