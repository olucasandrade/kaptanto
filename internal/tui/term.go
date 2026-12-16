// Package tui implements the interactive terminal control plane (`kaptanto
// tui` / `kaptanto top` in a terminal). It talks to the live admin HTTP API.
package tui

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// Key is one decoded terminal keypress.
type Key struct {
	Kind string // rune, enter, tab, backtab, up, down, left, right, backspace, escape, ctrl-c, ctrl-s, ctrl-a, ctrl-r
	Rune rune
}

// StartKeys reads raw keypresses from r and emits decoded keys.
func StartKeys(r io.Reader) <-chan Key {
	ch := make(chan Key, 64)
	go func() {
		defer close(ch)
		br := bufio.NewReader(r)
		for {
			b, err := br.ReadByte()
			if err != nil {
				return
			}
			switch b {
			case 3:
				ch <- Key{Kind: "ctrl-c"}
				return
			case 13, 10:
				ch <- Key{Kind: "enter"}
			case 9:
				ch <- Key{Kind: "tab"}
			case 127, 8:
				ch <- Key{Kind: "backspace"}
			case 19:
				ch <- Key{Kind: "ctrl-s"}
			case 1:
				ch <- Key{Kind: "ctrl-a"}
			case 18:
				ch <- Key{Kind: "ctrl-r"}
			case 27:
				ch <- decodeEscape(br)
			default:
				if b >= 32 {
					ch <- Key{Kind: "rune", Rune: rune(b)}
				}
			}
		}
	}()
	return ch
}

func decodeEscape(br *bufio.Reader) Key {
	b1, err := br.ReadByte()
	if err != nil {
		return Key{Kind: "escape"}
	}
	if b1 != '[' && b1 != 'O' {
		return Key{Kind: "escape"}
	}
	b2, err := br.ReadByte()
	if err != nil {
		return Key{Kind: "escape"}
	}
	switch b2 {
	case 'A':
		return Key{Kind: "up"}
	case 'B':
		return Key{Kind: "down"}
	case 'C':
		return Key{Kind: "right"}
	case 'D':
		return Key{Kind: "left"}
	case 'Z':
		return Key{Kind: "backtab"}
	default:
		return Key{Kind: "escape"}
	}
}

// Terminal manages raw mode + alternate screen.
type Terminal struct {
	in       *os.File
	out      io.Writer
	oldState *term.State
	width    int
	height   int
}

// Open switches stdin to raw mode and enters the alternate screen.
func Open(out io.Writer) (*Terminal, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, fmt.Errorf("not a terminal (use --once/--json or pipe output)")
	}
	st, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	w, h, err := term.GetSize(fd)
	if err != nil || w <= 0 || h <= 0 {
		w, h = 100, 30
	}
	t := &Terminal{in: os.Stdin, out: out, oldState: st, width: w, height: h}
	_, _ = io.WriteString(out, "\x1b[?1049h\x1b[?25l\x1b[2J\x1b[H")
	return t, nil
}

// Close restores the terminal.
func (t *Terminal) Close() {
	if t.oldState != nil {
		_ = term.Restore(int(t.in.Fd()), t.oldState)
	}
	_, _ = io.WriteString(t.out, "\x1b[?25h\x1b[?1049l")
}

// Size returns current terminal dimensions.
func (t *Terminal) Size() (int, int) {
	if w, h, err := term.GetSize(int(t.in.Fd())); err == nil && w > 0 && h > 0 {
		t.width, t.height = w, h
	}
	return t.width, t.height
}

// Render paints lines without scrolling the terminal.
func (t *Terminal) Render(lines []string) {
	w, h := t.Size()
	var b strings.Builder
	b.WriteString("\x1b[H")
	for i := 0; i < h; i++ {
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		r := []rune(strings.ReplaceAll(line, "\t", "    "))
		if len(r) > w {
			r = r[:w]
		}
		b.WriteString(string(r))
		b.WriteString("\x1b[K")
		if i < h-1 {
			b.WriteString("\r\n")
		}
	}
	b.WriteString("\x1b[0J")
	_, _ = io.WriteString(t.out, b.String())
}
