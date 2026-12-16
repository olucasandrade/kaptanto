// Package tui implements the interactive terminal control plane (`kaptanto
// tui` / `kaptanto top` in a terminal). It talks to the live admin HTTP API.
package tui

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"time"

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
	input := make(chan rune)
	go func() {
		defer close(input)
		br := bufio.NewReader(r)
		for {
			r, _, err := br.ReadRune()
			if err != nil {
				return
			}
			input <- r
			if r == 3 {
				return
			}
		}
	}()
	go func() {
		defer close(ch)
		for b := range input {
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
				k, extra := decodeEscape(input)
				ch <- k
				if extra != 0 {
					ch <- Key{Kind: "rune", Rune: extra}
				}
			default:
				if b >= 32 {
					ch <- Key{Kind: "rune", Rune: b}
				}
			}
		}
	}()
	return ch
}

func decodeEscape(input <-chan rune) (Key, rune) {
	esc := Key{Kind: "escape"}
	timer := time.NewTimer(45 * time.Millisecond)
	defer timer.Stop()
	select {
	case b := <-input:
		if b != '[' && b != 'O' {
			return esc, b
		}
	case <-timer.C:
		return esc, 0
	}
	var prefix string
	for {
		select {
		case b, ok := <-input:
			if !ok {
				return esc, 0
			}
			if b >= '0' && b <= '9' || b == ';' {
				prefix += string(b)
				continue
			}
			kind := map[rune]string{'A': "up", 'B': "down", 'C': "right", 'D': "left", 'Z': "backtab"}[b]
			if b == '~' {
				kind = map[string]string{"5": "pageup", "6": "pagedown"}[prefix]
			}
			return Key{Kind: kind}, 0
		case <-timer.C:
			return esc, 0
		}
	}
}

// Terminal manages raw mode + alternate screen.
type Terminal struct {
	in       *os.File
	out      io.Writer
	oldState *term.State
	width    int
	height   int
	last     []string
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
