package textutil

import (
	"testing"
	"unicode/utf8"
)

func TestTrunc(t *testing.T) {
	tests := []struct {
		name     string
		s        string
		maxBytes int
		want     string
	}{
		{name: "short unchanged", s: "hello", maxBytes: 10, want: "hello"},
		{name: "exact length unchanged", s: "hello", maxBytes: 5, want: "hello"},
		{name: "ascii cut", s: "hello world", maxBytes: 5, want: "hello…"},
		{name: "mid rune cut", s: "héllo", maxBytes: 2, want: "h…"},
		{name: "mid rune cut keeps rune boundary", s: "a😀b", maxBytes: 3, want: "a…"},
		{name: "four byte emoji exact", s: "😀😀", maxBytes: 4, want: "😀…"},
		{name: "four byte emoji mid rune", s: "😀😀", maxBytes: 5, want: "😀…"},
		{name: "zero budget", s: "héllo", maxBytes: 0, want: "…"},
		{name: "zero budget empty string", s: "", maxBytes: 0, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Trunc(tt.s, tt.maxBytes)
			if got != tt.want {
				t.Errorf("Trunc(%q, %d) = %q, want %q", tt.s, tt.maxBytes, got, tt.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("Trunc(%q, %d) = %q is not valid UTF-8", tt.s, tt.maxBytes, got)
			}
		})
	}
}
