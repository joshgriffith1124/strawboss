package ui

import (
	"fmt"
	"image/color"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"charm.land/lipgloss/v2"
)

// fileNode is one entry in the project tree.
type fileNode struct {
	name     string // base name
	path     string // slash-separated path relative to the root ("" for the root)
	dir      bool
	children []*fileNode // dirs first, then files, each alphabetical (case-insensitive)
	expanded bool
	parent   *fileNode
	git      string // git marker: "M" modified, "A" added/staged-new, "?" untracked, "D" deleted, "R" renamed, "" clean; dirs get "•" when any descendant has a marker
}

// loadFileTree lists the project under root. In a git repo it uses
// `git -C root ls-files -z --cached --others --exclude-standard` (so .gitignore
// is respected) and builds directories from the paths; outside git it walks the
// directory, skipping .git, node_modules and hidden dirs. Root comes back expanded.
func loadFileTree(root string) (*fileNode, error) {
	clean := filepath.Clean(root)
	var paths []string
	if tracked, ok := ftGitListFiles(clean); ok {
		paths = tracked
	} else {
		walked, err := ftWalkFiles(clean)
		if err != nil {
			return nil, fmt.Errorf("loadFileTree %s: %w", root, err)
		}
		paths = walked
	}
	return ftBuildTree(paths, filepath.Base(clean)), nil
}

// ftGitListFiles returns the tracked and untracked (but not ignored) paths
// under root, relative to root. ok is false when git is missing or root is
// not inside a work tree, so the caller can fall back to walking.
func ftGitListFiles(root string) (paths []string, ok bool) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, false
	}
	out, err := exec.Command("git", "-C", root,
		"ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		return nil, false
	}
	parts := strings.Split(string(out), "\x00")
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		p = filepath.ToSlash(p)
		if seen[p] {
			continue
		}
		seen[p] = true
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, true
}

// ftWalkFiles walks a non-git root and returns slash-separated relative file
// paths. .git, node_modules and hidden directories are skipped (hidden files
// are not, matching the contract).
func ftWalkFiles(root string) ([]string, error) {
	var paths []string
	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() {
				if name == ".git" || name == "node_modules" || strings.HasPrefix(name, ".") {
					continue
				}
				if err := walk(filepath.Join(dir, name), path.Join(rel, name)); err != nil {
					return err
				}
				continue
			}
			paths = append(paths, path.Join(rel, name))
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
}

// ftBuildTree turns a list of slash-separated file paths into a node tree with
// the root expanded. Directories are created implicitly from the paths.
func ftBuildTree(paths []string, rootName string) *fileNode {
	root := &fileNode{name: rootName, dir: true, expanded: true}
	byPath := map[string]*fileNode{"": root}
	for _, p := range paths {
		p = strings.TrimPrefix(filepath.ToSlash(p), "./")
		if p == "" || p == "." {
			continue
		}
		cur := root
		curPath := ""
		for _, part := range strings.Split(p, "/") {
			if part == "" || part == "." {
				continue
			}
			curPath = path.Join(curPath, part)
			child := byPath[curPath]
			if child == nil {
				child = &fileNode{name: part, path: curPath, dir: true, parent: cur}
				byPath[curPath] = child
				cur.children = append(cur.children, child)
			}
			cur = child
		}
		cur.dir = false
	}
	ftSortTree(root)
	return root
}

// ftSortTree orders every sibling list dirs first, then case-insensitively
// alphabetical; equal case folds fall back to the exact name so the order is
// stable across runs.
func ftSortTree(n *fileNode) {
	sort.Slice(n.children, func(i, j int) bool {
		a, b := n.children[i], n.children[j]
		if a.dir != b.dir {
			return a.dir
		}
		al, bl := strings.ToLower(a.name), strings.ToLower(b.name)
		if al != bl {
			return al < bl
		}
		return a.name < b.name
	})
	for _, c := range n.children {
		if c.dir {
			ftSortTree(c)
		}
	}
}

// gitMarks runs `git -C root status --porcelain=v1 -z` and returns path -> marker
// (see fileNode.git). Not a repo / git missing => empty map, nil error.
func gitMarks(root string) (map[string]string, error) {
	marks := make(map[string]string)
	if _, err := exec.LookPath("git"); err != nil {
		return marks, nil
	}
	// Porcelain paths are relative to the repository root even when root is
	// a subdirectory; loadFileTree's paths are relative to root, so strip the
	// cwd prefix to keep the two in the same coordinate space.
	prefix := ""
	if p, err := exec.Command("git", "-C", root, "rev-parse", "--show-prefix").Output(); err == nil {
		prefix = strings.TrimSpace(string(p))
	}
	out, err := exec.Command("git", "-C", root, "status", "--porcelain=v1", "-z").Output()
	if err != nil {
		return marks, nil
	}
	fields := strings.Split(string(out), "\x00")
	for i := 0; i < len(fields); i++ {
		e := fields[i]
		if len(e) < 3 {
			continue
		}
		x, y := e[0], e[1]
		// With -z a rename/copy is "XY new\0orig\0": skip the original path
		// so it is not misread as another entry, even when the new path falls
		// outside root and gets dropped below.
		if x == 'R' || y == 'R' || x == 'C' || y == 'C' {
			i++
		}
		rel := filepath.ToSlash(e[3:])
		if prefix != "" {
			if !strings.HasPrefix(rel, prefix) {
				continue // change outside root
			}
			rel = strings.TrimPrefix(rel, prefix)
		}
		marks[rel] = ftStatusMark(x, y)
	}
	return marks, nil
}

// ftStatusMark maps a porcelain XY status pair to a tree marker. Renames and
// copies win over a worktree modification; deletions win over additions so a
// staged-add-then-deleted file reads "D".
func ftStatusMark(x, y byte) string {
	switch {
	case x == '?' && y == '?':
		return "?"
	case x == 'R' || y == 'R' || x == 'C' || y == 'C':
		return "R"
	case x == 'D' || y == 'D':
		return "D"
	case x == 'A' || y == 'A':
		return "A"
	case x == 'M' || y == 'M' || x == 'T' || y == 'T':
		return "M"
	default:
		return "M"
	}
}

// applyGitMarks sets git markers on files and "•" on their ancestor dirs (clears old ones first).
func applyGitMarks(root *fileNode, marks map[string]string) {
	if root == nil {
		return
	}
	ftClearMarks(root)
	var mark func(n *fileNode) bool
	mark = func(n *fileNode) bool {
		if !n.dir {
			if m, ok := marks[n.path]; ok && m != "" {
				n.git = m
			}
			return n.git != ""
		}
		has := false
		for _, c := range n.children {
			if mark(c) {
				has = true
			}
		}
		if m, ok := marks[n.path]; ok && m != "" {
			n.git = m
		} else if has {
			n.git = "•"
		}
		return n.git != ""
	}
	mark(root)
}

// ftClearMarks resets every git marker in the subtree.
func ftClearMarks(n *fileNode) {
	n.git = ""
	for _, c := range n.children {
		ftClearMarks(c)
	}
}

// fileTree is the navigable, flattened view of the expanded nodes.
type fileTree struct {
	root *fileNode
	rows []*fileNode // visible nodes in display order (root itself not shown)
	sel  int         // index into rows
	top  int         // first visible row (scroll)
}

// newFileTree wraps root in a navigable tree. The root is always expanded so
// its children are the initial rows.
func newFileTree(root *fileNode) fileTree {
	if root != nil {
		root.expanded = true
	}
	t := fileTree{root: root}
	t.rebuild()
	return t
}

// rebuild recomputes rows after expand/collapse, keep selection on the same node when possible
func (t *fileTree) rebuild() {
	var prev *fileNode
	if t.sel >= 0 && t.sel < len(t.rows) {
		prev = t.rows[t.sel]
	}
	t.rows = t.rows[:0]
	var walk func(n *fileNode)
	walk = func(n *fileNode) {
		for _, c := range n.children {
			t.rows = append(t.rows, c)
			if c.dir && c.expanded {
				walk(c)
			}
		}
	}
	if t.root != nil {
		walk(t.root)
	}
	if len(t.rows) == 0 {
		t.sel, t.top = 0, 0
		return
	}
	t.sel = ftIndexOf(t.rows, prev)
	if t.sel < 0 {
		// The selected node went out of view (an ancestor collapsed): fall
		// back to the nearest ancestor that is still visible.
		for p := prev; p != nil; p = p.parent {
			if i := ftIndexOf(t.rows, p); i >= 0 {
				t.sel = i
				break
			}
		}
	}
	if t.sel < 0 {
		t.sel = 0
	}
	if t.sel >= len(t.rows) {
		t.sel = len(t.rows) - 1
	}
	if t.top < 0 {
		t.top = 0
	}
	if t.top > t.sel {
		t.top = t.sel
	}
}

// ftIndexOf returns the index of n in rows, or -1 when absent.
func ftIndexOf(rows []*fileNode, n *fileNode) int {
	if n == nil {
		return -1
	}
	for i, row := range rows {
		if row == n {
			return i
		}
	}
	return -1
}

// move clamps
func (t *fileTree) move(delta int) {
	if len(t.rows) == 0 {
		t.sel = 0
		return
	}
	t.sel += delta
	if t.sel < 0 {
		t.sel = 0
	}
	if t.sel >= len(t.rows) {
		t.sel = len(t.rows) - 1
	}
}

// selected returns the selected node, nil when empty.
func (t *fileTree) selected() *fileNode {
	if t.sel < 0 || t.sel >= len(t.rows) {
		return nil
	}
	return t.rows[t.sel]
}

// expand: dir expands (or moves into the first child if already expanded).
func (t *fileTree) expand() {
	n := t.selected()
	if n == nil || !n.dir {
		return
	}
	if !n.expanded {
		n.expanded = true
		t.rebuild()
		return
	}
	if len(n.children) == 0 {
		return
	}
	if i := ftIndexOf(t.rows, n); i >= 0 && i+1 < len(t.rows) {
		t.sel = i + 1
	}
}

// collapse: an expanded dir collapses; otherwise select the parent dir.
func (t *fileTree) collapse() {
	n := t.selected()
	if n == nil {
		return
	}
	if n.dir && n.expanded {
		n.expanded = false
		t.rebuild()
		return
	}
	p := n.parent
	if p == nil || p.path == "" {
		return // the root is not a row; nothing to select
	}
	if i := ftIndexOf(t.rows, p); i >= 0 {
		t.sel = i
	}
}

// toggle flips a dir's expanded state.
func (t *fileTree) toggle() {
	n := t.selected()
	if n == nil || !n.dir {
		return
	}
	n.expanded = !n.expanded
	t.rebuild()
}

// reveal expands ancestors and selects path if present.
func (t *fileTree) reveal(path string) {
	if t.root == nil {
		return
	}
	n := ftFindNode(t.root, path)
	if n == nil {
		return
	}
	for p := n.parent; p != nil; p = p.parent {
		p.expanded = true
	}
	t.rebuild()
	if i := ftIndexOf(t.rows, n); i >= 0 {
		t.sel = i
	}
}

// ftFindNode returns the node at the given relative path, or nil.
func ftFindNode(n *fileNode, target string) *fileNode {
	if n == nil {
		return nil
	}
	if n.path == target {
		return n
	}
	for _, c := range n.children {
		if found := ftFindNode(c, target); found != nil {
			return found
		}
	}
	return nil
}

// filter returns files whose path contains q (case-insensitive, also matches
// when all chars of q appear in order), best matches first, max 200.
func (t *fileTree) filter(q string) []*fileNode {
	if t.root == nil {
		return nil
	}
	var files []*fileNode
	var walk func(n *fileNode)
	walk = func(n *fileNode) {
		for _, c := range n.children {
			if c.dir {
				walk(c)
			} else {
				files = append(files, c)
			}
		}
	}
	walk(t.root)

	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		if len(files) > 200 {
			files = files[:200]
		}
		return files
	}

	type ftMatch struct {
		node  *fileNode
		rank  int
		start int
		span  int
	}
	matches := make([]ftMatch, 0, len(files))
	for _, f := range files {
		if rank, start, span, ok := ftMatchRank(f, q); ok {
			matches = append(matches, ftMatch{f, rank, start, span})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		if a.span != b.span {
			return a.span < b.span
		}
		if a.start != b.start {
			return a.start < b.start
		}
		return a.node.path < b.node.path
	})
	if len(matches) > 200 {
		matches = matches[:200]
	}
	out := make([]*fileNode, len(matches))
	for i, m := range matches {
		out[i] = m.node
	}
	return out
}

// ftMatchRank scores one file against a lower-cased query. Lower rank is a
// better match: base-name substring, path substring, base-name subsequence,
// path subsequence. start is the match offset and span its width, used to put
// tighter and earlier matches first within a rank.
func ftMatchRank(n *fileNode, q string) (rank, start, span int, ok bool) {
	pl := strings.ToLower(n.path)
	bl := strings.ToLower(n.name)
	if i := strings.Index(bl, q); i >= 0 {
		return 0, i, len(q), true
	}
	if i := strings.Index(pl, q); i >= 0 {
		return 1, i, len(q), true
	}
	if s, sp, found := ftSubsequence(bl, q); found {
		return 2, s, sp, true
	}
	if s, sp, found := ftSubsequence(pl, q); found {
		return 3, s, sp, true
	}
	return 0, 0, 0, false
}

// ftSubsequence reports the span covering the first in-order occurrence of
// every query byte in s.
func ftSubsequence(s, q string) (start, span int, ok bool) {
	first, last := -1, -1
	j := 0
	for i := 0; i < len(s) && j < len(q); i++ {
		if s[i] == q[j] {
			if first < 0 {
				first = i
			}
			last = i
			j++
		}
	}
	if j < len(q) || first < 0 {
		return 0, 0, false
	}
	return first, last - first + 1, true
}

// render returns exactly h lines, each exactly w cells wide, scrolling so sel is visible.
func (t *fileTree) render(w, h int, focused bool) []string {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	lines := make([]string, h)
	if len(t.rows) == 0 {
		for i := range lines {
			lines[i] = strings.Repeat(" ", w)
		}
		return lines
	}

	if t.sel < 0 {
		t.sel = 0
	}
	if t.sel >= len(t.rows) {
		t.sel = len(t.rows) - 1
	}
	if t.sel < t.top {
		t.top = t.sel
	}
	if t.sel >= t.top+h {
		t.top = t.sel - h + 1
	}
	if t.top < 0 {
		t.top = 0
	}
	if maxTop := len(t.rows) - h; t.top > maxTop {
		t.top = maxTop
		if t.top < 0 {
			t.top = 0
		}
	}

	for i := 0; i < h; i++ {
		idx := t.top + i
		if idx < 0 || idx >= len(t.rows) {
			lines[i] = strings.Repeat(" ", w)
			continue
		}
		lines[i] = t.ftRenderRow(t.rows[idx], w, idx == t.sel, focused)
	}
	return lines
}

// ftRenderRow renders one tree row padded/styled to exactly w cells: indent
// two per depth, a dir glyph, the name, and a right-aligned git marker.
func (t *fileTree) ftRenderRow(n *fileNode, w int, selected, focused bool) string {
	if w < 1 {
		return ""
	}
	if w < 2 {
		return ftRowStyle(nil, selected).Render(" ")
	}
	indent := 2 * ftNodeDepth(n)
	if indent > w-2 {
		indent = w - 2
	}
	glyph := "  "
	if n.dir {
		if n.expanded {
			glyph = "▾ "
		} else {
			glyph = "▸ "
		}
	}
	glyphW := lipgloss.Width(glyph)

	marker := n.git
	if lipgloss.Width(marker) > w-indent-glyphW {
		marker = ""
	}
	avail := w - indent - glyphW - lipgloss.Width(marker)
	name := ""
	if avail > 0 {
		name = truncPlain(n.name, avail)
	}
	nameW := lipgloss.Width(name)
	pad := w - indent - glyphW - nameW - lipgloss.Width(marker)
	if pad < 0 {
		pad = 0
	}

	var nameFg color.Color = cText
	if n.dir {
		nameFg = cRun
	}
	if selected && focused {
		nameFg = cBrite
	}

	var b strings.Builder
	b.WriteString(ftRowStyle(nil, selected).Render(strings.Repeat(" ", indent)))
	if n.dir {
		b.WriteString(ftRowStyle(cRun, selected).Bold(true).Render(glyph))
	} else {
		b.WriteString(ftRowStyle(nil, selected).Render(glyph))
	}
	nameStyle := ftRowStyle(nameFg, selected)
	if n.dir {
		nameStyle = nameStyle.Bold(true)
	}
	b.WriteString(nameStyle.Render(name))
	b.WriteString(ftRowStyle(nil, selected).Render(strings.Repeat(" ", pad)))
	if marker != "" {
		b.WriteString(ftRowStyle(ftMarkColor(marker), selected).Render(marker))
	}
	return b.String()
}

// ftNodeDepth is the number of ancestors between a node and the root; the
// root's direct children have depth 1.
func ftNodeDepth(n *fileNode) int {
	d := 0
	for p := n.parent; p != nil; p = p.parent {
		d++
	}
	return d
}

// ftRowStyle builds a row segment style, optionally adding the selection
// background.
func ftRowStyle(fg color.Color, selected bool) lipgloss.Style {
	st := lipgloss.NewStyle()
	if fg != nil {
		st = st.Foreground(fg)
	}
	if selected {
		st = st.Background(cSel)
	}
	return st
}

// ftMarkColor maps a git marker to its palette colour.
func ftMarkColor(m string) color.Color {
	switch m {
	case "M":
		return cAmber
	case "A", "?":
		return cTeal
	case "D":
		return cErr
	case "R":
		return cRun
	case "•":
		return cFaint
	default:
		return cDim
	}
}
