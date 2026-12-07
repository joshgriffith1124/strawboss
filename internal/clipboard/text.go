package clipboard

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// ReadText returns the system clipboard as plain text: pbpaste on macOS;
// on WSL powershell.exe -NoProfile -Command Get-Clipboard -Raw (strip the
// trailing CRLF powershell adds, convert \r\n to \n); otherwise
// wl-paste --no-newline (Wayland) or xclip -selection clipboard -o (X11).
func ReadText(ctx context.Context) (string, error) {
	var fetch func(context.Context) (string, error)
	switch {
	case goos == "darwin":
		fetch = readDarwinText
	case isWSL() && have("powershell.exe"):
		fetch = readWSLText
	case os.Getenv("WAYLAND_DISPLAY") != "" && have("wl-paste"):
		fetch = readWlPasteText
	case have("xclip"):
		fetch = readXClipText
	default:
		return "", fmt.Errorf("clipboard: no text-capable clipboard tool found (install wl-clipboard or xclip)")
	}
	return fetch(ctx)
}

// readDarwinText uses pbpaste.
func readDarwinText(ctx context.Context) (string, error) {
	out, err := run(ctx, "pbpaste")
	if err != nil {
		return "", fmt.Errorf("clipboard: darwin: %w", err)
	}
	return string(out), nil
}

// readWSLText grabs the text from the Windows clipboard via PowerShell.
func readWSLText(ctx context.Context) (string, error) {
	out, err := run(ctx, "powershell.exe", "-NoProfile", "-Command", "Get-Clipboard", "-Raw")
	if err != nil {
		return "", fmt.Errorf("clipboard: wsl: %w", err)
	}
	return cleanPowershellText(out), nil
}

// cleanPowershellText strips the trailing CRLF powershell.exe appends to its
// output, then normalises the remaining CRLF pairs to LF.
func cleanPowershellText(out []byte) string {
	s := strings.TrimSuffix(string(out), "\r\n")
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// readWlPasteText reads via wl-paste on Wayland.
func readWlPasteText(ctx context.Context) (string, error) {
	out, err := run(ctx, "wl-paste", "--no-newline")
	if err != nil {
		return "", fmt.Errorf("clipboard: wayland: %w", err)
	}
	return string(out), nil
}

// readXClipText reads via xclip on X11.
func readXClipText(ctx context.Context) (string, error) {
	out, err := run(ctx, "xclip", "-selection", "clipboard", "-o")
	if err != nil {
		return "", fmt.Errorf("clipboard: x11: %w", err)
	}
	return string(out), nil
}
