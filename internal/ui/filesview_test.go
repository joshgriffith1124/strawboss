package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// filesTestWrite writes a map of slash-separated relative paths under root.
func filesTestWrite(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
}

// filesTestRoot makes a small project: a subdirectory plus two files.
func filesTestRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	filesTestWrite(t, root, map[string]string{
		"main.go":       "package main // files-marker\n",
		"README.md":     "# readme files-marker\n",
		"sub/inner.txt": "inner files-marker content\n",
	})
	return root
}

// filesTestModel opens the Files tab over root from a pane focus (the
// Agents screen's typing focus would swallow the digit).
func filesTestModel(t *testing.T, root string) Model {
	t.Helper()
	m := New(make(chan tea.Msg))
	m.FilesRoot = root
	return apply(t, m,
		tea.WindowSizeMsg{Width: 100, Height: 30},
		press("shift+tab"),
		press("7"),
	)
}

func TestFilesTab(t *testing.T) {
	tests := []struct {
		name  string
		check func(t *testing.T, m Model, root string)
	}{
		{
			name: "key 7 opens the tab and lists files",
			check: func(t *testing.T, m Model, root string) {
				if m.tab != tabFiles {
					t.Fatalf("tab = %d, want files", m.tab)
				}
				if !m.files.loaded {
					t.Fatal("tree not loaded on tab entry")
				}
				out := m.render()
				for _, want := range []string{"FILES · " + filepath.Base(root), "main.go", "README.md", "sub"} {
					if !strings.Contains(out, want) {
						t.Errorf("view missing %q:\n%s", want, out)
					}
				}
			},
		},
		{
			name: "enter expands a dir and j previews a file",
			check: func(t *testing.T, m Model, _ string) {
				m = apply(t, m, press("enter"))
				if n := m.files.tree.selected(); n == nil || n.path != "sub" || !n.expanded {
					t.Fatalf("after enter: selected = %+v", n)
				}
				m = apply(t, m, press("j"))
				if n := m.files.tree.selected(); n == nil || n.path != "sub/inner.txt" {
					t.Fatalf("after j: selected = %+v", n)
				}
				if !strings.Contains(m.render(), "inner files-marker content") {
					t.Errorf("preview missing the file content:\n%s", m.render())
				}
			},
		},
		{
			name: "esc from preview focus returns to the tree",
			check: func(t *testing.T, m Model, _ string) {
				m = apply(t, m, press("enter"), press("j"), press("enter"))
				if m.files.focus != 1 {
					t.Fatalf("focus = %d, want preview", m.files.focus)
				}
				m = apply(t, m, press("esc"))
				if m.files.focus != 0 {
					t.Fatalf("focus = %d, want tree", m.files.focus)
				}
				if m.tab != tabFiles {
					t.Errorf("esc left the Files tab: tab = %d", m.tab)
				}
			},
		},
		{
			name: "/ finds a file and enter reveals it",
			check: func(t *testing.T, m Model, _ string) {
				m = apply(t, m, press("/"))
				if !m.files.filtering {
					t.Fatal("find mode not entered")
				}
				for _, r := range "inner" {
					m = apply(t, m, press(string(r)))
				}
				if m.files.query.Value() != "inner" {
					t.Fatalf("query = %q", m.files.query.Value())
				}
				if len(m.files.matches) != 1 || m.files.matches[0].path != "sub/inner.txt" {
					t.Fatalf("matches = %+v", m.files.matches)
				}
				m = apply(t, m, press("enter"))
				if m.files.filtering {
					t.Error("find mode still active after enter")
				}
				if n := m.files.tree.selected(); n == nil || n.path != "sub/inner.txt" {
					t.Fatalf("selected = %+v", n)
				}
				if !strings.Contains(m.render(), "inner files-marker content") {
					t.Errorf("revealed file not previewed:\n%s", m.render())
				}
			},
		},
		{
			name: "filesEditedMsg reloads the edited preview",
			check: func(t *testing.T, m Model, root string) {
				m = apply(t, m, press("enter"), press("j"), press("enter"))
				if m.files.focus != 1 || m.files.preview.path != "sub/inner.txt" {
					t.Fatalf("focus=%d preview=%q, want sub/inner.txt focused", m.files.focus, m.files.preview.path)
				}
				filesTestWrite(t, root, map[string]string{"sub/inner.txt": "edited files-marker content\n"})
				m = apply(t, m, filesEditedMsg{})
				if !strings.Contains(m.render(), "edited files-marker content") {
					t.Errorf("preview not refreshed after the editor returned:\n%s", m.render())
				}
				m = apply(t, m, filesEditedMsg{err: errors.New("no editor")})
				if !strings.Contains(m.toast, "editor: no editor") {
					t.Errorf("toast = %q, want the editor error", m.toast)
				}
			},
		},
		{
			name: "esc cancels find mode",
			check: func(t *testing.T, m Model, _ string) {
				m = apply(t, m, press("/"), press("i"), press("esc"))
				if m.files.filtering {
					t.Error("find mode still active after esc")
				}
				if len(m.files.matches) != 0 {
					t.Errorf("matches = %+v after cancel", m.files.matches)
				}
			},
		},
		{
			name: "q quits from the tree",
			check: func(t *testing.T, m Model, _ string) {
				m = apply(t, m, press("q"))
				if !m.quitting {
					t.Error("q did not quit from the Files tree")
				}
			},
		},
		{
			name: "tab wraps to the next tab (Agents)",
			check: func(t *testing.T, m Model, _ string) {
				m = apply(t, m, press("tab"))
				if m.tab != tabChat {
					t.Fatalf("tab = %d, want chat after wrap-around", m.tab)
				}
			},
		},
		{
			name: "render at 100x30 has exactly 30 lines",
			check: func(t *testing.T, m Model, _ string) {
				if got := len(strings.Split(m.render(), "\n")); got != 30 {
					t.Errorf("lines = %d, want 30", got)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := filesTestRoot(t)
			m := filesTestModel(t, root)
			tt.check(t, m, root)
		})
	}
}

// TestFilesDemoReplayNotice: with no project root the Files tab shows a faint
// demo notice instead of a tree, never a crash.
func TestFilesDemoReplayNotice(t *testing.T) {
	m := New(make(chan tea.Msg))
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 100, Height: 30},
		press("shift+tab"),
		press("7"),
	)
	if m.tab != tabFiles {
		t.Fatalf("tab = %d, want files", m.tab)
	}
	if !strings.Contains(m.render(), "demo replay — no project directory") {
		t.Errorf("demo notice missing:\n%s", m.render())
	}
}

// TestFilesLoadError: a root that cannot be listed renders the error in the
// tree pane rather than crashing.
func TestFilesLoadError(t *testing.T) {
	m := New(make(chan tea.Msg))
	m.FilesRoot = filepath.Join(t.TempDir(), "missing")
	m = apply(t, m,
		tea.WindowSizeMsg{Width: 100, Height: 30},
		press("shift+tab"),
		press("7"),
	)
	if m.files.err == "" {
		t.Fatal("load error not recorded")
	}
	if !strings.Contains(m.render(), "loadFileTree") {
		t.Errorf("load error missing from the pane:\n%s", m.render())
	}
}
