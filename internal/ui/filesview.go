package ui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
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
		case "e", "E":
			return true, f.editorCmd()
		}
	case 1:
		switch msg.String() {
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

// viewFiles renders the Files tab: the tree pane on the left and the preview
// pane on the right, each filling the full content height.
func (m Model) viewFiles(w, h int) string {
	f := &m.files
	f.ensureLoaded()
	if f.root == "" {
		return pane(sDim.Render("FILES"), "",
			[]string{" " + sFaint.Render("demo replay — no project directory")}, w, h, cBord)
	}

	tw := w * 30 / 100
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
	pw := w - tw

	treeBorder, previewBorder := cBord, cBord
	if f.focus == 0 {
		treeBorder = cFocus
	} else {
		previewBorder = cFocus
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
	if f.preview.path != "" {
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
