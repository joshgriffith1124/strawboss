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

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/x/ansi"
	"github.com/ionut-t/goeditor"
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

	w, h int // last size handed to the editor (view calls SetSize on change)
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
// keys: bracketed paste would otherwise be dropped.
func (e *editorPane) update(msg tea.Msg) tea.Cmd {
	if paste, ok := msg.(tea.PasteMsg); ok {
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
// to its size, so this is a defensive clip/pad for degenerate widths.
func (e *editorPane) view(w, h int) string {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	if w != e.w || h != e.h {
		e.w, e.h = w, h
		e.ed.SetSize(w, h)
	}
	src := strings.Split(e.ed.View(), "\n")
	out := make([]string, h)
	for i := 0; i < h; i++ {
		ln := ""
		if i < len(src) {
			ln = src[i]
		}
		ln = ansi.Truncate(ln, w, "")
		out[i] = padTo(ln, w)
	}
	return strings.Join(out, "\n")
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
