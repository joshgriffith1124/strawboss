package ui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

// ftTestRequireGit skips git-dependent tests when git is not installed.
func ftTestRequireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

// ftTestGit runs a git command in dir with a sanitized config and fails the
// test with the combined output on error.
func ftTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// ftTestRepo makes a temporary git repository with a local identity.
func ftTestRepo(t *testing.T) string {
	t.Helper()
	ftTestRequireGit(t)
	dir := t.TempDir()
	ftTestGit(t, dir, "init", "-q")
	ftTestGit(t, dir, "config", "user.email", "test@example.com")
	ftTestGit(t, dir, "config", "user.name", "Test")
	return dir
}

// ftTestWriteFiles writes a map of slash-separated relative paths to contents.
func ftTestWriteFiles(t *testing.T, root string, files map[string]string) {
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

// ftTestChildNames returns a node's child names in display order.
func ftTestChildNames(n *fileNode) []string {
	if n == nil {
		return nil
	}
	names := make([]string, 0, len(n.children))
	for _, c := range n.children {
		names = append(names, c.name)
	}
	return names
}

// ftTestRowPaths returns the visible row paths in display order.
func ftTestRowPaths(tr *fileTree) []string {
	paths := make([]string, 0, len(tr.rows))
	for _, r := range tr.rows {
		paths = append(paths, r.path)
	}
	return paths
}

// ftTestFilterPaths returns filter results as paths.
func ftTestFilterPaths(nodes []*fileNode) []string {
	paths := make([]string, 0, len(nodes))
	for _, n := range nodes {
		paths = append(paths, n.path)
	}
	return paths
}

// ftTestSelPath returns the selected node's path ("" when nothing is selected).
func ftTestSelPath(tr *fileTree) string {
	if n := tr.selected(); n != nil {
		return n.path
	}
	return ""
}

// TestLoadFileTreeGit pins the git-backed loader: .gitignore entries are
// absent, the root is expanded, and every level is dirs first then files,
// case-insensitively alphabetical.
func TestLoadFileTreeGit(t *testing.T) {
	dir := ftTestRepo(t)
	ftTestWriteFiles(t, dir, map[string]string{
		".gitignore":    "ignored.txt\n",
		"README.md":     "# readme\n",
		"main.go":       "package main\n",
		"internal/a.go": "package internal\n",
		"internal/b.go": "package internal\n",
		"docs/notes.md": "# notes\n",
		"ignored.txt":   "secret\n",
		".hidden.txt":   "hidden\n",
	})

	root, err := loadFileTree(dir)
	if err != nil {
		t.Fatalf("loadFileTree(%q): %v", dir, err)
	}
	if root == nil {
		t.Fatal("loadFileTree returned nil root")
	}
	if !root.dir || !root.expanded {
		t.Errorf("root dir=%v expanded=%v, want true/true", root.dir, root.expanded)
	}
	if got, want := root.name, filepath.Base(dir); got != want {
		t.Errorf("root name = %q, want %q", got, want)
	}
	if root.path != "" {
		t.Errorf("root path = %q, want empty", root.path)
	}

	wantRoot := []string{"docs", "internal", ".gitignore", ".hidden.txt", "main.go", "README.md"}
	if got := ftTestChildNames(root); !reflect.DeepEqual(got, wantRoot) {
		t.Errorf("root children = %v, want %v (dirs first, then files)", got, wantRoot)
	}

	// The ignored file must be absent; the not-ignored hidden file present.
	if n := ftFindNode(root, "ignored.txt"); n != nil {
		t.Errorf("ignored.txt present in tree, want absent")
	}
	if n := ftFindNode(root, ".hidden.txt"); n == nil {
		t.Error(".hidden.txt absent from tree, want present (not gitignored)")
	}

	if got, want := ftTestChildNames(ftFindNode(root, "internal")), []string{"a.go", "b.go"}; !reflect.DeepEqual(got, want) {
		t.Errorf("internal children = %v, want %v", got, want)
	}

	for _, p := range []string{"internal/a.go", "internal/b.go", "docs/notes.md", ".hidden.txt"} {
		n := ftFindNode(root, p)
		if n == nil {
			t.Errorf("%s absent from tree", p)
			continue
		}
		if n.dir {
			t.Errorf("%s marked dir, want file", p)
		}
		wantParent := ""
		if i := strings.LastIndex(p, "/"); i >= 0 {
			wantParent = p[:i]
		}
		if n.parent == nil || n.parent.path != wantParent {
			t.Errorf("%s parent = %v, want %q", p, n.parent, wantParent)
		}
	}
}

// TestLoadFileTreeNonGit pins the walk fallback: .git, node_modules and hidden
// directories are skipped, hidden files are kept, and the same ordering applies.
func TestLoadFileTreeNonGit(t *testing.T) {
	dir := t.TempDir()
	ftTestWriteFiles(t, dir, map[string]string{
		"a.txt":               "a\n",
		"sub/b.txt":           "b\n",
		".env":                "ENV=1\n",
		".git/config":         "[core]\n",
		"node_modules/pkg.js": "module.exports = 1\n",
		".hidden/secret.txt":  "secret\n",
	})

	root, err := loadFileTree(dir)
	if err != nil {
		t.Fatalf("loadFileTree(%q): %v", dir, err)
	}
	wantRoot := []string{"sub", ".env", "a.txt"}
	if got := ftTestChildNames(root); !reflect.DeepEqual(got, wantRoot) {
		t.Errorf("root children = %v, want %v", got, wantRoot)
	}
	for _, p := range []string{".git/config", "node_modules/pkg.js", ".hidden/secret.txt"} {
		if n := ftFindNode(root, p); n != nil {
			t.Errorf("%s present in tree, want skipped", p)
		}
	}
	if n := ftFindNode(root, "sub/b.txt"); n == nil {
		t.Error("sub/b.txt absent from tree")
	} else if n.parent == nil || n.parent.path != "sub" {
		t.Errorf("sub/b.txt parent path = %v, want %q", n.parent, "sub")
	}
}

// TestApplyGitMarks is a table over synthetic trees: file markers copy from
// the status map, directories get "•" when any descendant is marked, an
// explicit dir marker wins, and a later apply clears stale markers.
func TestApplyGitMarks(t *testing.T) {
	newTree := func() *fileNode {
		return ftBuildTree([]string{
			"src/main.go",
			"src/lib/util.go",
			"README.md",
		}, "proj")
	}
	tests := []struct {
		name  string
		marks map[string]string
		want  map[string]string
	}{
		{
			name: "mixed markers propagate to ancestors",
			marks: map[string]string{
				"src/main.go":     "M",
				"src/lib/util.go": "A",
				"README.md":       "?",
			},
			want: map[string]string{
				"":                "•",
				"src":             "•",
				"src/lib":         "•",
				"src/main.go":     "M",
				"src/lib/util.go": "A",
				"README.md":       "?",
			},
		},
		{
			name:  "apply clears stale markers",
			marks: map[string]string{"README.md": "D"},
			want: map[string]string{
				"":                "•",
				"src":             "",
				"src/lib":         "",
				"src/main.go":     "",
				"src/lib/util.go": "",
				"README.md":       "D",
			},
		},
		{
			name:  "empty map clears everything",
			marks: nil,
			want: map[string]string{
				"":                "",
				"src":             "",
				"src/lib":         "",
				"src/main.go":     "",
				"src/lib/util.go": "",
				"README.md":       "",
			},
		},
		{
			name:  "explicit dir marker wins over bullet",
			marks: map[string]string{"src": "M", "src/main.go": "M"},
			want: map[string]string{
				"":                "•",
				"src":             "M",
				"src/lib":         "",
				"src/main.go":     "M",
				"src/lib/util.go": "",
				"README.md":       "",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTree()
			applyGitMarks(root, tt.marks)
			for p, want := range tt.want {
				n := ftFindNode(root, p)
				if n == nil {
					t.Errorf("node %q missing", p)
					continue
				}
				if n.git != want {
					t.Errorf("%q git = %q, want %q", p, n.git, want)
				}
			}
		})
	}
}

// TestGitMarks checks the porcelain parse against a real repo: modified,
// staged-new, untracked and deleted files, plus the ancestor "•".
func TestGitMarks(t *testing.T) {
	dir := ftTestRepo(t)
	ftTestWriteFiles(t, dir, map[string]string{
		"dir/mod.txt":  "one\n",
		"dir/keep.txt": "keep\n",
		"top.txt":      "top\n",
	})
	ftTestGit(t, dir, "add", "-A")
	ftTestGit(t, dir, "commit", "-q", "-m", "init")

	ftTestWriteFiles(t, dir, map[string]string{
		"dir/mod.txt": "one\ntwo\n",
		"dir/new.txt": "new\n",
		"dir/add.txt": "add\n",
	})
	ftTestGit(t, dir, "add", "dir/add.txt")
	if err := os.Remove(filepath.Join(dir, "top.txt")); err != nil {
		t.Fatalf("remove top.txt: %v", err)
	}

	marks, err := gitMarks(dir)
	if err != nil {
		t.Fatalf("gitMarks(%q): %v", dir, err)
	}
	want := map[string]string{
		"dir/mod.txt": "M",
		"dir/new.txt": "?",
		"dir/add.txt": "A",
		"top.txt":     "D",
	}
	for p, m := range want {
		if got := marks[p]; got != m {
			t.Errorf("mark %q = %q, want %q", p, got, m)
		}
	}
	if len(marks) != len(want) {
		t.Errorf("marks = %v, want %v", marks, want)
	}

	root, err := loadFileTree(dir)
	if err != nil {
		t.Fatalf("loadFileTree(%q): %v", dir, err)
	}
	applyGitMarks(root, marks)
	for p, m := range map[string]string{"": "•", "dir": "•"} {
		n := ftFindNode(root, p)
		if n == nil {
			t.Errorf("dir node %q missing", p)
			continue
		}
		if n.git != m {
			t.Errorf("dir %q git = %q, want %q", p, n.git, m)
		}
	}
	if n := ftFindNode(root, "dir/keep.txt"); n == nil || n.git != "" {
		t.Errorf("clean file dir/keep.txt git = %v, want empty", n)
	}

	// Applying an empty map clears every marker.
	applyGitMarks(root, map[string]string{})
	for _, p := range []string{"", "dir", "dir/mod.txt"} {
		if n := ftFindNode(root, p); n != nil && n.git != "" {
			t.Errorf("after clear %q git = %q, want empty", p, n.git)
		}
	}
}

// TestGitMarksRename pins the -z rename layout: "R  new\0orig\0" marks the
// new path and skips the original instead of leaking it as another entry.
func TestGitMarksRename(t *testing.T) {
	dir := ftTestRepo(t)
	ftTestWriteFiles(t, dir, map[string]string{"old.txt": "x\n"})
	ftTestGit(t, dir, "add", "-A")
	ftTestGit(t, dir, "commit", "-q", "-m", "init")
	ftTestGit(t, dir, "mv", "old.txt", "new.txt")

	marks, err := gitMarks(dir)
	if err != nil {
		t.Fatalf("gitMarks(%q): %v", dir, err)
	}
	if got := marks["new.txt"]; got != "R" {
		t.Errorf("new.txt mark = %q, want R (marks=%v)", got, marks)
	}
	if _, ok := marks["old.txt"]; ok {
		t.Errorf("old.txt leaked as a mark: %v", marks)
	}
	if len(marks) != 1 {
		t.Errorf("marks = %v, want exactly one rename entry", marks)
	}
}

// TestGitMarksNonRepo pins the not-a-repo contract: empty map, nil error.
func TestGitMarksNonRepo(t *testing.T) {
	marks, err := gitMarks(t.TempDir())
	if err != nil {
		t.Fatalf("gitMarks(non-repo): %v", err)
	}
	if len(marks) != 0 {
		t.Errorf("marks = %v, want empty", marks)
	}
}

// ftTestNavOps are the mutations the navigation table can apply, in order.
func ftTestNavOps() map[string]func(*fileTree) {
	return map[string]func(*fileTree){
		"expand":   func(t *fileTree) { t.expand() },
		"collapse": func(t *fileTree) { t.collapse() },
		"toggle":   func(t *fileTree) { t.toggle() },
		"move+1":   func(t *fileTree) { t.move(1) },
		"move-1":   func(t *fileTree) { t.move(-1) },
		"move+2":   func(t *fileTree) { t.move(2) },
		"move-2":   func(t *fileTree) { t.move(-2) },
		"move+10":  func(t *fileTree) { t.move(10) },
		"move-10":  func(t *fileTree) { t.move(-10) },
		"expandDirB": func(t *fileTree) {
			if n := ftFindNode(t.root, "dirB"); n != nil {
				n.expanded = true
			}
			t.rebuild()
		},
		"collapseDirA": func(t *fileTree) {
			if n := ftFindNode(t.root, "dirA"); n != nil {
				n.expanded = false
			}
			t.rebuild()
		},
	}
}

// TestFileTreeNavigation is the table-driven expand/collapse/toggle/move/reveal
// behaviour test, including selection stability across rebuilds and the
// fallback to the nearest visible ancestor when the selection goes out of view.
func TestFileTreeNavigation(t *testing.T) {
	newTree := func() *fileTree {
		root := ftBuildTree([]string{
			"dirA/a1.go",
			"dirA/sub/sub1.go",
			"dirB/b1.go",
			"root.txt",
		}, "proj")
		tr := newFileTree(root)
		return &tr
	}
	topRows := []string{"dirA", "dirB", "root.txt"}
	dirARows := []string{"dirA", "dirA/sub", "dirA/a1.go", "dirB", "root.txt"}
	subRows := []string{"dirA", "dirA/sub", "dirA/sub/sub1.go", "dirA/a1.go", "dirB", "root.txt"}
	dirBRows := []string{"dirA", "dirA/sub", "dirA/a1.go", "dirB", "dirB/b1.go", "root.txt"}

	tests := []struct {
		name     string
		steps    []string
		wantRows []string
		wantSel  string
	}{
		{
			name:     "initial root expanded top level",
			wantRows: topRows,
			wantSel:  "dirA",
		},
		{
			name:     "move clamps at bottom",
			steps:    []string{"move+10"},
			wantRows: topRows,
			wantSel:  "root.txt",
		},
		{
			name:     "move clamps at top",
			steps:    []string{"move+10", "move-10"},
			wantRows: topRows,
			wantSel:  "dirA",
		},
		{
			name:     "expand keeps selection on dir",
			steps:    []string{"expand"},
			wantRows: dirARows,
			wantSel:  "dirA",
		},
		{
			name:     "second expand enters first child",
			steps:    []string{"expand", "expand"},
			wantRows: dirARows,
			wantSel:  "dirA/sub",
		},
		{
			name:     "toggle expands dir",
			steps:    []string{"toggle"},
			wantRows: dirARows,
			wantSel:  "dirA",
		},
		{
			name:     "toggle collapses dir",
			steps:    []string{"expand", "toggle"},
			wantRows: topRows,
			wantSel:  "dirA",
		},
		{
			name:     "collapse child selects parent",
			steps:    []string{"expand", "expand", "collapse"},
			wantRows: dirARows,
			wantSel:  "dirA",
		},
		{
			name:     "collapse file selects parent dir",
			steps:    []string{"reveal:dirA/sub/sub1.go", "collapse"},
			wantRows: subRows,
			wantSel:  "dirA/sub",
		},
		{
			name:     "collapse expanded dir stays on it",
			steps:    []string{"reveal:dirA/sub/sub1.go", "move-2", "collapse"},
			wantRows: topRows,
			wantSel:  "dirA",
		},
		{
			name:     "reveal expands ancestors and selects",
			steps:    []string{"reveal:dirA/sub/sub1.go"},
			wantRows: subRows,
			wantSel:  "dirA/sub/sub1.go",
		},
		{
			name:     "reveal unknown path is a no-op",
			steps:    []string{"reveal:nope.go"},
			wantRows: topRows,
			wantSel:  "dirA",
		},
		{
			name:     "expand on a file is a no-op",
			steps:    []string{"move+2", "expand"},
			wantRows: topRows,
			wantSel:  "root.txt",
		},
		{
			name:     "toggle on a file is a no-op",
			steps:    []string{"move+2", "toggle"},
			wantRows: topRows,
			wantSel:  "root.txt",
		},
		{
			name:     "selection stable across rebuild of another subtree",
			steps:    []string{"expand", "move+2", "expandDirB"},
			wantRows: dirBRows,
			wantSel:  "dirA/a1.go",
		},
		{
			name:     "selection falls back to visible ancestor on rebuild",
			steps:    []string{"reveal:dirA/sub/sub1.go", "collapseDirA"},
			wantRows: topRows,
			wantSel:  "dirA",
		},
	}

	ops := ftTestNavOps()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTree()
			for _, step := range tt.steps {
				if path, ok := strings.CutPrefix(step, "reveal:"); ok {
					tr.reveal(path)
					continue
				}
				op, ok := ops[step]
				if !ok {
					t.Fatalf("unknown step %q", step)
				}
				op(tr)
			}
			if got := ftTestRowPaths(tr); !reflect.DeepEqual(got, tt.wantRows) {
				t.Errorf("rows = %v, want %v", got, tt.wantRows)
			}
			if got := ftTestSelPath(tr); got != tt.wantSel {
				t.Errorf("selection = %q, want %q", got, tt.wantSel)
			}
		})
	}
}

// TestFileTreeEmpty pins the empty-tree contract: no rows, nil selection, and
// all mutations and rendering are safe no-ops that still honour the box size.
func TestFileTreeEmpty(t *testing.T) {
	root := ftBuildTree(nil, "empty")
	tr := newFileTree(root)
	if len(tr.rows) != 0 {
		t.Fatalf("rows = %v, want none", ftTestRowPaths(&tr))
	}
	if tr.selected() != nil {
		t.Fatalf("selected = %v, want nil", tr.selected())
	}
	tr.move(3)
	tr.expand()
	tr.collapse()
	tr.toggle()
	tr.reveal("anything")
	if len(tr.rows) != 0 || tr.selected() != nil {
		t.Errorf("mutations on empty tree changed it: rows=%v sel=%v", ftTestRowPaths(&tr), tr.selected())
	}
	lines := tr.render(20, 4, true)
	if len(lines) != 4 {
		t.Fatalf("render returned %d lines, want 4", len(lines))
	}
	for i, ln := range lines {
		if got := lipgloss.Width(ln); got != 20 {
			t.Errorf("line %d width = %d, want 20", i, got)
		}
	}
}

// TestFileTreeFilter is the table-driven fuzzy-filter test: base-name
// substrings beat path substrings, which beat in-order subsequences; results
// are capped at 200.
func TestFileTreeFilter(t *testing.T) {
	paths := []string{
		"abc.go",
		"src/abc.go",
		"xabc.go",
		"zabc/deep.go",
		"src/axbyc.go",
		"a/b/c.txt",
		"src/ab.go",
		"README.md",
		"src/Main.go",
		"cmd/main_helper.go",
		"src/main.go",
		"src/domain.go",
	}
	root := ftBuildTree(paths, "proj")
	tr := newFileTree(root)

	allFiles := []string{
		"a/b/c.txt", "cmd/main_helper.go",
		"src/ab.go", "src/abc.go", "src/axbyc.go", "src/domain.go", "src/Main.go", "src/main.go",
		"zabc/deep.go",
		"abc.go", "README.md", "xabc.go",
	}
	tests := []struct {
		name string
		q    string
		want []string
	}{
		{
			name: "base substring before path substring and subsequence",
			q:    "abc",
			want: []string{"abc.go", "src/abc.go", "xabc.go", "zabc/deep.go", "src/axbyc.go", "a/b/c.txt"},
		},
		{
			name: "case insensitive",
			q:    "ABC",
			want: []string{"abc.go", "src/abc.go", "xabc.go", "zabc/deep.go", "src/axbyc.go", "a/b/c.txt"},
		},
		{
			name: "base substrings alphabetical, then subsequence",
			q:    "main",
			want: []string{"cmd/main_helper.go", "src/Main.go", "src/main.go", "src/domain.go"},
		},
		{
			name: "equal spans ordered by match start then path",
			q:    "mn",
			want: []string{"cmd/main_helper.go", "src/Main.go", "src/main.go", "src/domain.go"},
		},
		{
			name: "no match",
			q:    "zzz",
			want: []string{},
		},
		{
			name: "empty query returns files in tree order",
			q:    "",
			want: allFiles,
		},
		{
			name: "whitespace-only query behaves like empty",
			q:    "   ",
			want: allFiles,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ftTestFilterPaths(tr.filter(tt.q))
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("filter(%q) = %v, want %v", tt.q, got, tt.want)
			}
		})
	}
}

// TestFileTreeFilterCap pins the 200-result ceiling on a large tree.
func TestFileTreeFilterCap(t *testing.T) {
	paths := make([]string, 250)
	for i := range paths {
		paths[i] = fmt.Sprintf("f%03d.txt", i)
	}
	tr := newFileTree(ftBuildTree(paths, "proj"))
	for _, q := range []string{"", ".txt", "f"} {
		if got := len(tr.filter(q)); got != 200 {
			t.Errorf("len(filter(%q)) = %d, want 200", q, got)
		}
	}
}

// TestFileTreeRender pins render's box contract: exactly h lines, each exactly
// w cells wide (including ANSI styling), scrolling so the selection is visible.
func TestFileTreeRender(t *testing.T) {
	newTree := func() *fileTree {
		root := ftBuildTree([]string{
			"dirA/a1.go",
			"dirA/sub/sub1.go",
			"dirB/b1.go",
			"root.txt",
		}, "proj")
		tr := newFileTree(root)
		return &tr
	}
	tests := []struct {
		name    string
		w, h    int
		focused bool
		setup   func(*fileTree)
	}{
		{name: "fits whole tree", w: 20, h: 10, focused: true},
		{name: "unfocused still exact", w: 24, h: 5, focused: false},
		{name: "narrow pane", w: 10, h: 5, focused: true},
		{name: "two cells", w: 2, h: 2, focused: true},
		{name: "one cell", w: 1, h: 1, focused: true},
		{name: "wide single row", w: 80, h: 1, focused: true},
		{
			name: "scrolls to bottom selection",
			w:    20, h: 3, focused: true,
			setup: func(tr *fileTree) {
				tr.reveal("dirA/sub/sub1.go")
				tr.move(10)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTree()
			if tt.setup != nil {
				tt.setup(tr)
			}
			lines := tr.render(tt.w, tt.h, tt.focused)
			if len(lines) != tt.h {
				t.Fatalf("render returned %d lines, want %d", len(lines), tt.h)
			}
			for i, ln := range lines {
				if got := lipgloss.Width(ln); got != tt.w {
					t.Errorf("line %d width = %d, want %d (line %q)", i, got, tt.w, ln)
				}
			}
			if tt.setup != nil {
				plain := ansiSeq.ReplaceAllString(strings.Join(lines, "\n"), "")
				if !strings.Contains(plain, "root.txt") {
					t.Errorf("scrolled render missing selected root.txt:\n%s", plain)
				}
				if strings.Contains(plain, "dirA") {
					t.Errorf("scrolled render still shows top row dirA:\n%s", plain)
				}
			}
		})
	}
}

// TestFileTreeRenderMarker pins the right-aligned git marker and dir glyphs.
func TestFileTreeRenderMarker(t *testing.T) {
	root := ftBuildTree([]string{"dir/a.go", "dir/b.go"}, "proj")
	applyGitMarks(root, map[string]string{"dir/a.go": "M", "dir/b.go": "?"})
	tr := newFileTree(root)
	tr.expand()

	lines := tr.render(20, 3, false)
	plain := make([]string, len(lines))
	for i, ln := range lines {
		plain[i] = ansiSeq.ReplaceAllString(ln, "")
		if got := lipgloss.Width(ln); got != 20 {
			t.Errorf("line %d width = %d, want 20", i, got)
		}
	}
	// Rows: the dir, then its two files; dir is selected by default.
	if !strings.HasPrefix(plain[0], "  ▾ dir") || !strings.HasSuffix(plain[0], "•") {
		t.Errorf("dir row = %q, want indent, expanded glyph and bullet marker", plain[0])
	}
	if !strings.HasPrefix(plain[1], "      a.go") || !strings.HasSuffix(plain[1], "M") {
		t.Errorf("file row = %q, want indent+glyph prefix and trailing M marker", plain[1])
	}
	if !strings.HasPrefix(plain[2], "      b.go") || !strings.HasSuffix(plain[2], "?") {
		t.Errorf("file row = %q, want indent+glyph prefix and trailing ? marker", plain[2])
	}
}

// TestFileTreeRenderWidths sweeps pane sizes over a tree with multi-byte and
// long names plus markers: every render must still be exactly h lines of w cells.
func TestFileTreeRenderWidths(t *testing.T) {
	root := ftBuildTree([]string{
		"日本語テキスト.go",
		"dir/ééééé.go",
		"dir/sub/abcdefghijklmnopqrstuvwxyz.go",
		"README.md",
	}, "proj")
	applyGitMarks(root, map[string]string{
		"日本語テキスト.go":                            "?",
		"dir/sub/abcdefghijklmnopqrstuvwxyz.go": "M",
	})
	tr := newFileTree(root)
	tr.reveal("dir/sub/abcdefghijklmnopqrstuvwxyz.go")

	widths := []int{1, 2, 3, 5, 8, 12, 20, 30}
	heights := []int{1, 2, 3, 6}
	for _, w := range widths {
		for _, h := range heights {
			name := fmt.Sprintf("w%d_h%d", w, h)
			t.Run(name, func(t *testing.T) {
				lines := tr.render(w, h, true)
				if len(lines) != h {
					t.Fatalf("render(%d,%d) returned %d lines, want %d", w, h, len(lines), h)
				}
				for i, ln := range lines {
					if got := lipgloss.Width(ln); got != w {
						t.Errorf("line %d width = %d, want %d (line %q)", i, got, w, ln)
					}
				}
			})
		}
	}
}

// TestGitMarksSubdirectoryRoot pins the path coordinate space: status paths
// are repo-root relative, so a subdirectory root must get them re-based to
// match loadFileTree's root-relative paths.
func TestGitMarksSubdirectoryRoot(t *testing.T) {
	dir := ftTestRepo(t)
	ftTestWriteFiles(t, dir, map[string]string{
		"pkg/a.txt":   "a\n",
		"pkg/b.txt":   "b\n",
		"outside.txt": "out\n",
	})
	ftTestGit(t, dir, "add", "-A")
	ftTestGit(t, dir, "commit", "-q", "-m", "init")
	ftTestWriteFiles(t, dir, map[string]string{"pkg/a.txt": "a\nchanged\n"})
	// A rename outside root must not leak its original path as a bogus mark.
	ftTestGit(t, dir, "mv", "outside.txt", "moved.txt")

	sub := filepath.Join(dir, "pkg")
	marks, err := gitMarks(sub)
	if err != nil {
		t.Fatalf("gitMarks(%q): %v", sub, err)
	}
	if got := marks["a.txt"]; got != "M" {
		t.Errorf("a.txt mark = %q, want M (marks=%v)", got, marks)
	}
	if _, ok := marks["pkg/a.txt"]; ok {
		t.Errorf("pkg/a.txt leaked without rebasing: %v", marks)
	}
	if len(marks) != 1 {
		t.Errorf("marks = %v, want only a.txt (out-of-root rename must not leak)", marks)
	}

	root, err := loadFileTree(sub)
	if err != nil {
		t.Fatalf("loadFileTree(%q): %v", sub, err)
	}
	applyGitMarks(root, marks)
	if n := ftFindNode(root, "a.txt"); n == nil || n.git != "M" {
		t.Errorf("a.txt node = %v, want marker M", n)
	}
	if n := ftFindNode(root, ""); n == nil || n.git != "•" {
		t.Errorf("root node = %v, want bullet marker", n)
	}
}
