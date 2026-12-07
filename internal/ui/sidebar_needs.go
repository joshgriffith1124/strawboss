package ui

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// The NEEDS YOU section leads the AGENTS pane (viewAgentSidebar): the
// items waiting on the operator — unacknowledged failures, branches to
// review, warnings — actionable first.

// failNoticeWindow is how long after ending a failed worker keeps asking
// for attention, provided the operator has not looked at failures since
// (m.failSeen — the Tasks tab/panel or a retry moves it forward).
const failNoticeWindow = 30 * time.Minute

// planWindowWarn is the plan-window usage (5h or 7d) above which the
// rate-limit window becomes a NEEDS YOU warning.
const planWindowWarn = 0.9

// maxNeedsItems caps the item lines under the header.
const maxNeedsItems = 4

// modelDown reports whether a model stat's note says the model cannot take
// work right now — the poller's "endpoint unreachable" / "model not
// loaded" notes (live.Available and the dsh probe use those strings).
func modelDown(note string) bool {
	return strings.Contains(note, "unreachable") || strings.Contains(note, "not loaded")
}

// unseenFailures counts failed workers the operator has not acknowledged:
// ended after the last failSeen mark and still inside the notice window.
func (m Model) unseenFailures() int {
	n := 0
	for _, wk := range m.workers {
		if wk.Status != "failed" {
			continue
		}
		if !wk.Ended.After(m.failSeen) || m.now.Sub(wk.Ended) > failNoticeWindow {
			continue
		}
		n++
	}
	return n
}

// needsYouLines is the sidebar's NEEDS YOU section: items waiting on the
// operator (unacknowledged failures, branches to review, warnings), each
// exactly inner cells wide. Empty when nothing needs attention. There is
// no budget-stop state on the model to warn about — budget refusals live
// in the chat log, not here — so nothing is plumbed for it.
func (m Model) needsYouLines(inner int) []string {
	if inner < 1 {
		return nil
	}
	var items []string
	if n := m.unseenFailures(); n > 0 {
		items = append(items, lr(inner, sErr.Render(fmt.Sprintf("%s %d failed", glyphFail, n)), sFaint.Render("r retry")))
	}
	if m.reviewBranches > 0 {
		items = append(items, lr(inner, fmt.Sprintf("%d branch(es) to review", m.reviewBranches), sFaint.Render("b")))
	}
	// Warnings: models the poller reports as down, and a plan window past
	// the warn line.
	for _, ms := range m.models {
		if modelDown(ms.Note) {
			items = append(items, lr(inner, sAmber.Render(ms.Name+" down"), ""))
		}
	}
	if frac := math.Max(m.fiveHour, m.sevenDay); frac > planWindowWarn {
		items = append(items, lr(inner, sAmber.Render(fmt.Sprintf("plan window %.0f%%", frac*100)), ""))
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) > maxNeedsItems {
		items = items[:maxNeedsItems]
	}
	out := []string{padTo(sAmber.Render("NEEDS YOU"), inner)}
	for _, it := range items {
		out = append(out, padTo(it, inner))
	}
	return out
}
