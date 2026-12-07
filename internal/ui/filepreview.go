package ui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/charmbracelet/x/ansi"
)

const (
	// previewMaxBytes is how much of a file the preview reads. Large files
	// are cut here and marked "(truncated)" in the header.
	previewMaxBytes = 2 << 20 // 2 MB
	// previewSniffBytes bounds the NUL-byte binary check.
	previewSniffBytes = 8 << 10 // 8 KB
	// previewCacheSize is the LRU bound for previewCache.
	previewCacheSize = 16
	// previewBinaryNote is shown instead of content for binary files.
	previewBinaryNote = "binary file — no preview"
)

// filePreview is a loaded, highlighted file.
type filePreview struct {
	path    string   // relative path, as given
	lines   []string // one ANSI-highlighted string per source line, tabs expanded to 4 columns, no trailing newline
	lang    string   // chroma lexer name, "" if plain
	info    string   // short status for the pane header, e.g. "Go · 214 lines · 6.1 KB" or "binary · 2.3 MB"
	binary  bool
	modTime time.Time
	size    int64
}

// loadPreview reads root/rel. Binary files (NUL byte in the first 8 KB or
// invalid UTF-8) produce no lines and binary=true. Files over 2 MB load only
// the first 2 MB and say "(truncated)" in info. Lexer: chroma
// lexers.Match(filename), then lexers.Analyse(content), else plain. Style
// "github-dark"; formatter "terminal16m". Never returns ANSI that spans
// lines: the formatter resets and re-opens the active style at every line
// boundary, and every returned line ends with a reset.
func loadPreview(root, rel string) (filePreview, error) {
	abs := filepath.Join(root, rel)
	f, err := os.Open(abs)
	if err != nil {
		return filePreview{}, fmt.Errorf("load preview %s: %w", rel, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return filePreview{}, fmt.Errorf("load preview %s: %w", rel, err)
	}

	p := filePreview{path: rel, modTime: st.ModTime(), size: st.Size()}

	data, err := io.ReadAll(io.LimitReader(f, previewMaxBytes))
	if err != nil {
		return filePreview{}, fmt.Errorf("load preview %s: %w", rel, err)
	}
	truncated := st.Size() > previewMaxBytes

	// Binary sniffing: a NUL byte in the first 8 KB, or content that is not
	// valid UTF-8. When we cut at exactly 2 MB we may have sliced a rune in
	// half, so trim the partial rune before deciding the file is binary.
	sniff := data
	if len(sniff) > previewSniffBytes {
		sniff = sniff[:previewSniffBytes]
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		p.binary = true
		p.info = "binary · " + previewSize(st.Size())
		return p, nil
	}
	if truncated {
		for i := 0; i < utf8.UTFMax && len(data) > 0 && !utf8.Valid(data); i++ {
			data = data[:len(data)-1]
		}
	}
	if !utf8.Valid(data) {
		p.binary = true
		p.info = "binary · " + previewSize(st.Size())
		return p, nil
	}

	text := string(data)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "")
	text = expandPreviewTabs(text)

	lexer := lexers.Match(filepath.Base(rel))
	if lexer == nil {
		lexer = lexers.Analyse(text)
	}
	if lexer != nil {
		p.lang = lexer.Config().Name
		if p.lang == "plaintext" {
			// chroma calls its text fallback a lexer; the pane treats it as
			// unhighlighted so the header reads "text" instead.
			p.lang = ""
		}
	}

	lines, err := previewHighlight(lexer, text)
	if err != nil {
		// A tokeniser failure should still show the file, just uncoloured.
		p.lang = ""
		lines = previewPlainLines(text)
	}
	p.lines = lines

	parts := []string{"text"}
	if p.lang != "" {
		parts[0] = p.lang
	}
	parts = append(parts, fmt.Sprintf("%d lines", len(lines)), previewSize(st.Size()))
	if truncated {
		parts = append(parts, "(truncated)")
	}
	p.info = strings.Join(parts, " · ")
	return p, nil
}

// previewHighlight runs the whole file through chroma's terminal16m formatter.
// That formatter resets its active style before every newline and re-opens it
// on the next line, which is exactly the per-line self-containment the UI
// needs. We then split on newlines and make sure each piece ends in a reset.
func previewHighlight(lexer chroma.Lexer, text string) ([]string, error) {
	if lexer == nil {
		return previewPlainLines(text), nil
	}
	style := styles.Get("github-dark")
	if style == nil {
		return previewPlainLines(text), nil
	}
	formatter := formatters.Get("terminal16m")

	it, err := lexer.Tokenise(nil, text)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := formatter.Format(&buf, style, it); err != nil {
		return nil, err
	}
	out := buf.String()
	if text == "" {
		return nil, nil
	}
	// The pane shows source lines, not a trailing empty line for the final
	// newline.
	if strings.HasSuffix(text, "\n") {
		out = strings.TrimSuffix(out, "\n")
	}
	lines := strings.Split(out, "\n")
	for i := range lines {
		lines[i] = previewEnsureReset(lines[i])
	}
	return lines, nil
}

// previewPlainLines splits text into lines that each end with a reset.
func previewPlainLines(text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = previewEnsureReset(lines[i])
	}
	return lines
}

// previewEnsureReset guarantees a line does not leak style into whatever
// follows it. Idempotent.
func previewEnsureReset(s string) string {
	if strings.HasSuffix(s, "\x1b[0m") {
		return s
	}
	return s + "\x1b[0m"
}

// expandPreviewTabs advances each tab to the next 4-column stop, which is how
// a source file renders in a 4-space editor.
func expandPreviewTabs(s string) string {
	if !strings.ContainsRune(s, '\t') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	col := 0
	for _, r := range s {
		switch r {
		case '\n':
			b.WriteRune(r)
			col = 0
		case '\t':
			n := 4 - col%4
			b.WriteString(strings.Repeat(" ", n))
			col += n
		default:
			b.WriteRune(r)
			col += lipgloss.Width(string(r))
		}
	}
	return b.String()
}

// previewSize formats a byte count the way the pane header wants it.
func previewSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// previewCache keeps the last previewCacheSize previews keyed by rel path and
// reuses one while the file's modTime and size are unchanged. It evicts the
// least recently used entry when full.
type previewCache struct {
	mu      sync.Mutex
	entries map[string]*previewEntry
	order   []string // least recently used first
}

type previewEntry struct {
	preview filePreview
}

// get returns a cached preview when the file has not changed, otherwise it
// loads and stores a fresh one.
func (c *previewCache) get(root, rel string) (filePreview, error) {
	abs := filepath.Join(root, rel)
	st, err := os.Stat(abs)
	if err != nil {
		return filePreview{}, fmt.Errorf("load preview %s: %w", rel, err)
	}

	c.mu.Lock()
	if e, ok := c.entries[rel]; ok &&
		e.preview.modTime.Equal(st.ModTime()) && e.preview.size == st.Size() {
		p := e.preview
		c.touchLocked(rel)
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()

	p, err := loadPreview(root, rel)
	if err != nil {
		return filePreview{}, err
	}

	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*previewEntry, previewCacheSize)
	}
	c.entries[rel] = &previewEntry{preview: p}
	c.touchLocked(rel)
	for len(c.order) > previewCacheSize {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
	c.mu.Unlock()
	return p, nil
}

// touchLocked marks rel as most recently used.
func (c *previewCache) touchLocked(rel string) {
	for i, k := range c.order {
		if k == rel {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, rel)
}

// renderPreview returns exactly h lines, each exactly w cells wide: a
// right-aligned line-number gutter (cFaint, width of the largest number, then
// "│ " in cBord) and the line content truncated to fit (ANSI-aware). scroll is
// the first line shown; hscroll is the number of columns skipped horizontally.
// Every line is self-contained and ends in a reset. Binary files show a
// centered faint placeholder.
func renderPreview(p filePreview, scroll, hscroll, w, h int) []string {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	if scroll < 0 {
		scroll = 0
	}
	if hscroll < 0 {
		hscroll = 0
	}

	if p.binary {
		return previewNotice(previewBinaryNote, w, h)
	}

	gw := len(strconv.Itoa(len(p.lines)))
	if gw < 1 {
		gw = 1
	}
	gutterW := gw + 2 // number column plus "│ "
	contentW := w - gutterW

	gutterStyle := lipgloss.NewStyle().Foreground(cBord)
	out := make([]string, h)
	for i := 0; i < h; i++ {
		idx := scroll + i
		if idx < 0 || idx >= len(p.lines) {
			out[i] = previewLine("", w)
			continue
		}
		num := strconv.Itoa(idx + 1)
		gutter := sFaint.Render(fmt.Sprintf("%*s", gw, num)) + gutterStyle.Render("│ ")
		content := ""
		if contentW > 0 {
			content = p.lines[idx]
			if hscroll > 0 {
				content = ansi.Cut(content, hscroll, hscroll+contentW+1)
			}
			content = ansi.Truncate(content, contentW, "…")
			content = previewEnsureReset(content)
		}
		line := gutter + content
		if lipgloss.Width(line) > w {
			line = ansi.Truncate(line, w, "")
		}
		out[i] = previewLine(line, w)
	}
	return out
}

// previewLine pads line to w cells and terminates it with a reset, so callers
// can safely cut or concatenate lines.
func previewLine(line string, w int) string {
	if lipgloss.Width(line) > w {
		line = ansi.Truncate(line, w, "")
	}
	line = padTo(line, w)
	return previewEnsureReset(line)
}

// previewNotice centers msg horizontally and vertically in a w×h block of
// faint, reset-terminated lines.
func previewNotice(msg string, w, h int) []string {
	style := lipgloss.NewStyle().Foreground(cFaint)
	text := style.Render(msg)
	text = ansi.Truncate(text, w, "…")
	tw := lipgloss.Width(text)
	left := (w - tw) / 2
	right := w - tw - left
	if left < 0 {
		left = 0
	}
	if right < 0 {
		right = 0
	}
	row := strings.Repeat(" ", left) + text + strings.Repeat(" ", right)
	mid := h / 2
	out := make([]string, h)
	for i := range out {
		if i == mid {
			out[i] = previewLine(row, w)
		} else {
			out[i] = previewLine("", w)
		}
	}
	return out
}
