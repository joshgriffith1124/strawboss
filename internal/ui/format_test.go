package ui

import "testing"

// TestFormatTokens pins formatTokens' three display modes: plain counts
// under 1k, one-decimal thousands ("1.5k"), and two-decimal millions
// ("2.35M"). Negative values never reach the k/M branches and stay plain.
func TestFormatTokens(t *testing.T) {
	tests := []struct {
		name string
		n    int
		want string
	}{
		{"zero", 0, "0"},
		{"below thousand", 999, "999"},
		{"exactly thousand", 1_000, "1.0k"},
		{"thousand and a half", 1_500, "1.5k"},
		{"just under million rounds to 1000.0k", 999_999, "1000.0k"},
		{"exactly million", 1_000_000, "1.00M"},
		{"multi-million rounds to 2dp", 2_345_678, "2.35M"},
		{"negative stays plain", -1_234, "-1234"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatTokens(tt.n); got != tt.want {
				t.Errorf("formatTokens(%d) = %q, want %q", tt.n, got, tt.want)
			}
		})
	}
}
