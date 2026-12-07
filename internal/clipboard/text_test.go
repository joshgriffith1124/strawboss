package clipboard

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestCleanPowershellText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "trailing crlf stripped", in: "hello\r\n", want: "hello"},
		{name: "embedded crlf pairs normalised", in: "a\r\nb\r\nc", want: "a\nb\nc"},
		{name: "trailing crlf after embedded pairs", in: "a\r\nb\r\n", want: "a\nb"},
		{name: "only the crlf powershell adds", in: "\r\n", want: ""},
		{name: "blank line plus trailing crlf", in: "text\r\n\r\n", want: "text\n"},
		{name: "plain text untouched", in: "hello", want: "hello"},
		{name: "lone lf kept", in: "a\n", want: "a\n"},
		{name: "lone cr kept", in: "a\r", want: "a\r"},
		{name: "mixed lf and crlf", in: "x\ny\r\n", want: "x\ny"},
		{name: "empty input", in: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanPowershellText([]byte(tc.in)); got != tc.want {
				t.Fatalf("cleanPowershellText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestReadText(t *testing.T) {
	tests := []struct {
		name      string
		goos      string
		wsl       bool
		env       map[string]string
		tools     map[string]bool // tool names that lookPath resolves
		runStub   func(name string, args []string) ([]byte, error)
		want      string
		wantErr   string // substring that must appear in the error; "" means success expected
		wantCalls []call
	}{
		{
			name:  "darwin uses pbpaste",
			goos:  "darwin",
			tools: map[string]bool{},
			runStub: func(name string, args []string) ([]byte, error) {
				return []byte("hello from pbpaste"), nil
			},
			want: "hello from pbpaste",
			wantCalls: []call{
				{name: "pbpaste"},
			},
		},
		{
			name:  "darwin pbpaste failure is wrapped",
			goos:  "darwin",
			tools: map[string]bool{},
			runStub: func(name string, args []string) ([]byte, error) {
				return nil, fmt.Errorf("pbpaste: not found")
			},
			wantErr: "clipboard: darwin:",
		},
		{
			name:  "wsl Get-Clipboard -Raw with crlf output",
			goos:  "linux",
			wsl:   true,
			tools: map[string]bool{"powershell.exe": true},
			runStub: func(name string, args []string) ([]byte, error) {
				if name != "powershell.exe" {
					return nil, fmt.Errorf("unexpected command %q", name)
				}
				return []byte("hello\r\nworld\r\n"), nil
			},
			want: "hello\nworld",
			wantCalls: []call{
				{name: "powershell.exe", args: []string{"-NoProfile", "-Command", "Get-Clipboard", "-Raw"}},
			},
		},
		{
			name:  "wsl empty clipboard is empty text",
			goos:  "linux",
			wsl:   true,
			tools: map[string]bool{"powershell.exe": true},
			runStub: func(name string, args []string) ([]byte, error) {
				return []byte("\r\n"), nil
			},
			want: "",
		},
		{
			name:  "wsl powershell failure is wrapped",
			goos:  "linux",
			wsl:   true,
			tools: map[string]bool{"powershell.exe": true},
			runStub: func(name string, args []string) ([]byte, error) {
				return nil, fmt.Errorf("powershell.exe: execution error")
			},
			wantErr: "clipboard: wsl:",
		},
		{
			name:  "wayland uses wl-paste --no-newline",
			goos:  "linux",
			env:   map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
			tools: map[string]bool{"wl-paste": true},
			runStub: func(name string, args []string) ([]byte, error) {
				if name != "wl-paste" {
					return nil, fmt.Errorf("unexpected command %q", name)
				}
				return []byte("wayland text\nstill here"), nil
			},
			want: "wayland text\nstill here",
			wantCalls: []call{
				{name: "wl-paste", args: []string{"--no-newline"}},
			},
		},
		{
			name:  "wayland wl-paste failure is wrapped",
			goos:  "linux",
			env:   map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
			tools: map[string]bool{"wl-paste": true},
			runStub: func(name string, args []string) ([]byte, error) {
				return nil, fmt.Errorf("wl-paste: exit status 1")
			},
			wantErr: "clipboard: wayland:",
		},
		{
			name:  "xclip when WAYLAND_DISPLAY is empty",
			goos:  "linux",
			env:   map[string]string{"WAYLAND_DISPLAY": ""},
			tools: map[string]bool{"xclip": true},
			runStub: func(name string, args []string) ([]byte, error) {
				if name != "xclip" {
					return nil, fmt.Errorf("unexpected command %q", name)
				}
				return []byte("x11 text"), nil
			},
			want: "x11 text",
			wantCalls: []call{
				{name: "xclip", args: []string{"-selection", "clipboard", "-o"}},
			},
		},
		{
			name:    "no text-capable tool found",
			goos:    "linux",
			env:     map[string]string{"WAYLAND_DISPLAY": ""},
			tools:   map[string]bool{},
			wantErr: "no text-capable clipboard tool found (install wl-clipboard or xclip)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			origRun, origLookPath, origGOOS, origIsWSL := run, lookPath, goos, isWSL
			t.Cleanup(func() {
				run, lookPath, goos, isWSL = origRun, origLookPath, origGOOS, origIsWSL
			})

			var calls []call
			run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				calls = append(calls, call{name: name, args: args})
				if tc.runStub == nil {
					return nil, fmt.Errorf("unexpected command %q", name)
				}
				return tc.runStub(name, args)
			}
			lookPath = func(name string) (string, error) {
				if tc.tools[name] {
					return "/usr/bin/" + name, nil
				}
				return "", fmt.Errorf("exec: %q not found in PATH", name)
			}
			goos = tc.goos
			isWSL = func() bool { return tc.wsl }

			got, err := ReadText(context.Background())

			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("ReadText() = %q, want error containing %q", got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ReadText() error = %q, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadText() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("ReadText() = %q, want %q", got, tc.want)
			}
			for _, wantCall := range tc.wantCalls {
				found := false
				for _, c := range calls {
					if c.name == wantCall.name && equalArgs(c.args, wantCall.args) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("wanted call %q %v; got calls: %+v", wantCall.name, wantCall.args, calls)
				}
			}
		})
	}
}

// equalArgs compares two arg slices, treating nil and empty as equal.
func equalArgs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
