package ui

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/x/ansi"
	"github.com/ionut-t/goeditor"
	"github.com/ionut-t/goeditor/core"
)

// errFileChanged means the file on disk no longer matches the baseline the
// editor loaded. The save is refused (conflictArmed stays set) until the
// operator presses ctrl+s again, which overwrites.
var errFileChanged = errors.New("file changed on disk since it was loaded")

// editorThemeName is the chroma style the editor highlights with; it matches
// the preview pane's "github-dark".
const editorThemeName = "github-dark"

// editorPane wraps a goeditor model for one file. It is held by pointer in
// filesState because goeditor.Model is a value type that the UI copies
// around with the whole Model on every Update.
type editorPane struct {
	ed   goeditor.Model
	root string
	rel  string

	// loaded is the on-disk baseline: a save is a conflict when modTime or
	// size no longer match. mode is the file's permission bits, restored on
	// save; trailingNewline remembers whether the loaded text ended in \n
	// (goeditor drops one trailing newline from its buffer).
	modTime         time.Time
	size            int64
	mode            fs.FileMode
	trailingNewline bool

	// conflictArmed: a save hit errFileChanged; the next save overwrites.
	// discardArmed: ctrl+q warned about unsaved edits; the next ctrl+q discards.
	conflictArmed bool
	discardArmed  bool

	// Selection is GUI-style, not Vim's cursor-on-a-character: selAnchor and
	// selEnd are insertion points, so shift+right selects exactly one
	// character. The editor paints [min(anchor,end), max(anchor,end)) through
	// its inclusive VisualStart/cursor selection, which syncSelection maps.
	selActive bool
	selAnchor core.Position
	selEnd    core.Position

	// register is the editor's own clipboard, beside the system one: paste
	// falls back to it when the terminal clipboard is unavailable.
	register string

	// find is the ctrl+f prompt: a one-line textinput at the bottom of the
	// pane. Matches are recomputed on every keystroke; findOrigin is the
	// cursor where the prompt opened, so incremental typing searches from
	// there rather than drifting with the selected match.
	findActive  bool
	findInput   textinput.Model
	findOrigin  core.Position
	findQuery   string
	findMatches []core.Position
	findIdx     int

	w, h int // pane size handed to the editor (view calls SetSize on change)
	vh   int // editor viewport height (one row less while find is open)
}

// newEditorPane loads root/rel into a goeditor model sized w×h. It refuses
// binaries and files over previewMaxBytes, because neither can be edited
// in-place with a text buffer. The editor runs without vim modal editing:
// every key is text, which is what the Files tab promises the operator.
func newEditorPane(root, rel string, w, h int) (*editorPane, error) {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	abs := filepath.Join(root, rel)

	f, err := os.Open(abs)
	if err != nil {
		return nil, fmt.Errorf("edit %s: %w", rel, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("edit %s: %w", rel, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("edit %s: is a directory", rel)
	}
	if st.Size() > previewMaxBytes {
		return nil, fmt.Errorf("edit %s: %s — too large to edit in-pane (2 MB max)", rel, previewSize(st.Size()))
	}

	data, err := readEditorFile(f)
	if err != nil {
		return nil, fmt.Errorf("edit %s: %w", rel, err)
	}
	if editorBinary(data) {
		return nil, fmt.Errorf("edit %s: binary file — no in-pane editing", rel)
	}

	ed := goeditor.New(w, h, goeditor.WithDarkBackground(true))
	ed.DisableVimMode(true)
	ed.Focus()
	ed.WithTheme(editorTheme())
	ed.SetBytes(data)
	// SetBytes leaves the saved-content baseline at the empty buffer, so a
	// freshly loaded file would look dirty. Mark it saved immediately.
	ed.GetEditor().GetBuffer().SaveContent()
	if lang := editorLanguage(rel, data); lang != "" {
		ed.SetLanguage(lang, editorThemeName)
	}

	return &editorPane{
		ed:              ed,
		root:            root,
		rel:             rel,
		modTime:         st.ModTime(),
		size:            st.Size(),
		mode:            st.Mode().Perm(),
		trailingNewline: bytes.HasSuffix(data, []byte("\n")),
		findInput:       textinput.New(),
		w:               w,
		h:               h,
	}, nil
}

// readEditorFile reads a whole file, bounded by previewMaxBytes.
func readEditorFile(f *os.File) ([]byte, error) {
	return io.ReadAll(io.LimitReader(f, previewMaxBytes))
}

// editorBinary applies the preview pane's binary test to a whole file: a NUL
// byte in the first 8 KB, or text that is not valid UTF-8.
func editorBinary(data []byte) bool {
	sniff := data
	if len(sniff) > previewSniffBytes {
		sniff = sniff[:previewSniffBytes]
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return true
	}
	return !utf8.Valid(data)
}

// editorLanguage picks a chroma lexer for rel: the file name first, then a
// content analysis (as the preview does). It returns "" for plain text.
func editorLanguage(rel string, data []byte) string {
	lexer := lexers.Match(filepath.Base(rel))
	if lexer == nil {
		lexer = lexers.Analyse(string(data))
	}
	if lexer == nil {
		return ""
	}
	cfg := lexer.Config()
	if cfg.Name == "plaintext" {
		return ""
	}
	if len(cfg.Aliases) > 0 {
		return cfg.Aliases[0]
	}
	return cfg.Name
}

// editorTheme is goeditor's dark theme nudged toward the Files pane palette:
// faint line numbers, a subtle current-line band, and the selection colour.
func editorTheme() goeditor.Theme {
	t := goeditor.DefaultTheme(true)
	t.InsertModeStyle = lipgloss.NewStyle().Foreground(cTerm).Background(cFocus).Bold(true)
	t.LineNumberStyle = lipgloss.NewStyle().Foreground(cFaint).Width(4).Align(lipgloss.Right)
	t.CurrentLineNumberStyle = lipgloss.NewStyle().Foreground(cDim).Width(4).Align(lipgloss.Right)
	t.CurrentLineStyle = lipgloss.NewStyle().Background(cSel)
	t.SelectionStyle = lipgloss.NewStyle().Background(cKeyBg)
	return t
}

// update forwards msg to the editor and returns its command. tea.PasteMsg is
// translated into key presses because goeditor's model only inserts text from
// keys: bracketed paste would otherwise be dropped. With a selection, the
// paste replaces it, as a GUI editor does. While the find prompt is open the
// paste goes to the prompt instead.
func (e *editorPane) update(msg tea.Msg) tea.Cmd {
	if e.findActive {
		var cmd tea.Cmd
		e.findInput, cmd = e.findInput.Update(msg)
		if _, ok := msg.(tea.PasteMsg); ok {
			e.updateFindQuery()
		}
		return cmd
	}
	if paste, ok := msg.(tea.PasteMsg); ok {
		if e.selActive {
			e.deleteSelection()
		}
		var cmds []tea.Cmd
		for _, r := range paste.Content {
			var k tea.KeyPressMsg
			switch r {
			case '\n':
				k = tea.KeyPressMsg{Code: tea.KeyEnter}
			case '\t':
				k = tea.KeyPressMsg{Code: tea.KeyTab}
			default:
				k = tea.KeyPressMsg{Code: r, Text: string(r)}
			}
			var cmd tea.Cmd
			e.ed, cmd = e.ed.Update(k)
			cmds = append(cmds, cmd)
		}
		return tea.Batch(cmds...)
	}
	var cmd tea.Cmd
	e.ed, cmd = e.ed.Update(msg)
	return cmd
}

// view returns exactly h lines of width w. The editor's viewport already pads
// to its size, so this is a defensive clip/pad for degenerate widths. While
// the find prompt is open the editor gives up its last line to the prompt, so
// the pane still renders exactly h lines.
func (e *editorPane) view(w, h int) string {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	viewH := h
	if e.findActive && h > 1 {
		viewH = h - 1
	}
	if w != e.w || h != e.h || viewH != e.vh {
		e.w, e.h, e.vh = w, h, viewH
		e.ed.SetSize(w, viewH)
	}
	src := strings.Split(e.ed.View(), "\n")
	out := make([]string, h)
	for i := 0; i < viewH; i++ {
		ln := ""
		if i < len(src) {
			ln = src[i]
		}
		ln = ansi.Truncate(ln, w, "")
		out[i] = padTo(ln, w)
	}
	if e.findActive {
		out[h-1] = padTo(e.findLine(w), w)
	}
	return strings.Join(out, "\n")
}

// refresh rebuilds the model's cached layout after a selection, cursor or
// buffer change made through the core API. goeditor exposes no refresh, but
// SetSize re-runs handleContentChange and the visible slice.
func (e *editorPane) refresh() {
	h := e.h
	if e.findActive && h > 1 {
		h--
	}
	e.vh = h
	e.ed.SetSize(e.w, h)
}

// dirty reports whether the buffer has unsaved changes.
func (e *editorPane) dirty() bool {
	return e.ed.HasChanges()
}

// save writes the buffer atomically (temp file in the same directory plus
// rename, keeping the file mode). If the file changed on disk since load it
// returns errFileChanged and arms conflictArmed; a second save while armed
// overwrites. On success the baseline and the editor's saved-content mark are
// both reset, so dirty() reads false.
func (e *editorPane) save() error {
	abs := filepath.Join(e.root, e.rel)

	content := e.ed.GetCurrentContent()
	if e.trailingNewline && content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n" // goeditor's buffer drops one trailing newline
	}

	if !e.conflictArmed {
		st, err := os.Stat(abs)
		if err != nil {
			return fmt.Errorf("save %s: %w", e.rel, err)
		}
		if !st.ModTime().Equal(e.modTime) || st.Size() != e.size {
			e.conflictArmed = true
			return errFileChanged
		}
	}

	mode := e.mode
	if mode == 0 {
		mode = 0o644
	}
	if err := writeFileAtomic(abs, []byte(content), mode); err != nil {
		return fmt.Errorf("save %s: %w", e.rel, err)
	}

	st, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("save %s: %w", e.rel, err)
	}
	e.modTime, e.size, e.mode = st.ModTime(), st.Size(), st.Mode().Perm()
	e.conflictArmed = false
	e.discardArmed = false
	e.ed.GetEditor().GetBuffer().SaveContent()
	return nil
}

// editorPasteMsg carries text read from the system clipboard by the
// OnPasteText hook. It arrives from outside the Update loop; an error or
// empty text falls back to the editor's internal register.
type editorPasteMsg struct {
	Text string
	Err  error
}

// cursorPos is the editor's insertion point.
func (e *editorPane) cursorPos() core.Position {
	return e.ed.GetEditor().GetBuffer().GetCursor().Position
}

// lineLen is row's rune count.
func (e *editorPane) lineLen(row int) int {
	return e.ed.GetEditor().GetBuffer().LineRuneCount(row)
}

// setCursorPos moves the insertion point and rebuilds the render.
func (e *editorPane) setCursorPos(pos core.Position) {
	buf := e.ed.GetEditor().GetBuffer()
	c := buf.GetCursor()
	c.Position = pos
	c.Preferred = pos.Col
	buf.SetCursor(c)
	e.refresh()
}

// beginSelection anchors a new selection at the insertion point.
func (e *editorPane) beginSelection() {
	if e.selActive {
		return
	}
	e.selAnchor = e.cursorPos()
	e.selEnd = e.selAnchor
	e.selActive = true
}

// selectionRange returns the normalized half-open selection [start, end).
func (e *editorPane) selectionRange() (start, end core.Position, ok bool) {
	if !e.selActive {
		return core.Position{}, core.Position{}, false
	}
	start, end = core.NormalizeSelection(e.selAnchor, e.selEnd)
	return start, end, true
}

// inclusiveEnd is the character goeditor's cursor must sit on to paint the
// selection ending (exclusively) at end: one rune before it.
func (e *editorPane) inclusiveEnd(end core.Position) core.Position {
	if end.Col > 0 {
		return core.Position{Row: end.Row, Col: end.Col - 1}
	}
	if end.Row > 0 {
		row := end.Row - 1
		return core.Position{Row: row, Col: max(0, e.lineLen(row)-1)}
	}
	return end
}

// syncSelection hands the half-open range to goeditor's inclusive selection
// state and puts the cursor on its last character for painting.
func (e *editorPane) syncSelection() {
	start, end, ok := e.selectionRange()
	if !ok {
		return
	}
	ed := e.ed.GetEditor()
	st := ed.GetState()
	st.VisualStart = start
	st.YankSelection = core.SelectionNone
	ed.SetState(st)

	buf := ed.GetBuffer()
	c := buf.GetCursor()
	c.Position = e.inclusiveEnd(end)
	c.Preferred = c.Position.Col
	buf.SetCursor(c)
	e.refresh()
}

// clearSelection drops the selection and leaves the insertion point at its
// active end (where shift-selection finished), as a GUI editor does.
func (e *editorPane) clearSelection() {
	if !e.selActive {
		return
	}
	end := e.selEnd
	e.selActive = false
	e.ed.GetEditor().ResetSelection()
	e.setCursorPos(end)
}

// setSelection selects the half-open range [anchor, end).
func (e *editorPane) setSelection(anchor, end core.Position) {
	e.selAnchor, e.selEnd = anchor, end
	if anchor == end {
		e.selActive = false
		e.ed.GetEditor().ResetSelection()
		e.setCursorPos(end)
		return
	}
	e.selActive = true
	e.syncSelection()
}

// selectAll selects the whole buffer.
func (e *editorPane) selectAll() {
	buf := e.ed.GetEditor().GetBuffer()
	last := buf.LineCount() - 1
	e.setSelection(core.Position{Row: 0, Col: 0}, core.Position{Row: last, Col: e.lineLen(last)})
}

// extendSelection moves the selection's active end by one arrow/home/end
// press. The anchor stays put; collapsing onto it clears the selection.
func (e *editorPane) extendSelection(key string) {
	if !e.selActive {
		e.beginSelection()
	}
	pos := e.selEnd
	row, col := pos.Row, pos.Col
	lastRow := e.ed.GetEditor().GetBuffer().LineCount() - 1
	switch key {
	case "shift+left":
		if col > 0 {
			col--
		} else if row > 0 {
			row--
			col = e.lineLen(row)
		}
	case "shift+right":
		if col < e.lineLen(row) {
			col++
		} else if row < lastRow {
			row++
			col = 0
		}
	case "shift+up":
		if row > 0 {
			row--
			col = min(col, e.lineLen(row))
		}
	case "shift+down":
		if row < lastRow {
			row++
			col = min(col, e.lineLen(row))
		}
	case "shift+home":
		col = 0
	case "shift+end":
		col = e.lineLen(row)
	}
	pos = core.Position{Row: row, Col: col}
	e.selEnd = pos
	if pos == e.selAnchor {
		e.selActive = false
		e.ed.GetEditor().ResetSelection()
		e.setCursorPos(pos)
		return
	}
	e.syncSelection()
}

// moveLineStart moves the insertion point to column 0.
func (e *editorPane) moveLineStart() {
	pos := e.cursorPos()
	pos.Col = 0
	e.setCursorPos(pos)
}

// moveLineEnd moves the insertion point past the line's last character.
func (e *editorPane) moveLineEnd() {
	pos := e.cursorPos()
	pos.Col = e.lineLen(pos.Row)
	e.setCursorPos(pos)
}

// selectionText returns the selected text, half-open. It reports false when
// no selection is active; an empty selection (e.g. an empty line) reports
// true with "".
func (e *editorPane) selectionText() (string, bool) {
	start, end, ok := e.selectionRange()
	if !ok {
		return "", false
	}
	buf := e.ed.GetEditor().GetBuffer()
	if start.Row == end.Row {
		line := buf.GetLineRunes(start.Row)
		lo := min(start.Col, len(line))
		hi := min(end.Col, len(line))
		if lo >= hi {
			return "", true
		}
		return string(line[lo:hi]), true
	}
	var b strings.Builder
	first := buf.GetLineRunes(start.Row)
	if lo := min(start.Col, len(first)); lo < len(first) {
		b.WriteString(string(first[lo:]))
	}
	b.WriteRune('\n')
	for row := start.Row + 1; row < end.Row; row++ {
		b.WriteString(string(buf.GetLineRunes(row)))
		b.WriteRune('\n')
	}
	last := buf.GetLineRunes(end.Row)
	if hi := min(end.Col, len(last)); hi > 0 {
		b.WriteString(string(last[:hi]))
	}
	return b.String(), true
}

// selectionCount is how many runes DeleteRunesAt must remove to delete the
// half-open range [start, end), counting the newlines between lines.
func (e *editorPane) selectionCount(start, end core.Position) int {
	if start.Row == end.Row {
		return max(0, end.Col-start.Col)
	}
	count := e.lineLen(start.Row) - start.Col + 1 // first line tail + line break
	for row := start.Row + 1; row < end.Row; row++ {
		count += e.lineLen(row) + 1
	}
	count += end.Col
	return count
}

// deleteSelection removes the selected range and leaves the cursor at its
// start. It reports false when nothing was selected.
func (e *editorPane) deleteSelection() bool {
	start, end, ok := e.selectionRange()
	if !ok {
		return false
	}
	buf := e.ed.GetEditor().GetBuffer()
	if count := e.selectionCount(start, end); count > 0 {
		_ = buf.DeleteRunesAt(start.Row, start.Col, count)
	}
	e.selActive = false
	e.ed.GetEditor().ResetSelection()
	e.setCursorPos(start)
	return true
}

// currentLineText is the clipboard form of the cursor line: its text plus
// the line break.
func (e *editorPane) currentLineText() string {
	return string(e.ed.GetEditor().GetBuffer().GetLineRunes(e.cursorPos().Row)) + "\n"
}

// cutCurrentLine deletes the cursor's line (and its line break, unless it is
// the last line) and leaves the cursor at column 0.
func (e *editorPane) cutCurrentLine() {
	buf := e.ed.GetEditor().GetBuffer()
	row := e.cursorPos().Row
	n := e.lineLen(row)
	if row < buf.LineCount()-1 {
		_ = buf.DeleteRunesAt(row, 0, n+1)
	} else {
		_ = buf.DeleteRunesAt(row, 0, n)
	}
	e.selActive = false
	e.ed.GetEditor().ResetSelection()
	e.setCursorPos(core.Position{Row: row, Col: 0})
}

// insertText inserts text at the cursor, replacing a selection. Newlines are
// honoured and the cursor lands after the inserted text.
func (e *editorPane) insertText(text string) error {
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if e.selActive {
		e.deleteSelection()
	}
	buf := e.ed.GetEditor().GetBuffer()
	row, col := e.cursorPos().Row, e.cursorPos().Col
	if err := buf.InsertRunesAt(row, col, []rune(text)); err != nil {
		return fmt.Errorf("paste: %w", err)
	}
	parts := strings.Split(text, "\n")
	e.setCursorPos(core.Position{Row: row + len(parts) - 1, Col: utf8.RuneCountInString(parts[len(parts)-1])})
	return nil
}

// pasteRegister inserts the editor's internal clipboard at the cursor.
func (e *editorPane) pasteRegister() error {
	return e.insertText(e.register)
}

// openFind shows the ctrl+f prompt and returns its focus command.
func (e *editorPane) openFind() tea.Cmd {
	e.findActive = true
	e.findInput.Prompt = "find: "
	e.findInput.SetValue("")
	e.findInput.SetWidth(max(1, e.w-8))
	origin := e.cursorPos()
	if e.selActive {
		origin = e.selEnd
	}
	e.clearSelection()
	e.findOrigin = origin
	e.findQuery = ""
	e.findMatches = nil
	e.findIdx = -1
	e.setFindHighlight("", nil, -1)
	return e.findInput.Focus()
}

// closeFind hides the prompt, keeping the cursor (and selection) on the last
// match, and drops the search highlight.
func (e *editorPane) closeFind() {
	e.findActive = false
	e.findInput.Blur()
	e.setFindHighlight("", nil, -1)
}

// positionBefore reports a < b in row-major order.
func positionBefore(a, b core.Position) bool {
	return a.Row < b.Row || (a.Row == b.Row && a.Col < b.Col)
}

// updateFindQuery re-runs the incremental search after the prompt changed.
func (e *editorPane) updateFindQuery() {
	e.findQuery = e.findInput.Value()
	e.findMatches = e.searchPositions(e.findQuery)
	if len(e.findMatches) == 0 {
		e.findIdx = -1
		e.setFindHighlight("", nil, -1)
		return
	}
	idx := 0
	for i, p := range e.findMatches {
		if !positionBefore(p, e.findOrigin) {
			idx = i
			break
		}
	}
	e.findIdx = idx
	e.selectFindMatch(idx)
	e.setFindHighlight(e.findQuery, e.findMatches, idx)
}

// findStep moves to the next (dir > 0) or previous (dir < 0) match, wrapping
// around, and reports whether it wrapped.
func (e *editorPane) findStep(dir int) bool {
	if len(e.findMatches) == 0 {
		return false
	}
	idx := e.findIdx
	wrapped := false
	if idx < 0 {
		if dir < 0 {
			idx = len(e.findMatches) - 1
		} else {
			idx = 0
		}
	} else if dir > 0 {
		idx++
		if idx >= len(e.findMatches) {
			idx = 0
			wrapped = true
		}
	} else {
		idx--
		if idx < 0 {
			idx = len(e.findMatches) - 1
			wrapped = true
		}
	}
	e.findIdx = idx
	e.selectFindMatch(idx)
	e.setFindHighlight(e.findQuery, e.findMatches, idx)
	return wrapped
}

// selectFindMatch selects the idx-th match.
func (e *editorPane) selectFindMatch(idx int) {
	if idx < 0 || idx >= len(e.findMatches) {
		return
	}
	p := e.findMatches[idx]
	e.setSelection(p, core.Position{Row: p.Row, Col: p.Col + utf8.RuneCountInString(e.findQuery)})
}

// searchPositions finds every case-insensitive occurrence of q, in
// row-major order.
func (e *editorPane) searchPositions(q string) []core.Position {
	if q == "" {
		return nil
	}
	term := []rune(q)
	buf := e.ed.GetEditor().GetBuffer()
	var out []core.Position
	for row := 0; row < buf.LineCount(); row++ {
		line := buf.GetLineRunes(row)
		for col := 0; col+len(term) <= len(line); col++ {
			if strings.EqualFold(string(line[col:col+len(term)]), q) {
				out = append(out, core.Position{Row: row, Col: col})
			}
		}
	}
	return out
}

// setFindHighlight publishes the query and match list to goeditor so its
// search highlight paints every match. An empty query clears it.
func (e *editorPane) setFindHighlight(q string, matches []core.Position, idx int) {
	ed := e.ed.GetEditor()
	st := ed.GetState()
	if q == "" {
		st.SearchQuery = core.SearchQuery{}
		st.SearchResults = nil
		st.SearchResultIndex = -1
	} else {
		st.SearchQuery = core.SearchQuery{Pattern: q, Term: q}
		st.SearchOptions.IgnoreCase = true
		st.SearchOptions.SmartCase = false
		st.SearchOptions.Backwards = false
		st.SearchOptions.Wrap = true
		st.SearchOptions.WholeWord = false
		st.SearchOptions.WordBoundaryStart = false
		st.SearchOptions.WordBoundaryEnd = false
		st.SearchResults = matches
		st.SearchResultIndex = idx
	}
	ed.SetState(st)
	e.refresh()
}

// findLine renders the find prompt with its n/m match count, exactly w cells
// wide.
func (e *editorPane) findLine(w int) string {
	count := "0/0"
	if len(e.findMatches) > 0 && e.findIdx >= 0 {
		count = fmt.Sprintf("%d/%d", e.findIdx+1, len(e.findMatches))
	}
	right := sFaint.Render(count)
	leftW := w - lipgloss.Width(right) - 1
	if leftW < 1 {
		return padTo(ansi.Truncate(right, w, ""), w)
	}
	e.findInput.SetWidth(max(1, leftW-7))
	left := ansi.Truncate(e.findInput.View(), leftW, "")
	return padTo(left, leftW) + " " + right
}

// writeFileAtomic writes data to path through a temp file in the same
// directory, then renames it into place, preserving mode on the new file.
func writeFileAtomic(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".strawboss-edit-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		if name != "" {
			os.Remove(name)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	name = "" // renamed: the deferred cleanup must not delete the file
	return nil
}
