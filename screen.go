package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// Screen draws full-screen text the way Barnard does: only lines that changed
// are sent, and the real terminal cursor sits on the selected line, which is
// what a screen reader follows.
type Screen struct {
	prev    []string
	curRow  int
	curCol  int
	lastW   int
	lastH   int
	started bool
}

func (s *Screen) Size() (rows, cols int) {
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, 1, syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if e != 0 || ws.Row == 0 || ws.Col == 0 {
		return 24, 80
	}
	return int(ws.Row), int(ws.Col)
}

func (s *Screen) Open() {
	// Alternate screen, and no wrapping so a long line cannot scroll anything.
	os.Stdout.WriteString("\x1b[?1049h\x1b[?7l\x1b[2J\x1b[?25h")
	s.started = true
	s.Invalidate()
}

func (s *Screen) Close() {
	if s.started {
		os.Stdout.WriteString("\x1b[?7h\x1b[?1049l\x1b[?25h")
		s.started = false
	}
}

// Invalidate makes the next Draw repaint everything.
func (s *Screen) Invalidate() {
	s.prev = nil
	s.curRow = -1
}

func clean(s string, cols int) string {
	r := []rune(s)
	for i, c := range r {
		if c < 0x20 || c == 0x7f {
			r[i] = ' '
		}
	}
	if len(r) > cols {
		r = r[:cols]
	}
	return string(r)
}

// Draw shows lines and puts the cursor on the given row.
func (s *Screen) Draw(lines []string, row, col int) {
	rows, cols := s.Size()
	if rows != s.lastH || cols != s.lastW || s.prev == nil {
		s.lastH, s.lastW = rows, cols
		s.prev = make([]string, rows)
		os.Stdout.WriteString("\x1b[2J")
		for i := range s.prev {
			s.prev[i] = "\x00"
		}
	}
	var b strings.Builder
	for i := 0; i < rows; i++ {
		l := ""
		if i < len(lines) {
			l = clean(lines[i], cols)
		}
		if l != s.prev[i] {
			fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[K", i+1, l)
			s.prev[i] = l
		}
	}
	if b.Len() > 0 || row != s.curRow || col != s.curCol {
		fmt.Fprintf(&b, "\x1b[%d;%dH", row+1, col+1)
		s.curRow, s.curCol = row, col
		os.Stdout.WriteString(b.String())
	}
}

// PromptLine puts a question on the bottom row for typed input.
func (s *Screen) PromptLine(q string) {
	rows, _ := s.Size()
	fmt.Fprintf(os.Stdout, "\x1b[?7h\x1b[%d;1H\x1b[K%s ", rows, q)
}

// EndPrompt goes back to normal drawing after typed input.
func (s *Screen) EndPrompt() {
	os.Stdout.WriteString("\x1b[?7l")
	s.Invalidate()
}
