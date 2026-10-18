package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/joshgriffith1124/strawboss/internal/config"
	"github.com/joshgriffith1124/strawboss/internal/live"
	"github.com/joshgriffith1124/strawboss/internal/slots"
)

// modelStatus is one model's line in `strawboss models`: the probe result
// plus slot bookkeeping, shared by the text table and --json so both report
// the same data. Slot fields stay zero for a model without a slot cap.
type modelStatus struct {
	Name    string `json:"name"`
	Tier    int    `json:"tier"`
	Up      bool   `json:"up"`
	Reason  string `json:"reason"`
	Busy    int    `json:"busy"`
	Slots   int    `json:"slots"`
	Model   string `json:"model"`
	Metered bool   `json:"metered"`
}

// runModels answers "which of my models can take a task right now?" in a
// few dozen tokens instead of delegating an LLM worker to find out: one
// line per model in models.toml order, probed concurrently.
func runModels(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "state directory (default ~/.strawboss)")
	modelsPath := fs.String("models", "", "models.toml path (default <state-dir>/models.toml)")
	jsonOut := fs.Bool("json", false, "print a JSON array instead of the text table")
	if err := fs.Parse(args); err != nil {
		return err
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
	models, err := config.LoadModels(*modelsPath)
	if err != nil {
		return err
	}

	// Probe every model in its own goroutine; the cap keeps one dead
	// endpoint from dragging the whole table with it.
	type probe struct {
		ok  bool
		why string
	}
	probes := make([]probe, len(models))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i, mc := range models {
		wg.Add(1)
		go func(i int, mc config.ModelConfig) {
			defer wg.Done()
			ok, why := live.Available(ctx, mc)
			probes[i] = probe{ok: ok, why: why}
		}(i, mc)
	}
	wg.Wait()

	tiered := config.Tiered(models)
	nameW := 0
	for _, mc := range models {
		if len(mc.Name) > nameW {
			nameW = len(mc.Name)
		}
	}
	slotDir := filepath.Join(*stateDir, "slots")
	statuses := make([]modelStatus, len(models))
	for i, mc := range models {
		st := modelStatus{
			Name:    mc.Name,
			Tier:    mc.Tier,
			Up:      probes[i].ok,
			Model:   mc.Model,
			Metered: mc.Metered(),
		}
		if !st.Up {
			st.Reason = probes[i].why
		}
		if mc.MaxConcurrent > 0 {
			st.Slots = mc.MaxConcurrent
			st.Busy = slots.Busy(slotDir, mc.Name, mc.MaxConcurrent)
		}
		statuses[i] = st
	}

	if *jsonOut {
		b, err := json.MarshalIndent(statuses, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s\n", b)
		return nil
	}

	for _, st := range statuses {
		line := []string{fmt.Sprintf("%-*s", nameW, st.Name)}
		if tiered {
			line = append(line, fmt.Sprintf("tier %d", st.Tier))
		}
		if st.Up {
			line = append(line, "up")
		} else {
			line = append(line, fmt.Sprintf("DOWN (%s)", st.Reason))
		}
		if st.Slots > 0 {
			line = append(line, fmt.Sprintf("slots %d/%d busy", st.Busy, st.Slots))
		}
		line = append(line, st.Model)
		fmt.Fprintln(stdout, strings.Join(line, "  "))
	}
	return nil
}
