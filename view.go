package main

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

func (m model) View() string {
	if m.quitting {
		return ""
	}
	switch m.stage {
	case stagePlanning:
		return m.viewProgress(false)
	case stagePrompt:
		return m.viewPrompt()
	case stageShowing:
		return m.viewShowing()
	case stageReview:
		return m.viewReview()
	case stageApplying:
		return m.viewProgress(true)
	}
	return ""
}

func (m model) spinner() string {
	return stCyan.Render(spinnerFrames[m.spin%len(spinnerFrames)])
}

// viewProgress renders the "active list" used by both plan-refresh and apply.
func (m model) viewProgress(applying bool) string {
	var b strings.Builder
	elapsed := time.Since(m.startedAt)

	title := "Planning"
	if m.cfg.sub == "destroy" {
		title = "Planning destroy"
	}
	if applying {
		title = "Applying"
		if m.cfg.sub == "destroy" {
			title = "Destroying"
		}
	}
	if m.interrupted {
		title += " (interrupting — press again to force)"
	}

	mark := m.spinner()
	if m.finished {
		mark, title = stGreen.Render("✓"), "Done"
	}
	b.WriteString("\n " + mark + " " + stBold.Render(title) + "  " + stDim.Render(fmtDur(elapsed)) + "\n")

	if applying {
		b.WriteString(" " + m.progressLine(elapsed) + "\n")
	} else {
		info := []string{}
		if m.refreshed > 0 {
			info = append(info, fmt.Sprintf("%d refreshed", m.refreshed))
		}
		if m.plannedSeen > 0 {
			info = append(info, stYellow.Render(fmt.Sprintf("%d changes detected", m.plannedSeen)))
		}
		text := stDim.Render("refreshing state…")
		if len(info) > 0 {
			text = stDim.Render(strings.Join(info, " • "))
		}
		b.WriteString(gaugeIndent + m.slider() + "  " + text + "\n")
	}
	b.WriteString("\n")

	// active / recently finished tasks
	maxRows := max(m.height-8, 3)
	nameW := max(m.width-24, 20)
	shown := 0
	hidden := 0
	for _, addr := range m.order {
		t := m.tasks[addr]
		if t.status == taskFailed {
			continue // failures render in the diagnostics block below
		}
		if shown >= maxRows {
			hidden++
			continue
		}
		shown++
		name := shorten(addr, nameW)
		glyph, gs := actionGlyph(t.action)
		g := gs.Render(glyph)
		switch t.status {
		case taskRunning:
			line := fmt.Sprintf("   %s %s %s %s", m.spinner(), g, stYellow.Render(name), stDim.Render(fmtDur(time.Since(t.start))))
			if t.note != "" {
				line += " " + stCyan.Render("("+t.note+")")
			}
			b.WriteString(line + "\n")
		case taskDone:
			dur := ""
			if t.elapsed > 0 {
				dur = stDim.Render(fmtDur(time.Duration(t.elapsed * float64(time.Second))))
			}
			fmt.Fprintf(&b, "   %s %s %s %s\n", stGreen.Render("✓"), g, stGreen.Render(name), dur)
		}
	}
	if hidden > 0 {
		b.WriteString("   " + stDim.Render(fmt.Sprintf("… +%d more in flight", hidden)) + "\n")
	}
	if shown == 0 && hidden == 0 {
		b.WriteString("   " + stDim.Render("waiting…") + "\n")
	}

	// sticky failures + diagnostics
	b.WriteString(m.viewFailures(nameW))
	b.WriteString(m.viewDiags(4))

	return b.String()
}

const (
	barW        = 24
	gaugeIndent = "      " // " 100% ": bars without a percent start in the same column
	stallAfter  = 3 * time.Second
	tickEvery   = 120 * time.Millisecond // one frame: the redraw tick
)

// sweep returns the cells [lo, hi) lit by the highlight that crosses the
// bar once no resource has finished for stallAfter, so a long create (a
// database, a cluster) does not look frozen. It moves right to left, against
// the progress, and slows as the bar fills: Harrison et al., "Faster
// Progress Bars" (CHI 2010) found backwards ribbing that decelerates makes
// a bar feel fastest; their ribbing ran all the time, here it shows only
// during a stall. Speeds are 3, 2 then 1 cells per frame, with a pause
// of 4 frames between passes.
func sweep(stall time.Duration, done, total int) (lo, hi int) {
	if stall < stallAfter || total <= 0 {
		return -1, -1
	}
	speed := 1
	switch {
	case done*3 < total:
		speed = 3
	case done*3 < total*2:
		speed = 2
	}
	const band, pause = 2, 4
	travel := (barW+band+speed-1)/speed - 1 // frames with at least one cell lit
	k := int((stall-stallAfter)/tickEvery) % (travel + pause)
	if k >= travel {
		return -1, -1
	}
	pos := barW - (k+1)*speed
	return max(pos, 0), min(pos+band, barW)
}

// slider is an indeterminate bar for when the total is unknown (planning,
// import/move-only applies): an 8-cell cyan run crosses a dim track in 11
// frames (1.3 s) with ease-in-out, like an indeterminate linear progress bar.
func (m model) slider() string {
	const run, cycle = 8, 11
	p := float64(m.spin%cycle) / (cycle - 1)
	e := 2 * p * p
	if p >= 0.5 {
		e = 1 - (2-2*p)*(2-2*p)/2
	}
	x := int(math.Round(-run + float64(barW+run)*e))
	lo, hi := max(x, 0), min(x+run, barW)
	if hi <= lo {
		return stDim.Render(strings.Repeat("─", barW))
	}
	return stDim.Render(strings.Repeat("─", lo)) + stCyan.Render(strings.Repeat("━", hi-lo)) + stDim.Render(strings.Repeat("─", barW-hi))
}

func (m model) progressLine(elapsed time.Duration) string {
	if m.total == 0 { // import/move only: terraform emits no per-resource events
		if m.finished {
			return strings.Repeat(" ", len(gaugeIndent)-1) + stGreen.Render(strings.Repeat("━", barW)) + "  " + stDim.Render("state updated")
		}
		return strings.Repeat(" ", len(gaugeIndent)-1) + m.slider() + "  " + stDim.Render("updating state…")
	}
	total := m.total
	done := m.completed + m.failed
	filled := min(done*barW/total, barW)
	// a line gauge as in ratatui: the percent first, padded so the bar never
	// moves, then a thick done part and a thin rest, which still reads
	// without colour (a dotted rest read as a broken bar)
	lo, hi := -1, -1
	if !m.finished {
		lo, hi = sweep(time.Since(m.lastDone), done, total)
	}
	var bar strings.Builder
	for i := range barW {
		lit := i >= lo && i < hi
		switch {
		case i < filled && lit:
			bar.WriteString(stBold.Render("━"))
		case i < filled:
			bar.WriteString(stGreen.Render("━"))
		case lit:
			bar.WriteString("─")
		default:
			bar.WriteString(stDim.Render("─"))
		}
	}

	// the bar gets one space on each side, as in tqdm, and the done count is
	// padded to the total's width, as in Rich, so neither label moves
	parts := []string{
		fmt.Sprintf("%3d%% %s %*d/%d", done*100/total, bar.String(), len(fmt.Sprint(total)), done, total),
	}
	running := 0
	for _, t := range m.tasks {
		if t.status == taskRunning {
			running++
		}
	}
	if running > 0 {
		parts = append(parts, stYellow.Render(fmt.Sprintf("%d active", running)))
	}
	if m.failed > 0 {
		parts = append(parts, stRed.Render(fmt.Sprintf("%d failed", m.failed)))
	}
	// naive ETA from observed completion rate
	if m.completed >= 2 && elapsed > 5*time.Second && done < total {
		rate := elapsed / time.Duration(done)
		eta := rate * time.Duration(total-done)
		parts = append(parts, stDim.Render("~"+fmtDur(eta)+" left"))
	}
	return strings.Join(parts, "  ")
}

func (m model) viewFailures(nameW int) string {
	var b strings.Builder
	for _, addr := range m.order {
		t := m.tasks[addr]
		if t.status != taskFailed {
			continue
		}
		fmt.Fprintf(&b, "   %s %s %s\n", stRedBold.Render("✗"), stRed.Render(shorten(addr, nameW)), stDim.Render("failed"))
	}
	return b.String()
}

func (m model) viewDiags(n int) string {
	if len(m.diags) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n")
	start := 0
	if len(m.diags) > n {
		start = len(m.diags) - n
		b.WriteString(" " + stDim.Render(fmt.Sprintf("(%d earlier diagnostics)", start)) + "\n")
	}
	for _, d := range m.diags[start:] {
		for _, line := range renderDiagLines(d, m.width, false) {
			b.WriteString(" " + line + "\n")
		}
	}
	return b.String()
}

// renderDiagLines formats a diagnostic. full=true keeps every line whole (for
// the recap printed after the TUI exits, where nothing may be cut off and the
// terminal wraps); otherwise lines are truncated to fit the fixed-height screen.
func renderDiagLines(d *Diagnostic, width int, full bool) []string {
	mark := stRedBold.Render("✗ Error:")
	body := stRed
	if d.Severity == "warning" {
		mark = stYellow.Render("⚠ Warning:")
		body = stYellow
	}
	head := mark + " " + body.Render(clean(d.Summary))
	if d.Address != "" {
		head += stDim.Render("  [" + clean(d.Address) + "]")
	}
	if d.Range != nil && d.Range.Filename != "" {
		head += stDim.Render(fmt.Sprintf("  %s:%d", clean(d.Range.Filename), d.Range.Start.Line))
	}
	lines := []string{head}
	if d.Detail != "" {
		for dl := range strings.SplitSeq(strings.TrimSpace(clean(d.Detail)), "\n") {
			if !full {
				dl = truncRunes(dl, width-6)
			}
			lines = append(lines, "    "+stDim.Render(dl))
		}
	}
	return lines
}

func (m model) viewShowing() string {
	return "\n " + m.spinner() + " " + stBold.Render("Reading plan…") + "\n"
}

// ---- review tree ----

func (m model) viewReview() string {
	var b strings.Builder
	c := m.counts

	title := "Plan"
	if m.cfg.sub == "destroy" {
		title = "Destroy plan"
	}
	if m.cfg.o.refreshOnly {
		title = "Refresh-only plan"
	}
	parts := []string{}
	if c.imports > 0 {
		parts = append(parts, stCyan.Render(fmt.Sprintf("↓%d import", c.imports)))
	}
	if c.invokes > 0 {
		parts = append(parts, stCyan.Render(fmt.Sprintf("▶%d invoke", c.invokes)))
	}
	if c.add > 0 {
		parts = append(parts, stGreen.Render(fmt.Sprintf("+%d add", c.add)))
	}
	if c.change > 0 {
		parts = append(parts, stYellow.Render(fmt.Sprintf("~%d change", c.change)))
	}
	if c.replace > 0 {
		parts = append(parts, stMagenta.Render(fmt.Sprintf("±%d replace", c.replace)))
	}
	if c.destroy > 0 {
		parts = append(parts, stRed.Render(fmt.Sprintf("-%d destroy", c.destroy)))
	}
	if len(parts) == 0 {
		parts = append(parts, stDim.Render("state changes only"))
	}
	header := " " + stBold.Render(title+":") + " " + strings.Join(parts, "  ")
	if len(m.diags) > 0 {
		warns := 0
		for _, d := range m.diags {
			if d.Severity == "warning" {
				warns++
			}
		}
		if warns > 0 {
			header += "  " + stYellow.Render(fmt.Sprintf("⚠ %d", warns))
		}
	}
	b.WriteString("\n" + header + "\n")
	// where an apply would land, kept in view while the tree scrolls
	for i, t := range m.targetLines() {
		label := "       "
		if i == 0 {
			label = "target "
		}
		b.WriteString(" " + stDim.Render(label) + stCyan.Render(truncRunes(t, max(m.width-9, 10))) + "\n")
	}
	b.WriteString(" " + stDim.Render(strings.Repeat("─", max(m.width-2, 1))) + "\n")

	h := m.bodyHeight()
	end := min(m.offset+h, len(m.rows))
	for i := m.offset; i < end; i++ {
		b.WriteString(m.renderRow(i) + "\n")
	}
	for i := end - m.offset; i < h; i++ {
		b.WriteString("\n")
	}

	// footer
	var footer string
	if m.confirm {
		prompt := "Apply this plan?"
		style := stGreen
		if m.cfg.sub == "destroy" || c.destroy > 0 || c.replace > 0 {
			n := c.destroy + c.replace
			prompt = fmt.Sprintf("Apply this plan? (%s will be destroyed)", plural(n, "resource"))
			style = stRedBold
		}
		footer = " " + style.Render(prompt) + stBold.Render("  y") + stDim.Render("es / ") + stBold.Render("n") + stDim.Render("o")
	} else if m.replanAsk {
		// the keys first: a narrow terminal cuts the explanation, not them
		footer = " " + stYellow.Render("Re-run the plan?") + stBold.Render("  y") + stDim.Render("es / ") + stBold.Render("n") + stDim.Render("o") +
			stDim.Render("  same flags and variables, reads the .tf files again")
	} else {
		scroll := ""
		if len(m.rows) > h {
			scroll = fmt.Sprintf(" %d/%d ", m.cursor+1, len(m.rows))
		}
		replan := ""
		if !m.cfg.skipPlan {
			replan = "  " + hint("r", "re-plan")
		}
		footer = " " + hint("↑↓", "move") + "  " + hint("⏎", "expand") + "  " + hint("e/c", "all") + "  " + hint("a", "apply") + replan + "  " + hint("q", "quit") + stDim.Render(scroll)
	}
	b.WriteString(footer)
	return b.String()
}

func (m model) renderRow(i int) string {
	r := m.rows[i]
	w := max(m.width-6, 20)
	cursorMark := "  "
	isCursor := i == m.cursor
	if isCursor {
		cursorMark = stCyan.Render("│ ")
	}

	switch r.kind {
	case rowSection:
		style := stSection
		if r.action != "" {
			_, s := actionGlyph(r.action)
			style = s.Bold(true) // section colour follows the action
		}
		return " " + style.Render(r.text)
	case rowNode:
		glyph, style := actionGlyph(r.action)
		text := truncMiddle(r.text, w) // the end tells instances apart
		note := ""
		if rest := w - len([]rune(text)); r.note != "" && rest >= 12 {
			note = "  (" + truncRunes(r.note, rest-5) + ")"
		}
		if isCursor {
			// highlight the whole row, not just the address
			pad := strings.Repeat(" ", max(w-len([]rune(text))-len([]rune(note)), 0))
			return " " + cursorMark + style.Render(glyph) + " " + stCursor.Render(text) + stCursorNote.Render(note+pad)
		}
		return " " + cursorMark + style.Render(glyph) + " " + text + stDim.Render(note)
	case rowDetail:
		var style lipgloss.Style
		switch r.sym {
		case '+':
			style = stGreen
		case '-':
			style = stRed
		case '~':
			style = stYellow
		default:
			style = stDim
		}
		prefix := " " + cursorMark + "    "
		if r.key == "" {
			return prefix + style.Render(string(r.sym)+" "+truncRunes(r.text, w-6))
		}
		out := prefix + style.Render(string(r.sym)) + " " + m.renderAttr(r, w-6)
		if r.forces {
			out += " " + stMagenta.Render("# forces replacement")
		}
		return out
	}
	return ""
}

// maxTargetLines caps the target lines above the tree; past it the rest
// are counted on the last line.
const maxTargetLines = 4

// targetLines is one line per cloud target, so none is cut off the edge.
func (m model) targetLines() []string {
	if len(m.cloud) <= maxTargetLines {
		return m.cloud
	}
	shown := slices.Clone(m.cloud[:maxTargetLines-1])
	return append(shown, fmt.Sprintf("+%d more", len(m.cloud)-len(shown)))
}

// renderAttr draws "key: old → new" with the key column aligned and the old
// and new values coloured, fitting avail cells.
func (m model) renderAttr(r row, avail int) string {
	// a key past the column (a path deep in a JSON document) gives up its
	// middle when the values would not fit beside it: they hold the change
	need := len([]rune(r.old)) + len([]rune(r.new)) // one is empty for + and -
	if r.sym == '~' {
		need += 3 // " → "
	}
	kw := min(max(r.keyW, len([]rune(r.key))), max(r.keyW, avail/2, avail-2-need))
	k := truncMiddle(r.key, kw)
	// colon hugs the key; the padding after it aligns the values
	key := k + stDim.Render(":") + strings.Repeat(" ", kw-len([]rune(k))+1)
	budget := max(avail-kw-2, 8)
	if r.sym == '~' {
		budget = max(budget-3, 8)
		// shrink only what doesn't fit, and never starve the shorter side
		ol, nl := len([]rune(r.old)), len([]rune(r.new))
		ol = min(ol, max(budget/2, budget-nl))
		nl = max(min(nl, budget-ol), 4)
		o, n := focus(r.old, r.new, ol, nl) // where they differ, not their shared start
		return key + valStyle(r.old, stRed).Render(truncRunes(o, ol)) + stDim.Render(" → ") + valStyle(r.new, stGreen).Render(truncRunes(n, nl))
	}
	if r.sym == '-' {
		return key + valStyle(r.old, stRed).Render(truncRunes(r.old, budget))
	}
	return key + valStyle(r.new, stGreen).Render(truncRunes(r.new, budget))
}

// valStyle dims placeholders so real values stand out.
func valStyle(v string, s lipgloss.Style) lipgloss.Style {
	switch v {
	case "null", "(known after apply)", "(sensitive)":
		return stDim
	}
	return s
}

// ---- variable prompt ----

func (m model) viewPrompt() string {
	v := m.queue[0]
	title := "Variable required"
	if n := len(m.vars) + len(m.queue); n > 1 {
		title += fmt.Sprintf("  %d/%d", len(m.vars)+1, n)
	}
	shown := m.input
	help := "text as-is · lists and maps as HCL, e.g. [\"a\",\"b\"]"
	if v.masked() {
		shown = strings.Repeat("•", len([]rune(m.input)))
		help = "input hidden"
	}
	var b strings.Builder
	b.WriteString("\n " + stCyan.Render("?") + " " + stBold.Render(title) + "\n")
	b.WriteString("   " + stBold.Render("var."+v.name))
	if w := v.where(); w != "" {
		b.WriteString("  " + stDim.Render(w))
	}
	b.WriteString("\n\n   " + stCyan.Render("›") + " " + shown + stCyan.Render("▏") + "\n")
	b.WriteString("   " + stDim.Render(help) + "\n\n")
	b.WriteString(" " + hint("⏎", "set") + "  " + hint("esc", "cancel"))
	return b.String()
}
