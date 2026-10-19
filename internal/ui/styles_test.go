package ui

import (
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
)

// TestTruncPlain pins truncPlain's display-width contract: ANSI sequences
// stripped, control characters replaced with spaces, and truncation measured
// in terminal cells (not bytes) so 1-cell multi-byte runes survive and wide
// CJK runes never overrun the budget. The trailing "…" is itself one cell.
func TestTruncPlain(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		// ASCII: fitting, exactly at budget, and cut with an ellipsis that
		// fills the last cell (n cells total).
		{"ascii fits", "abc", 5, "abc"},
		{"ascii exactly n cells", "abcde", 5, "abcde"},
		{"ascii cut to n cells", "abcdefgh", 5, "abcd…"},

		// Multi-byte but one cell wide: byte length exceeds n, cell width
		// does not, so nothing must be cut.
		{"accented one-cell runes fit", "ééééé", 5, "ééééé"},
		{"ellipsis runes fit", "……", 4, "……"},
		{"at signs fit", "@@@@", 4, "@@@@"},
		{"accented two runes fit in two cells", "éé", 2, "éé"},

		// Truncation inside multi-byte sequences must not split a rune.
		{"multibyte cut keeps valid utf8", "日本語テキスト", 5, "日本…"},
		{"wide cjk width bounded", "日本語テキスト", 8, "日本語…"},
		{"wide cjk odd budget", "日本語テキスト", 4, "日…"},

		// ANSI escapes are stripped before measuring/truncating.
		{"ansi stripped", "\x1b[31mred\x1b[0m", 3, "red"},
		{"ansi stripped then cut", "\x1b[31mred\x1b[0m", 2, "r…"},

		// Control characters can't shred the layout; they become spaces.
		{"control chars become spaces", "a\nb\tc", 10, "a b c"},

		// Degenerate widths collapse to a lone ellipsis.
		{"n=1 returns ellipsis", "hello", 1, "…"},
		{"n=0 returns ellipsis", "hello", 0, "…"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncPlain(tt.in, tt.n)
			t.Logf("truncPlain(%q, %d) = %q (width %d)", tt.in, tt.n, got, lipgloss.Width(got))

			if !utf8.ValidString(got) {
				t.Fatalf("result %q is not valid UTF-8", got)
			}
			if got != tt.want {
				t.Errorf("truncPlain(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
			}
			if w := lipgloss.Width(got); w > max(tt.n, 1) {
				t.Errorf("result %q is %d cells wide, want <= max(n,1) = %d", got, w, max(tt.n, 1))
			}
		})
	}
}
