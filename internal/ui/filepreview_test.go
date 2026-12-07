package ui

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
)

var previewColourSeq = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// previewPlainForTest strips ANSI sequences so tests can compare visible text.
func previewPlainForTest(s string) string { return ansiSeq.ReplaceAllString(s, "") }

// previewHasColour reports whether s contains an SGR sequence other than a
// bare reset.
func previewHasColour(s string) bool {
	for _, seq := range previewColourSeq.FindAllString(s, -1) {
		if seq != "\x1b[0m" {
			return true
		}
	}
	return false
}

func TestLoadPreviewGo(t *testing.T) {
	dir := t.TempDir()
	src := "package main\n\n/* multi\n   line comment */\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := loadPreview(dir, "main.go")
	if err != nil {
		t.Fatalf("loadPreview: %v", err)
	}
	if p.binary {
		t.Fatal("Go source reported as binary")
	}
	if p.lang != "Go" {
		t.Fatalf("lang = %q, want Go", p.lang)
	}
	if !strings.Contains(p.info, "Go") {
		t.Fatalf("info = %q, want it to mention Go", p.info)
	}
	if !strings.Contains(p.info, "7 lines") {
		t.Fatalf("info = %q, want 7 lines", p.info)
	}
	want := []string{
		"package main",
		"",
		"/* multi",
		"   line comment */",
		"func main() {",
		"    fmt.Println(\"hi\")",
		"}",
	}
	if len(p.lines) != len(want) {
		t.Fatalf("got %d lines, want %d", len(p.lines), len(want))
	}
	coloured := false
	for i, line := range p.lines {
		if got := previewPlainForTest(line); got != want[i] {
			t.Fatalf("line %d = %q, want %q", i, got, want[i])
		}
		if !strings.HasSuffix(line, "\x1b[0m") {
			t.Fatalf("line %d does not end in reset: %q", i, line)
		}
		if previewHasColour(line) {
			coloured = true
		}
	}
	if !coloured {
		t.Fatal("no ANSI colour sequence in highlighted Go file")
	}
	// A multi-line block comment must keep its colour on every line, not
	// just the line where the token opened.
	if !previewHasColour(p.lines[3]) {
		t.Fatalf("block-comment continuation lost its colour: %q", p.lines[3])
	}
}

func TestLoadPreviewBinary(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"nul byte", []byte("plain text\x00and more")},
		{"nul late in sniff window", append(bytes.Repeat([]byte("a"), previewSniffBytes-1), 0)},
		{"invalid utf8", []byte{0xff, 0xfe, 'a', '\n'}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "blob.bin"), tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			p, err := loadPreview(dir, "blob.bin")
			if err != nil {
				t.Fatalf("loadPreview: %v", err)
			}
			if !p.binary {
				t.Fatal("binary = false, want true")
			}
			if len(p.lines) != 0 {
				t.Fatalf("binary preview has %d lines, want 0", len(p.lines))
			}
			if !strings.Contains(p.info, "binary") {
				t.Fatalf("info = %q, want it to mention binary", p.info)
			}
		})
	}
}

func TestLoadPreviewTruncated(t *testing.T) {
	dir := t.TempDir()
	big := bytes.Repeat([]byte("a"), previewMaxBytes+137)
	if err := os.WriteFile(filepath.Join(dir, "big.unknown"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := loadPreview(dir, "big.unknown")
	if err != nil {
		t.Fatalf("loadPreview: %v", err)
	}
	if p.binary {
		t.Fatal("text file reported as binary")
	}
	if p.size != int64(len(big)) {
		t.Fatalf("size = %d, want %d", p.size, len(big))
	}
	if !strings.Contains(p.info, "(truncated)") {
		t.Fatalf("info = %q, want (truncated)", p.info)
	}
	if len(p.lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(p.lines))
	}
	if got := previewPlainForTest(p.lines[0]); got != strings.Repeat("a", previewMaxBytes) {
		t.Fatalf("preview read %d bytes, want %d", len(got), previewMaxBytes)
	}
}

func TestPreviewCache(t *testing.T) {
	t.Run("hit on unchanged modtime and size", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a.txt")
		if err := os.WriteFile(path, []byte("aaa\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		var c previewCache
		if _, err := c.get(dir, "a.txt"); err != nil {
			t.Fatal(err)
		}
		// Same size, same modTime: the cached preview must be reused.
		if err := os.WriteFile(path, []byte("bbb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
		p, err := c.get(dir, "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if got := previewPlainForTest(p.lines[0]); got != "aaa" {
			t.Fatalf("cache hit content = %q, want aaa", got)
		}
		if len(c.entries) != 1 {
			t.Fatalf("cache has %d entries, want 1", len(c.entries))
		}
	})

	t.Run("reload on changed modtime", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a.txt")
		if err := os.WriteFile(path, []byte("aaa\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		var c previewCache
		if _, err := c.get(dir, "a.txt"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("bbb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		later := st.ModTime().Add(time.Second)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
		p, err := c.get(dir, "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if got := previewPlainForTest(p.lines[0]); got != "bbb" {
			t.Fatalf("reloaded content = %q, want bbb", got)
		}
	})

	t.Run("reload on changed size", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a.txt")
		if err := os.WriteFile(path, []byte("aaa\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		var c previewCache
		if _, err := c.get(dir, "a.txt"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("bbbb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Hold modTime constant so only the size can trigger the reload.
		if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
		p, err := c.get(dir, "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if got := previewPlainForTest(p.lines[0]); got != "bbbb" {
			t.Fatalf("reloaded content = %q, want bbbb", got)
		}
	})

	t.Run("evicts least recently used past 16", func(t *testing.T) {
		dir := t.TempDir()
		var c previewCache
		for i := 0; i < previewCacheSize+2; i++ {
			name := fmt.Sprintf("f%02d.txt", i)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := c.get(dir, name); err != nil {
				t.Fatal(err)
			}
		}
		if len(c.entries) != previewCacheSize {
			t.Fatalf("cache has %d entries, want %d", len(c.entries), previewCacheSize)
		}
		if _, ok := c.entries["f00.txt"]; ok {
			t.Fatal("oldest entry was not evicted")
		}
		if _, ok := c.entries["f16.txt"]; !ok {
			t.Fatal("newest entry is missing")
		}
		// Re-reading the oldest surviving entry should keep it alive.
		if _, err := c.get(dir, "f02.txt"); err != nil { // already evicted? f02 is oldest survivor
			t.Fatal(err)
		}
		if _, err := c.get(dir, "f03.txt"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRenderPreview(t *testing.T) {
	colour := func(s string) string { return "\x1b[38;2;255;0;0m" + s + "\x1b[0m" }
	four := filePreview{lines: []string{
		colour("first line"),
		colour("second line"),
		colour("third line"),
		colour("fourth line"),
	}}

	many := filePreview{lines: make([]string, 12)}
	for i := range many.lines {
		many.lines[i] = colour(fmt.Sprintf("line %d", i+1))
	}

	cases := []struct {
		name         string
		preview      filePreview
		scroll       int
		hscroll      int
		w, h         int
		wantContains []string
		wantAbsent   []string
		wantColour   bool
	}{
		{
			name:         "gutter numbers and scroll",
			preview:      four,
			scroll:       1,
			w:            31,
			h:            3,
			wantContains: []string{"2│ second line", "3│ third line", "4│ fourth line"},
			wantAbsent:   []string{"first line"},
			wantColour:   true,
		},
		{
			name:         "gutter width from largest number",
			preview:      many,
			w:            31,
			h:            2,
			wantContains: []string{" 1│ line 1", " 2│ line 2"},
			wantColour:   true,
		},
		{
			name:         "horizontal scroll",
			preview:      filePreview{lines: []string{"abcdefghijklmnopqrstuvwxyz"}},
			hscroll:      10,
			w:            20,
			h:            2,
			wantContains: []string{"klmnopqrstuvwxyz"},
			wantAbsent:   []string{"abcdefghij"},
		},
		{
			name:         "truncation adds ellipsis and keeps colour",
			preview:      filePreview{lines: []string{colour(strings.Repeat("x", 60))}},
			w:            20,
			h:            1,
			wantContains: []string{"…"},
			wantColour:   true,
		},
		{
			name:         "binary placeholder",
			preview:      filePreview{binary: true},
			w:            30,
			h:            3,
			wantContains: []string{previewBinaryNote},
		},
		{
			name:       "empty preview",
			preview:    filePreview{},
			w:          12,
			h:          2,
			wantAbsent: []string{"first", "binary"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderPreview(tc.preview, tc.scroll, tc.hscroll, tc.w, tc.h)
			if len(got) != tc.h {
				t.Fatalf("got %d lines, want %d", len(got), tc.h)
			}
			for i, line := range got {
				if width := lipgloss.Width(line); width != tc.w {
					t.Fatalf("line %d width = %d, want %d: %q", i, width, tc.w, previewPlainForTest(line))
				}
				if !strings.HasSuffix(line, "\x1b[0m") {
					t.Fatalf("line %d does not end in reset: %q", i, line)
				}
			}
			all := previewPlainForTest(strings.Join(got, "\n"))
			for _, want := range tc.wantContains {
				if !strings.Contains(all, want) {
					t.Fatalf("output missing %q:\n%s", want, all)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(all, absent) {
					t.Fatalf("output unexpectedly contains %q:\n%s", absent, all)
				}
			}
			if tc.wantColour && !strings.Contains(strings.Join(got, "\n"), "\x1b[38;2;") {
				t.Fatalf("output lost ANSI colour: %q", got)
			}
		})
	}
}
