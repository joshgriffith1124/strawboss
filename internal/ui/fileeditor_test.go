package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/ionut-t/goeditor/core"
)

// filesEditOpenModel opens the Files tab, selects main.go (the second row: the
// `sub` directory sorts first), focuses the preview and enters edit mode with
// `i`, as an operator would.
func filesEditOpenModel(t *testing.T, root string) Model {
	t.Helper()
	m := filesTestModel(t, root)
	m = apply(t, m, press("j"), press("enter"), press("i"))
	if !m.files.editing || m.files.ed == nil {
		t.Fatalf("editor not opened: editing=%v ed=%v toast=%q", m.files.editing, m.files.ed, m.toast)
	}
	if m.files.ed.rel != "main.go" {
		t.Fatalf("editing %q, want main.go", m.files.ed.rel)
	}
	return m
}

func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func TestFileEditor(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root string)
		run   func(t *testing.T, root string)
	}{
		{
			name: "i in the preview opens the editor",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				if m.files.focus != 1 {
					t.Errorf("focus = %d, want preview", m.files.focus)
				}
				out := m.render()
				if !strings.Contains(out, "main.go") || !strings.Contains(out, "editing") {
					t.Errorf("editor header missing:\n%s", out)
				}
				if !strings.Contains(out, "ctrl+s") || !strings.Contains(out, "ctrl+q") {
					t.Errorf("editing footer hints missing:\n%s", out)
				}
			},
		},
		{
			name: "i in the tree edits the selected file",
			run: func(t *testing.T, root string) {
				m := filesTestModel(t, root)
				m = apply(t, m, press("j"), press("i"))
				if !m.files.editing || m.files.ed == nil || m.files.ed.rel != "main.go" {
					t.Fatalf("tree i did not open main.go: editing=%v toast=%q", m.files.editing, m.toast)
				}
				if m.files.focus != 1 {
					t.Errorf("focus = %d, want preview", m.files.focus)
				}
			},
		},
		{
			name: "typed text changes content and marks dirty",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("Y"))
				got := m.files.ed.ed.GetCurrentContent()
				if !strings.HasPrefix(got, "XYpackage main") {
					t.Fatalf("content = %q, want typed text at the cursor", got)
				}
				if !m.files.ed.dirty() {
					t.Error("editor not dirty after typing")
				}
				if !strings.Contains(truncPlain(m.render(), 1<<20), "XYpackage") {
					t.Errorf("typed text not rendered:\n%s", m.render())
				}
			},
		},
		{
			name: "ctrl+s writes the file and clears dirty",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("ctrl+s"))
				if got := readFile(t, root, "main.go"); !strings.HasPrefix(got, "Xpackage main") {
					t.Fatalf("file = %q, want the edit written", got)
				}
				if m.files.ed.dirty() {
					t.Error("editor still dirty after ctrl+s")
				}
				if !strings.Contains(m.toast, "saved main.go") {
					t.Errorf("toast = %q", m.toast)
				}
			},
		},
		{
			name: "save preserves the file mode and trailing newline",
			setup: func(t *testing.T, root string) {
				if err := os.Chmod(filepath.Join(root, "main.go"), 0o640); err != nil {
					t.Fatalf("chmod: %v", err)
				}
			},
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("ctrl+s"))
				st, err := os.Stat(filepath.Join(root, "main.go"))
				if err != nil {
					t.Fatalf("stat: %v", err)
				}
				if got := st.Mode().Perm(); got != 0o640 {
					t.Errorf("mode = %o, want 640", got)
				}
				if got := readFile(t, root, "main.go"); !strings.HasSuffix(got, "\n") {
					t.Errorf("trailing newline dropped: %q", got)
				}
			},
		},
		{
			name: "external modification arms a conflict, second ctrl+s overwrites",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"))
				external := "package main // external-write\n"
				if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(external), 0o644); err != nil {
					t.Fatalf("external write: %v", err)
				}
				m = apply(t, m, press("ctrl+s"))
				if got := readFile(t, root, "main.go"); got != external {
					t.Fatalf("conflicting save wrote the file: %q", got)
				}
				if !strings.Contains(m.toast, "changed on disk") {
					t.Errorf("toast = %q, want a conflict notice", m.toast)
				}
				if !m.files.editing || !m.files.ed.conflictArmed {
					t.Errorf("editing=%v conflictArmed=%v, want the editor still open and armed", m.files.editing, m.files.ed.conflictArmed)
				}
				if got := m.files.ed.ed.GetCurrentContent(); !strings.HasPrefix(got, "Xpackage") {
					t.Errorf("editor content changed by the refused save: %q", got)
				}

				m = apply(t, m, press("ctrl+s"))
				if got := readFile(t, root, "main.go"); !strings.HasPrefix(got, "Xpackage main") {
					t.Fatalf("second ctrl+s did not overwrite: %q", got)
				}
				if !strings.Contains(m.toast, "saved main.go") {
					t.Errorf("toast = %q after overwrite", m.toast)
				}
				if m.files.ed.conflictArmed || m.files.ed.dirty() {
					t.Errorf("after overwrite: conflictArmed=%v dirty=%v", m.files.ed.conflictArmed, m.files.ed.dirty())
				}
			},
		},
		{
			name: "ctrl+q on dirty asks, second ctrl+q discards",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("ctrl+q"))
				if !m.files.editing {
					t.Fatal("first ctrl+q closed the editor with unsaved edits")
				}
				if !strings.Contains(m.toast, "unsaved changes") {
					t.Errorf("toast = %q, want the unsaved-changes warning", m.toast)
				}
				if got := readFile(t, root, "main.go"); strings.Contains(got, "Xpackage") {
					t.Fatalf("file written by ctrl+q: %q", got)
				}
				m = apply(t, m, press("ctrl+q"))
				if m.files.editing || m.files.ed != nil {
					t.Fatal("second ctrl+q did not close the editor")
				}
				if got := readFile(t, root, "main.go"); !strings.HasPrefix(got, "package main") {
					t.Errorf("discard wrote the file: %q", got)
				}
			},
		},
		{
			name: "typing disarms the discard confirmation",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("ctrl+q"), press("Y"), press("ctrl+q"))
				if !m.files.editing {
					t.Fatal("ctrl+q discarded after intervening typing, want a fresh warning")
				}
				if !strings.Contains(m.toast, "unsaved changes") {
					t.Errorf("toast = %q, want the warning again", m.toast)
				}
			},
		},
		{
			name: "ctrl+z undoes and ctrl+y redoes",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("ctrl+z"))
				if got := m.files.ed.ed.GetCurrentContent(); !strings.HasPrefix(got, "package main") {
					t.Fatalf("after undo content = %q, want the original", got)
				}
				if m.files.ed.dirty() {
					t.Error("editor dirty after undoing the only edit")
				}
				if strings.Contains(truncPlain(m.render(), 1<<20), "Xpackage") {
					t.Error("undo not reflected in the rendered editor")
				}
				m = apply(t, m, press("ctrl+y"))
				if got := m.files.ed.ed.GetCurrentContent(); !strings.HasPrefix(got, "Xpackage main") {
					t.Fatalf("after redo content = %q", got)
				}
				if !m.files.ed.dirty() {
					t.Error("editor not dirty after redo")
				}
			},
		},
		{
			name: "tab while editing goes to the editor, not the tabs",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("tab"))
				if m.tab != tabFiles {
					t.Fatalf("tab = %d, want files (tab must be text while editing)", m.tab)
				}
				if !m.files.editing {
					t.Fatal("tab closed the editor")
				}
				if !strings.Contains(m.files.ed.ed.GetCurrentContent(), "\t") {
					t.Errorf("tab was not inserted: %q", m.files.ed.ed.GetCurrentContent())
				}
			},
		},
		{
			name: "digits and q are text while editing",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("7"), press("q"))
				if m.tab != tabFiles || m.quitting {
					t.Fatalf("tab=%d quitting=%v, want files and no quit", m.tab, m.quitting)
				}
				if got := m.files.ed.ed.GetCurrentContent(); !strings.HasPrefix(got, "7qpackage") {
					t.Errorf("content = %q, want 7q typed", got)
				}
			},
		},
		{
			name: "shift-select then typing replaces the selection",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("shift+right"))
				if !m.files.ed.selActive {
					t.Fatal("shift+right did not start a selection")
				}
				if got := m.files.ed.ed.GetEditor().GetSelectionStatus(core.Position{Row: 0, Col: 0}); got == core.SelectionNone {
					t.Error("selection not visible to goeditor at the anchor")
				}
				m = apply(t, m, press("X"))
				want := "Xackage main // files-marker"
				if got := m.files.ed.ed.GetCurrentContent(); got != want {
					t.Fatalf("content = %q, want %q", got, want)
				}
				if m.files.ed.selActive {
					t.Error("selection survived typing")
				}
				if !m.files.ed.dirty() {
					t.Error("editor not dirty after replacing the selection")
				}
			},
		},
		{
			name: "ctrl+a + ctrl+x empties the buffer and keeps the register",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				before := m.files.ed.ed.GetCurrentContent()
				m = apply(t, m, press("ctrl+a"), press("ctrl+x"))
				if got := m.files.ed.ed.GetCurrentContent(); got != "" {
					t.Fatalf("content = %q, want empty", got)
				}
				if got := m.files.ed.register; got != before {
					t.Fatalf("register = %q, want %q", got, before)
				}
				if m.files.ed.selActive {
					t.Error("selection survived the cut")
				}
				if !m.files.ed.dirty() {
					t.Error("editor not dirty after cutting everything")
				}
			},
		},
		{
			name: "ctrl+c with no selection copies the line and uses SetClipboard",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				want := "package main // files-marker\n"
				next, cmd := m.Update(press("ctrl+c"))
				m = next.(Model)
				if cmd == nil {
					t.Fatal("ctrl+c produced no clipboard command")
				}
				if got := m.files.ed.register; got != want {
					t.Fatalf("register = %q, want %q", got, want)
				}
				if m.quitting {
					t.Error("ctrl+c quit while editing")
				}
			},
		},
		{
			name: "ctrl+v runs OnPasteText and inserts its text",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m.OnPasteText = func() (string, error) { return "HELLO", nil }
				before := m.files.ed.ed.GetCurrentContent()
				next, cmd := m.Update(press("ctrl+v"))
				m = next.(Model)
				if cmd == nil {
					t.Fatal("ctrl+v produced no paste command")
				}
				if got := m.files.ed.ed.GetCurrentContent(); got != before {
					t.Fatal("paste hook ran inside the Update loop")
				}
				m = apply(t, m, cmd())
				want := "HELLOpackage main // files-marker"
				if got := m.files.ed.ed.GetCurrentContent(); got != want {
					t.Fatalf("content = %q, want %q", got, want)
				}
			},
		},
		{
			name: "ctrl+v with a nil hook pastes the register",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("ctrl+c"), press("ctrl+v"))
				want := "package main // files-marker\npackage main // files-marker"
				if got := m.files.ed.ed.GetCurrentContent(); got != want {
					t.Fatalf("content = %q, want %q", got, want)
				}
			},
		},
		{
			name: "PasteMsg replaces the selection",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("shift+right"), tea.PasteMsg{Content: "ZZ"})
				want := "ZZackage main // files-marker"
				if got := m.files.ed.ed.GetCurrentContent(); got != want {
					t.Fatalf("content = %q, want %q", got, want)
				}
			},
		},
		{
			name: "ctrl+f finds, enter cycles and wraps, esc closes",
			setup: func(t *testing.T, root string) {
				if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("one two one two one\n"), 0o644); err != nil {
					t.Fatalf("write: %v", err)
				}
			},
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("ctrl+f"))
				if !m.files.ed.findActive {
					t.Fatal("ctrl+f did not open the find prompt")
				}
				lines := strings.Split(m.render(), "\n")
				if len(lines) != 30 {
					t.Fatalf("lines = %d with the find prompt open, want 30", len(lines))
				}
				for i, ln := range lines {
					if w := lipgloss.Width(ln); w != 100 {
						t.Errorf("line %d width = %d with find open, want 100: %q", i, w, ln)
					}
				}
				m = apply(t, m, press("o"), press("n"), press("e"))
				if len(m.files.ed.findMatches) != 3 {
					t.Fatalf("matches = %d, want 3", len(m.files.ed.findMatches))
				}
				if m.files.ed.findIdx != 0 {
					t.Fatalf("findIdx = %d, want 0 (first match at/after the cursor)", m.files.ed.findIdx)
				}
				if got := len(m.files.ed.ed.GetEditor().SearchResults()); got != 3 {
					t.Errorf("search highlights = %d, want all 3 matches", got)
				}
				if !strings.Contains(truncPlain(m.render(), 1<<20), "1/3") {
					t.Errorf("match count missing from the find line:\n%s", m.render())
				}
				if !strings.Contains(truncPlain(m.render(), 1<<20), "find: one") {
					t.Errorf("find prompt text missing:\n%s", m.render())
				}
				m = apply(t, m, press("enter"))
				if m.files.ed.findIdx != 1 {
					t.Fatalf("after enter findIdx = %d, want 1", m.files.ed.findIdx)
				}
				m = apply(t, m, press("enter"))
				if m.files.ed.findIdx != 2 {
					t.Fatalf("after second enter findIdx = %d, want 2", m.files.ed.findIdx)
				}
				m = apply(t, m, press("enter"))
				if m.files.ed.findIdx != 0 {
					t.Fatalf("wrapping enter left findIdx = %d, want 0", m.files.ed.findIdx)
				}
				if !strings.Contains(m.toast, "wrapped") {
					t.Errorf("toast = %q, want wrapped", m.toast)
				}
				m = apply(t, m, press("shift+enter"))
				if m.files.ed.findIdx != 2 {
					t.Fatalf("shift+enter left findIdx = %d, want 2 (wrapped back)", m.files.ed.findIdx)
				}
				m = apply(t, m, press("esc"))
				if m.files.ed.findActive {
					t.Fatal("esc did not close the find prompt")
				}
				pos := m.files.ed.cursorPos()
				if pos.Row != 0 || pos.Col != 18 {
					t.Errorf("cursor after esc = %+v, want the last match's end (0,18)", pos)
				}
			},
		},
		{
			name: "ctrl+c while editing copies and does not quit",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("ctrl+c"))
				if m.quitting {
					t.Fatal("ctrl+c quit while editing")
				}
				if !m.files.editing {
					t.Fatal("ctrl+c closed the editor")
				}
				if m.files.ed.register == "" {
					t.Error("ctrl+c copied nothing")
				}
				// Quitting is ctrl+q (twice when dirty) and then the usual keys.
				m = apply(t, m, press("ctrl+q"))
				if !m.files.editing {
					t.Fatal("first ctrl+q closed the editor with unsaved edits")
				}
				m = apply(t, m, press("ctrl+q"))
				if m.files.editing || m.files.ed != nil {
					t.Fatal("second ctrl+q did not close the editor")
				}
				m = apply(t, m, press("ctrl+c"))
				if !m.quitting {
					t.Error("ctrl+c did not quit after leaving the editor")
				}
			},
		},
		{
			name: "closing the editor returns focus to the tree on the file",
			run: func(t *testing.T, root string) {
				for _, key := range []string{"ctrl+q", "esc"} {
					m := filesEditOpenModel(t, root)
					rel := m.files.ed.rel
					m = apply(t, m, press(key))
					if m.files.editing || m.files.ed != nil {
						t.Fatalf("%s did not close a clean editor", key)
					}
					if m.files.focus != 0 {
						t.Errorf("%s: focus = %d, want the tree", key, m.files.focus)
					}
					if n := m.files.tree.selected(); n == nil || n.path != rel {
						t.Errorf("%s: tree selection = %v, want %s", key, n, rel)
					}
					// enter in the tree must not reopen the editor.
					m = apply(t, m, press("enter"))
					if m.files.editing {
						t.Errorf("%s: enter after closing reopened the editor", key)
					}
				}
			},
		},
		{
			name: "esc on a dirty editor asks, second esc discards",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				m = apply(t, m, press("X"), press("esc"))
				if !m.files.editing {
					t.Fatal("first esc closed the editor with unsaved edits")
				}
				if !strings.Contains(m.toast, "unsaved changes") {
					t.Errorf("toast = %q, want the unsaved warning", m.toast)
				}
				m = apply(t, m, press("esc"))
				if m.files.editing {
					t.Fatal("second esc did not discard and close")
				}
			},
		},
		{
			name: "enter in the preview opens the editor",
			run: func(t *testing.T, root string) {
				m := filesTestModel(t, root)
				m = apply(t, m, press("j"), press("enter"), press("enter"))
				if !m.files.editing || m.files.ed == nil || m.files.ed.rel != "main.go" {
					t.Fatalf("enter did not open main.go: editing=%v toast=%q", m.files.editing, m.toast)
				}
			},
		},
		{
			name: "oversize file refuses to open and stays in preview",
			setup: func(t *testing.T, root string) {
				filesTestWrite(t, root, map[string]string{"big.txt": strings.Repeat("a", previewMaxBytes+1)})
			},
			run: func(t *testing.T, root string) {
				m := filesTestModel(t, root)
				m = apply(t, m, press("j"), press("i")) // sub, big.txt
				if m.files.editing || m.files.ed != nil {
					t.Fatal("oversize file opened in the editor")
				}
				if !strings.Contains(m.toast, "too large") {
					t.Errorf("toast = %q, want an oversize refusal", m.toast)
				}
			},
		},
		{
			name: "binary file refuses to open and stays in preview",
			setup: func(t *testing.T, root string) {
				filesTestWrite(t, root, map[string]string{"bin.dat": "ab\x00cd"})
			},
			run: func(t *testing.T, root string) {
				m := filesTestModel(t, root)
				m = apply(t, m, press("j"), press("i")) // sub, bin.dat
				if m.files.editing || m.files.ed != nil {
					t.Fatal("binary file opened in the editor")
				}
				if m.files.focus != 1 {
					t.Errorf("focus = %d, want preview", m.files.focus)
				}
				if !strings.Contains(m.toast, "binary file") {
					t.Errorf("toast = %q, want a binary refusal", m.toast)
				}
			},
		},
		{
			name: "i on a directory only toasts",
			run: func(t *testing.T, root string) {
				m := filesTestModel(t, root)
				m = apply(t, m, press("i")) // the initial selection is the sub dir
				if m.files.editing || m.files.ed != nil {
					t.Fatal("directory opened in the editor")
				}
				if !strings.Contains(m.toast, "select a file") {
					t.Errorf("toast = %q", m.toast)
				}
			},
		},
		{
			name: "render is exactly 100x30 cells while editing",
			run: func(t *testing.T, root string) {
				m := filesEditOpenModel(t, root)
				lines := strings.Split(m.render(), "\n")
				if len(lines) != 30 {
					t.Fatalf("lines = %d, want 30", len(lines))
				}
				for i, ln := range lines {
					if w := lipgloss.Width(ln); w != 100 {
						t.Errorf("line %d width = %d, want 100: %q", i, w, ln)
					}
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := filesTestRoot(t)
			if tt.setup != nil {
				tt.setup(t, root)
			}
			tt.run(t, root)
		})
	}
}
