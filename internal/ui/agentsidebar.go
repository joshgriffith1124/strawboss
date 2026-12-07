package ui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// lr lays out one row: left flush-left, right flush-right, inside exactly
// w cells with at least one cell of space between them. An over-wide left
// is clipped so the right label always keeps its cells.
func lr(w int, left, right string) string {
	if w < 1 {
		return ""
	}
	rw := lipgloss.Width(right)
	if rw >= w {
		return clipTo(right, w)
	}
	room := w - rw - 1
	if lipgloss.Width(left) > room {
		left = clipTo(left, room)
	}
	gap := w - lipgloss.Width(left) - rw
	if gap < 0 {
		gap = 0
	}
	return left + strings.Repeat(" ", gap) + right
}

// viewAgentSidebar is the Agents screen's right rail, matching the mockup's
// two stacked rounded boxes: the live agent roster (supervisor, then workers
// grouped by model) in the AGENTS pane, the fixed-height TOKEN ECONOMY pane
// below it. Exactly h lines, each w cells wide.
func (m Model) viewAgentSidebar(w, h int) string {
	// Mockup: TOKEN ECONOMY owns a fixed 13 rows (rows 32-44 of 45);
	// the AGENTS pane takes whatever is left, dropping roster rows from
	// the bottom when the window can't hold them.
	tokenH := 13
	agentsH := h - tokenH
	if agentsH < 3 {
		agentsH, tokenH = 3, h-3
	}
	inner := w - 2
	if inner < 1 {
		inner = 1
	}
	// NEEDS YOU (sidebar_needs.go) leads the pane: actionable items first,
	// then the live roster with whatever rows remain.
	needs := m.needsYouLines(inner)
	roster := append(needs, m.agentRosterLines(inner, agentsH-3-len(needs))...)
	agents := pane(sDim.Render(fmt.Sprintf("AGENTS (%d)", 1+len(m.listedWorkers()))), "",
		padLines(roster, agentsH-3), w, agentsH, cBord)
	economy := pane(sDim.Render("TOKEN ECONOMY (session)"), "",
		m.viewTokenEconomy(inner), w, tokenH, cBord)
	return lipgloss.JoinVertical(lipgloss.Left, agents, economy)
}

// viewTokenEconomy builds the rows of the TOKEN ECONOMY box (mockup right
// rail, TOKEN ECONOMY (session)). Every row is exactly w cells wide — the
// box's inner width — and the rounded box itself is drawn by the caller.
func (m Model) viewTokenEconomy(w int) []string {
	supIn, supCacheRead, supCacheWrite, supOut := m.supTokens()
	supFresh := supIn + supCacheWrite + supOut

	// Metered workers (Claude Code on the plan) are not free local work:
	// they count on the metered side of the offload ratio.
	local, metered := 0, 0
	for _, wk := range m.workers {
		if wk.Metered {
			metered += wk.In + wk.Out
			continue
		}
		local += wk.In + wk.Out
	}
	supFresh += metered

	// Offload bar: share of fresh tokens the workers produced locally.
	share := 0.0
	if total := local + supFresh; total > 0 {
		share = float64(local) / float64(total)
	}
	cells := int(share*float64(w) + 0.5)
	if cells > w {
		cells = w
	}
	bar := sOK.Render(strings.Repeat("█", cells)) + sFaint.Render(strings.Repeat("░", w-cells))

	planWindow := "—"
	if m.fiveHour > 0 || m.sevenDay > 0 {
		planWindow = fmt.Sprintf("5h %.0f%% · 7d %.0f%%", m.fiveHour*100, m.sevenDay*100)
	}

	avgResult := "—"
	if n := len(m.delegationResultTokens); n > 0 {
		sum := 0
		for _, t := range m.delegationResultTokens {
			sum += t
		}
		avgResult = fmt.Sprintf("%d tok", sum/n)
	}

	var thr float64
	for _, wk := range m.workers {
		if wk.Status != "running" {
			continue
		}
		thr += m.liveRate(wk.ID)
	}

	lines := []string{
		lr(w, sDim.Render("Plan (sup)"), sText.Render(formatTokens(supFresh-metered)+"  $0.00")),
	}
	if metered > 0 || m.meteredRuns > 0 {
		meteredCost := 0.0
		for _, c := range m.meteredCost {
			meteredCost += c
		}
		lines = append(lines, lr(w, sDim.Render("Plan (workers)"), sAmber.Render(formatTokens(metered)+fmt.Sprintf("  ~$%.2f", meteredCost))))
	}
	return append(lines,
		lr(w, sDim.Render("Local (free)"), sTeal.Render(formatTokens(local)+"  $0.00")),
		lr(w, sDim.Render("Cached reads"), sText.Render(formatTokens(supCacheRead))),
		bar,
		lr(w, sDim.Render("Offload ratio"), sText.Render(fmt.Sprintf("%.1f%%", share*100))),
		lr(w, sDim.Render("Notional API value"), sText.Render(fmt.Sprintf("$%.2f", m.supCost))),
		lr(w, sDim.Render("Plan window"), sText.Render(planWindow)),
		lr(w, sDim.Render("Avg result"), sText.Render(avgResult)),
		lr(w, sDim.Render("Avg throughput"), sText.Render(fmt.Sprintf("%.0f tok/s", thr))),
	)
}

// listedWorkers are the workers the Agents roster lists: running and
// queued. Failed workers get no roster row — the NEEDS YOU section
// (sidebar_needs.go) summarizes them — and done workers leave the page:
// they need no live row, and the Tasks tab keeps them for retry and undo.
// The roster reports their count in the model group header instead.
func (m Model) listedWorkers() []workerRow {
	var out []workerRow
	for _, wk := range m.sortedWorkers() {
		switch wk.Status {
		case "running", "queued":
			out = append(out, wk)
		}
	}
	return out
}

// modelHeaderLayout draws one model group's capacity line: "● <name>"
// flush left, and flush right a slot meter (one cell per configured slot,
// filled for busy) plus busy/slots and, when it fits, the model's live
// tok/s. The line degrades to fit: the rate drops first, then the meter
// cells (busy/slots stays), and the done-count glyph survives only while
// there is room for it. Exactly inner cells wide whenever inner >= 1.
func modelHeaderLayout(inner int, name string, slots, busy, running, done int, tokS float64) string {
	// Bold: the model is the top level, its workers hang beneath it.
	base := sBoldT.Render("● " + name)
	left := base
	if done > 0 {
		left += " " + sOK.Render(fmt.Sprintf("%d%s", done, glyphDone))
	}

	var right, rightNoRate string
	if slots > 0 {
		filled := busy
		if filled > slots {
			filled = slots
		}
		meter := sRun.Render(strings.Repeat("▮", filled)) + sFaint.Render(strings.Repeat("▯", slots-filled))
		right = meter + " " + fmt.Sprintf("%d/%d", busy, slots)
		rightNoRate = right
		if tokS > 0 {
			right += " " + sDim.Render(fmt.Sprintf("%.0ft/s", tokS))
		}
	} else {
		// Uncapped model: the compact running count, as the roster has
		// always shown it ("2●").
		right = sRun.Render(fmt.Sprintf("%d%s", running, glyphRun))
		rightNoRate = right
		if tokS > 0 {
			right += " " + sDim.Render(fmt.Sprintf("%.0ft/s", tokS))
		}
	}

	// A candidate fits when lr can keep the whole left label beside the
	// right label with at least one gap cell.
	fits := func(l, r string) bool {
		return lipgloss.Width(l)+lipgloss.Width(r)+1 <= inner
	}
	count := fmt.Sprintf("%d/%d", busy, slots)
	switch {
	case fits(left, right):
		return lr(inner, left, right)
	case fits(left, rightNoRate):
		return lr(inner, left, rightNoRate) // rate dropped first
	case slots > 0:
		// The meter says what busy/slots says, so the number yields before
		// the bar; then the done-count glyph; the number alone is the last
		// resort for a meter that cannot fit at all.
		filled := min(busy, slots)
		meter := sRun.Render(strings.Repeat("▮", filled)) + sFaint.Render(strings.Repeat("▯", slots-filled))
		for _, c := range [][2]string{{left, meter}, {base, meter}, {left, count}} {
			if fits(c[0], c[1]) {
				return lr(inner, c[0], c[1])
			}
		}
		return lr(inner, base, count)
	default:
		// Uncapped model: last resort drops the done-count glyph.
		return lr(inner, base, rightNoRate)
	}
}

// agentRosterLines builds the Agents box content: the supervisor group,
// then a group header for every configured model in its panel order (so
// idle capacity stays visible), plus any model a listed worker reports
// that the config doesn't name. A model's header is its capacity line;
// its rows are the running/queued workers, two lines each. Failed workers
// have no rows (NEEDS YOU summarizes them); done workers only show in the
// header's done count. When the budget can't hold every worker pair, the
// roster keeps the first ones and collapses the rest to a faint
// "… N more" marker.
func (m Model) agentRosterLines(inner, budget int) []string {
	lines := []string{
		lr(inner, sBoldT.Render("● Supervisor"), ""),
	}
	state := sDim.Render("idle")
	if m.streaming != "" || m.supStatus != "" {
		state = sSup.Render("● working")
	}
	lines = append(lines, lr(inner, sFaint.Render("└ ")+" "+sText.Render("claude-supervisor"), state))
	supIn, _, supCacheW, supOut := m.supTokens()
	supModel := m.supModel
	if supModel == "" {
		supModel = "—"
	}
	lines = append(lines, lr(inner, "   "+sDim.Render(supModel), sDim.Render(formatTokens(supIn+supCacheW+supOut)+" tok")))

	listed := m.listedWorkers()

	// Model groups: configured models in their panel order — every one
	// gets a header, even with no listed worker — then any model a
	// listed worker reports that the config hasn't named.
	seen := make(map[string]bool, len(m.models)+1)
	names := make([]string, 0, len(m.models)+1)
	for _, ms := range m.models {
		if !seen[ms.Name] {
			seen[ms.Name] = true
			names = append(names, ms.Name)
		}
	}
	groupName := func(model string) string {
		if model == "" {
			return "(none)"
		}
		return model
	}
	for _, wk := range listed {
		if n := groupName(wk.Model); !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}

	byModel := make(map[string][]workerRow, len(names))
	for _, wk := range listed {
		byModel[groupName(wk.Model)] = append(byModel[groupName(wk.Model)], wk)
	}

	// Done counts still show in the header even though the rows are gone.
	doneByModel := make(map[string]int)
	for _, wk := range m.workers {
		if wk.Status == "done" {
			doneByModel[groupName(wk.Model)]++
		}
	}

	// Budget: the fixed lines are the supervisor section plus one header
	// per model group; every other row is a worker pair.
	fixed := 3 + len(names)
	room := budget - fixed
	if room < 0 {
		room = 0
	}
	keep := make(map[string]bool, len(listed))
	if len(listed)*2 > room {
		slots := room - 1 // reserve the "… N more" marker
		if slots < 0 {
			slots = 0
		}
		for _, wk := range listed {
			if len(keep) >= slots/2 {
				break
			}
			keep[wk.ID] = true
		}
	} else {
		for _, wk := range listed {
			keep[wk.ID] = true
		}
	}

	sel := m.selectedWorker()
	dropped := 0
	for _, n := range names {
		wks := byModel[n]
		running, busy, slots, tokS := 0, len(wks), 0, 0.0
		for _, ms := range m.models {
			if ms.Name == n {
				slots, tokS = ms.Slots, ms.TokSec
				break
			}
		}
		for _, wk := range wks {
			if wk.Status == "running" {
				running++
			}
		}
		lines = append(lines, modelHeaderLayout(inner, n, slots, busy, running, doneByModel[n], tokS))
		// Workers hang under their model as a tree: "├"/"└" on the id
		// line, "│"/blank continuing onto the task line.
		var shown []workerRow
		for _, wk := range wks {
			if !keep[wk.ID] {
				dropped++
				continue
			}
			shown = append(shown, wk)
		}
		for i, wk := range shown {
			branch, cont := "├ ", "│ "
			if i == len(shown)-1 {
				branch, cont = "└ ", "  "
			}
			isSel := sel != nil && sel.ID == wk.ID
			mark := " "
			if isSel {
				mark = sRunB.Render("▸")
			}
			toks := "—"
			if wk.In+wk.Out > 0 {
				toks = formatTokens(wk.In + wk.Out)
			}
			l1 := lr(inner, sFaint.Render(branch)+mark+sText.Render(wk.ID), statusGlyph(wk.Status, m.pulse)+" "+sDim.Render(wk.Status))
			l2 := lr(inner, sFaint.Render(cont)+" "+sDim.Render(truncPlain(wk.Task, inner-11)), sDim.Render(toks))
			if isSel {
				l1 = sSelRow.Render(l1)
				l2 = sSelRow.Render(l2)
			}
			lines = append(lines, l1, l2)
		}
	}
	if dropped > 0 {
		lines = append(lines, lr(inner, sFaint.Render(fmt.Sprintf("… %d more", dropped)), ""))
	}
	return lines
}

// viewBottomPanel is the Agents screen's bottom strip: a Tasks/Logs/
// Metrics tab row over the matching content, in a pane exactly h lines
// tall.
func (m Model) viewBottomPanel(w, h int) string {
	if h < 3 {
		h = 3
	}
	var head string
	for i, name := range []string{"Tasks", "Logs", "Metrics"} {
		if i > 0 {
			head += "  "
		}
		if i == m.bottomTab {
			head += sRunB.Underline(true).Render(name)
		} else {
			head += sFaint.Render(name)
		}
	}
	var body []string
	switch m.bottomTab {
	case bottomTasks:
		body = m.workerTableLines(w-2, h-4)
	case bottomLogs:
		body = m.logLines(w-2, h-3)
	case bottomMetrics:
		body = strings.Split(m.viewMetrics(w-2), "\n")
	}
	border, right := cBord, sFaint.Render("⇧⇥ to focus")
	if m.focus == focusBottom {
		border, right = cFocus, sDim.Render("←→ switch")
	}
	return pane(head, right, padLines(body, h-3), w, h, border)
}
