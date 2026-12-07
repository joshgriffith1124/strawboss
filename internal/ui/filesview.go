package ui

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/ionut-t/goeditor"
)

// filesState is the Files tab's state, held in Model as `files filesState`.
type filesState struct {
	root string // project root; "" => demo replay notice
	tree fileTree
	// loaded gates the lazy first load; err is a load error shown in the pane.
	loaded bool
	err    string
	// cache is a pointer because previewCache holds a mutex and Model is
	// copied by value all over the UI: embedding it directly makes go vet
	// flag every Model copy. The shared pointer is safe (the mutex guards it)
	// and the LRU survives those copies.
	cache           *previewCache
	preview         filePreview // currently shown file
	scroll, hscroll int
	focus           int  // 0 tree, 1 preview
	filtering       bool // "/" fuzzy find: a textinput over the tree, results replace rows
	query           textinput.Model
	matches         []*fileNode
	mSel            int

	// Editing in the right pane: editing is true while the editor owns the
	// keyboard and ed is its model (held by pointer: Model is copied by
	// value everywhere). w/h are the terminal size, kept current by
	// updateKeys so entering edit mode can size the editor before the next
	// render. toast is a message Model lifts into showToast after update.
	editing bool
	ed      *editorPane
	w, h    int
	toast   string
}

// filesEditedMsg reports the editor's exit so the Files tab can refresh.
type filesEditedMsg struct{ err error }

// filesPageStep is one PgUp/PgDn stride in the tree or preview.
const filesPageStep = 10

// update handles a key while the Files tab owns the keyboard. It returns
// handled=false for keys the tab does not use so Model can apply global keys
// (q, tab, shift+tab, 1-7, esc when nothing to unwind).
func (f *filesState) update(msg tea.KeyPressMsg) (handled bool, cmd tea.Cmd) {
	if f.root == "" {
		return false, nil // demo replay: let the global keys work
	}

	if f.editing && f.ed != nil {
		return f.editKey(msg)
	}

	if f.filtering {
		switch msg.String() {
		case "ctrl+c":
			return false, nil // global quit, even while typing a filter
		case "esc":
			f.filtering = false
			f.query.Blur()
			f.matches = nil
			return true, nil
		case "enter":
			f.filtering = false
			f.query.Blur()
			if f.mSel >= 0 && f.mSel < len(f.matches) {
				n := f.matches[f.mSel]
				f.tree.reveal(n.path)
				f.previewSelected()
			}
			f.matches = nil
			return true, nil
		case "up":
			if f.mSel > 0 {
				f.mSel--
			}
			return true, nil
		case "down":
			if f.mSel < len(f.matches)-1 {
				f.mSel++
			}
			return true, nil
		}
		f.query, cmd = f.query.Update(msg)
		f.matches = f.tree.filter(f.query.Value())
		if f.mSel >= len(f.matches) {
			f.mSel = len(f.matches) - 1
		}
		if f.mSel < 0 {
			f.mSel = 0
		}
		return true, cmd
	}

	switch f.focus {
	case 0:
		switch msg.String() {
		case "up", "k":
			f.tree.move(-1)
			f.previewSelected()
			return true, nil
		case "down", "j":
			f.tree.move(1)
			f.previewSelected()
			return true, nil
		case "pgup":
			f.tree.move(-filesPageStep)
			f.previewSelected()
			return true, nil
		case "pgdown":
			f.tree.move(filesPageStep)
			f.previewSelected()
			return true, nil
		case "g":
			f.tree.move(-len(f.tree.rows))
			f.previewSelected()
			return true, nil
		case "G":
			f.tree.move(len(f.tree.rows))
			f.previewSelected()
			return true, nil
		case "enter":
			if n := f.tree.selected(); n != nil && n.dir {
				f.tree.expand()
				return true, nil
			}
			f.previewSelected()
			f.focus = 1
			return true, nil
		case "right", "l":
			if n := f.tree.selected(); n != nil && n.dir {
				f.tree.expand()
				return true, nil
			}
			f.previewSelected()
			return true, nil
		case "left", "h":
			f.tree.collapse()
			f.previewSelected()
			return true, nil
		case " ":
			f.tree.toggle()
			f.previewSelected()
			return true, nil
		case "/":
			f.filtering = true
			f.query.SetValue("")
			cmd = f.query.Focus()
			f.matches = f.tree.filter("")
			f.mSel = 0
			return true, cmd
		case "r":
			f.refresh()
			return true, nil
		case "i":
			// Edit the selected file in the pane's editor.
			if n := f.tree.selected(); n != nil && !n.dir {
				f.openEditor()
			} else {
				f.toast = "select a file to edit"
			}
			return true, nil
		case "e", "E":
			return true, f.editorCmd()
		}
	case 1:
		switch msg.String() {
		case "enter", "i":
			f.openEditor()
			return true, nil
		case "esc":
			f.focus = 0
			return true, nil
		case "up", "k":
			if f.scroll > 0 {
				f.scroll--
			}
			return true, nil
		case "down", "j":
			f.scroll++
			return true, nil
		case "pgup":
			f.scroll -= filesPageStep
			if f.scroll < 0 {
				f.scroll = 0
			}
			return true, nil
		case "pgdown":
			f.scroll += filesPageStep
			return true, nil
		case "g":
			f.scroll = 0
			return true, nil
		case "G":
			if n := len(f.preview.lines); n > 0 {
				f.scroll = n - 1
			}
			return true, nil
		case "left", "h":
			f.hscroll -= 8
			if f.hscroll < 0 {
				f.hscroll = 0
			}
			return true, nil
		case "right", "l":
			f.hscroll += 8
			return true, nil
		case "r":
			f.refresh()
			return true, nil
		case "e", "E":
			return true, f.editorCmd()
		}
	}
	return false, nil
}

// ensureLoaded lazily loads the tree and git marks on first entry.
func (f *filesState) ensureLoaded() {
	if f.loaded {
		return
	}
	f.loaded = true
	f.reload()
}

// refresh reloads the tree and marks, keeps the selection (reveals the old
// path), and reloads the shown preview so an edit shows up.
func (f *filesState) refresh() {
	keep := ""
	if n := f.tree.selected(); n != nil {
		keep = n.path
	}
	shown := f.preview.path
	scroll, hscroll := f.scroll, f.hscroll
	f.cache = &previewCache{} // stale highlighters must not survive an edit
	f.reload()
	if keep != "" {
		f.tree.reveal(keep)
	}
	if shown == "" {
		f.previewSelected()
		return
	}
	// The tree selection may be a directory while a file stays previewed, so
	// reload the previewed file explicitly rather than trusting the selection.
	p, err := f.cache.get(f.root, shown)
	if err != nil {
		f.err = err.Error()
		f.preview = filePreview{}
		return
	}
	f.preview = p
	f.scroll, f.hscroll = scroll, hscroll
}

// reload rebuilds the tree from disk, preserving no selection.
func (f *filesState) reload() {
	f.err = ""
	if f.root == "" {
		return
	}
	root, err := loadFileTree(f.root)
	if err != nil {
		f.err = err.Error()
		f.tree = fileTree{}
		return
	}
	marks, _ := gitMarks(f.root)
	applyGitMarks(root, marks)
	f.tree = newFileTree(root)
	f.previewSelected()
}

// previewSelected loads the selected tree file into the preview pane. A
// directory (or an empty tree) leaves the last preview showing.
func (f *filesState) previewSelected() {
	n := f.tree.selected()
	if n == nil {
		f.preview = filePreview{}
		return
	}
	if n.dir {
		return
	}
	if f.cache == nil {
		f.cache = &previewCache{}
	}
	p, err := f.cache.get(f.root, n.path)
	if err != nil {
		f.err = err.Error()
		f.preview = filePreview{}
		return
	}
	if p.path != f.preview.path {
		f.scroll, f.hscroll = 0, 0
	}
	f.preview = p
	f.err = ""
}

// editKey handles a key while the in-pane editor owns the keyboard. ctrl+s,
// ctrl+q and ctrl+c are the tab's own keys (save, close, quit), and ctrl+z /
// ctrl+y undo and redo because the non-modal editor has no vim `u`; everything
// else — including tab, digits and q — is text and goes to the editor.
func (f *filesState) editKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	switch msg.String() {
	case "ctrl+s":
		f.saveEditor()
		return true, nil
	case "ctrl+q":
		if f.ed.dirty() && !f.ed.discardArmed {
			f.ed.discardArmed = true
			f.toast = "unsaved changes — ctrl+q again to discard, ctrl+s to save"
			return true, nil
		}
		f.closeEditor()
		return true, nil
	case "ctrl+c":
		if f.ed.dirty() {
			// Never quit with unsaved edits silently: ask like ctrl+q's first
			// press, but require ctrl+q to actually discard.
			f.toast = "unsaved changes — ctrl+q again to discard, ctrl+s to save"
			return true, nil
		}
		return false, nil // clean: the global ctrl+c quits as usual
	case "ctrl+z":
		f.undoEditor(false)
		return true, nil
	case "ctrl+y":
		f.undoEditor(true)
		return true, nil
	}
	// Any other key ends the discard confirmation: the operator is back to
	// editing, so a later ctrl+q must ask again.
	f.ed.discardArmed = false
	return true, f.ed.update(msg)
}

// undoEditor applies the core's undo (or redo) history, then rebuilds the
// model's render caches from the changed buffer: goeditor exposes no Model
// wrapper for this, but SetSize re-runs handleContentChange and the visible
// slice.
func (f *filesState) undoEditor(redo bool) {
	core := f.ed.ed.GetEditor()
	var err error
	if redo {
		_, err = core.Redo()
	} else {
		_, err = core.Undo()
	}
	f.ed.ed.SetSize(f.ed.w, f.ed.h)
	if err != nil {
		f.toast = err.Error()
	}
	f.ed.discardArmed = false
}

// saveEditor saves the buffer and reports the outcome as a toast. A conflict
// leaves the file untouched and arms the next ctrl+s to overwrite it.
func (f *filesState) saveEditor() {
	if err := f.ed.save(); err != nil {
		if errors.Is(err, errFileChanged) {
			f.toast = "changed on disk — ctrl+s again to overwrite"
		} else {
			f.toast = "save " + f.ed.rel + ": " + err.Error()
		}
		return
	}
	f.toast = "saved " + f.ed.rel
	f.refresh() // drop the stale preview cache and reload git marks
}

// closeEditor leaves edit mode, discarding nothing (save is explicit) and
// refreshing the preview so the pane shows the file again.
func (f *filesState) closeEditor() {
	f.editing = false
	f.ed = nil
	f.refresh()
}

// editorMsg routes a non-key message to the editor. goeditor's own save and
// quit requests (vim :w/:q; not emitted in non-modal mode, but handled so the
// key map stays one path) go through the same save/close logic.
func (f *filesState) editorMsg(msg tea.Msg) tea.Cmd {
	switch msg.(type) {
	case goeditor.SaveMsg:
		// The editor's write func already wrote; mirror the save baseline.
		f.saveEditor()
		return nil
	case goeditor.QuitMsg:
		if f.ed.dirty() && !f.ed.discardArmed {
			f.ed.discardArmed = true
			f.toast = "unsaved changes — ctrl+q again to discard, ctrl+s to save"
			return nil
		}
		f.closeEditor()
		return nil
	}
	return f.ed.update(msg)
}

// openEditor enters edit mode on the previewed file (or, from tree focus, the
// selected file). Binary and oversize files toast an error and stay in the
// preview.
func (f *filesState) openEditor() {
	rel := f.preview.path
	if f.focus == 0 {
		if n := f.tree.selected(); n != nil && !n.dir {
			rel = n.path
		}
	}
	if rel == "" {
		f.toast = "select a file to edit"
		return
	}
	w, h := f.editorSize()
	ed, err := newEditorPane(f.root, rel, w, h)
	if err != nil {
		f.focus = 1
		f.toast = err.Error()
		return
	}
	f.focus = 1
	f.editing = true
	f.ed = ed
	f.err = ""
}

// editorSize is the inner size of the preview pane: terminal width minus the
// tree pane, and the content height minus the pane's header and borders.
func (f *filesState) editorSize() (int, int) {
	w, h := f.w, f.h
	if w <= 0 {
		w = 100
	}
	if h <= 0 {
		h = 30
	}
	_, pw := filesPaneWidths(w)
	innerW := pw - 2
	if innerW < 1 {
		innerW = 1
	}
	innerH := h - 5 // top tabs row, footer, pane header row, two borders
	if innerH < 1 {
		innerH = 1
	}
	return innerW, innerH
}

// editorCmd launches $EDITOR (or $VISUAL, else vi) on the selected file through
// tea.ExecProcess; the callback refreshes the tab when the editor exits.
func (f *filesState) editorCmd() tea.Cmd {
	rel := ""
	if n := f.tree.selected(); n != nil && !n.dir {
		rel = n.path
	} else if f.preview.path != "" {
		rel = f.preview.path
	}
	if rel == "" {
		return nil
	}
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = os.Getenv("VISUAL")
	}
	if editor == "" {
		editor = "vi"
	}
	fields := strings.Fields(editor)
	args := append(append([]string{}, fields[1:]...), filepath.Join(f.root, rel))
	c := exec.Command(fields[0], args...)
	c.Dir = f.root
	return tea.ExecProcess(c, func(err error) tea.Msg { return filesEditedMsg{err: err} })
}

// filesPaneWidths splits w into the tree pane and preview pane widths.
func filesPaneWidths(w int) (tw, pw int) {
	tw = w * 30 / 100
	if tw < 24 {
		tw = 24
	}
	if tw > 48 {
		tw = 48
	}
	if tw > w-16 {
		tw = w - 16
	}
	if tw < 8 {
		tw = 8
	}
	return tw, w - tw
}

// viewFiles renders the Files tab: the tree pane on the left and the preview
// pane on the right, each filling the full content height.
func (m Model) viewFiles(w, h int) string {
	f := &m.files
	f.ensureLoaded()
	if f.root == "" {
		return pane(sDim.Render("FILES"), "",
			[]string{" " + sFaint.Render("demo replay — no project directory")}, w, h, cBord)
	}

	tw, pw := filesPaneWidths(w)

	treeBorder, previewBorder := cBord, cBord
	if f.focus == 0 {
		treeBorder = cFocus
	} else {
		previewBorder = cFocus
	}
	if f.editing {
		previewBorder = cFocus // the editor always owns the border
	}

	base := filepath.Base(filepath.Clean(f.root))
	treeHead := sDim.Render("FILES · " + base)
	treeRight := sFaint.Render(filesChangedLabel(f.tree.root))

	var treeLines []string
	innerH := h - 3
	if f.filtering {
		treeLines = append(treeLines, padTo(" "+f.query.View(), tw-2))
		innerH--
	}
	if f.err != "" {
		treeLines = append(treeLines, " "+sErr.Render(truncPlain(f.err, tw-4)))
		innerH--
	} else if f.tree.root != nil && len(f.tree.rows) == 0 && !f.filtering {
		treeLines = append(treeLines, " "+sFaint.Render("empty project — no files to show"))
		innerH--
	}
	if f.filtering {
		tmp := f.tree
		tmp.rows, tmp.sel = f.matches, f.mSel
		if len(f.matches) == 0 {
			treeLines = append(treeLines, " "+sFaint.Render("no matches"))
			innerH--
		}
		treeLines = append(treeLines, tmp.render(tw-2, innerH, f.focus == 0)...)
	} else {
		treeLines = append(treeLines, f.tree.render(tw-2, innerH, f.focus == 0)...)
	}

	previewHead := ""
	previewRight := ""
	previewLines := previewNotice("select a file to preview", pw-2, h-3)
	switch {
	case f.editing && f.ed != nil:
		dot := sFaint.Render("●")
		if f.ed.dirty() {
			dot = sAmber.Render("●")
		}
		previewHead = sText.Render(truncPlain(f.ed.rel, pw-14)) + " " + dot + sDim.Render(" editing")
		previewLines = strings.Split(f.ed.view(pw-2, h-3), "\n")
	case f.preview.path != "":
		previewHead = sText.Render(truncPlain(f.preview.path, pw-6))
		previewRight = sFaint.Render(f.preview.info)
		previewLines = renderPreview(f.preview, f.scroll, f.hscroll, pw-2, h-3)
	}

	left := pane(treeHead, treeRight, treeLines, tw, h, treeBorder)
	right := pane(previewHead, previewRight, previewLines, pw, h, previewBorder)
	return lipgloss.JoinHorizontal(lipgloss.Top, left, right)
}

// filesChangedLabel summarizes the git markers in the tree.
func filesChangedLabel(root *fileNode) string {
	count := 0
	var walk func(node *fileNode)
	walk = func(node *fileNode) {
		for _, c := range node.children {
			if c.dir {
				walk(c)
			} else if c.git != "" {
				count++
			}
		}
	}
	if root != nil {
		walk(root)
	}
	return fmt.Sprintf("%d changed", count)
}
