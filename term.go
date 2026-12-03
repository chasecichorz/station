package main

import (
	"bytes"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const stdinFd = 0

type Term struct {
	orig syscall.Termios
}

func tcget(t *syscall.Termios) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, stdinFd, syscall.TCGETS, uintptr(unsafe.Pointer(t)))
	if e != 0 {
		return e
	}
	return nil
}

func tcset(t *syscall.Termios) {
	syscall.Syscall(syscall.SYS_IOCTL, stdinFd, syscall.TCSETS, uintptr(unsafe.Pointer(t)))
}

func NewTerm() (*Term, error) {
	t := &Term{}
	if err := tcget(&t.orig); err != nil {
		return nil, err
	}
	return t, nil
}

// Raw delivers every key at once. Ctrl+C is switched off so a stray press
// cannot take the station off the air.
func (t *Term) Raw() {
	r := t.orig
	r.Lflag &^= syscall.ICANON | syscall.ECHO | syscall.ISIG | syscall.IEXTEN
	r.Iflag &^= syscall.IXON
	r.Cc[syscall.VMIN] = 1
	r.Cc[syscall.VTIME] = 0
	tcset(&r)
}

// Line uses the terminal's own line editing for typed answers, which screen
// readers already handle well.
func (t *Term) Line() {
	r := t.orig
	r.Lflag |= syscall.ICANON | syscall.ECHO
	r.Lflag &^= syscall.ISIG
	tcset(&r)
}

// Secret is Line without showing what is typed, for passwords. A screen
// reader then has nothing to read back.
func (t *Term) Secret() {
	r := t.orig
	r.Lflag |= syscall.ICANON
	r.Lflag &^= syscall.ISIG | syscall.ECHO
	tcset(&r)
}

func (t *Term) Restore() { tcset(&t.orig) }

// escWait is how long to wait for the rest of a key that arrived cut in two.
const escWait = 50 * time.Millisecond

// inputReady waits up to d for more input on the terminal.
func inputReady(d time.Duration) bool {
	var fds syscall.FdSet
	fds.Bits[0] = 1 << stdinFd
	tv := syscall.NsecToTimeval(d.Nanoseconds())
	n, err := syscall.Select(stdinFd+1, &fds, nil, nil, &tv)
	return err == nil && n > 0
}

// readInput sends each chunk read from the terminal. An empty chunk is an
// empty read, which is what Ctrl+D gives at a typed question. A nil chunk
// means the terminal has gone.
func readInput(ch chan<- []byte) {
	buf := make([]byte, 4096)
	empty := 0
	var held []byte
	for {
		n, err := syscall.Read(stdinFd, buf)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || n < 0 {
			ch <- nil
			return
		}
		if n == 0 {
			// One empty read is Ctrl+D. A closed terminal gives them
			// without end, so several in a row mean it has gone.
			if empty++; empty >= 3 {
				ch <- nil
				return
			}
			ch <- []byte{}
			continue
		}
		empty = 0
		c := append(held, buf[:n]...)
		held = nil
		// An arrow or function key is several bytes. Over a slow link they
		// can arrive in two reads; without waiting, the first part would be
		// taken for Escape and the rest for other keys.
		if incompleteEscape(c) && inputReady(escWait) {
			held = c
			continue
		}
		ch <- c
	}
}

// incompleteEscape reports whether b ends part-way through a key's escape
// sequence, so the rest may still be on its way.
func incompleteEscape(b []byte) bool {
	i := bytes.LastIndexByte(b, 0x1b)
	if i < 0 {
		return false
	}
	rest := b[i+1:]
	switch {
	case len(rest) == 0:
		return true // Escape alone, or the start of a longer key.
	case rest[0] == 'O':
		return len(rest) == 1
	case rest[0] != '[':
		return false
	}
	rest = rest[1:]
	if len(rest) > 0 && rest[0] == '[' {
		return len(rest) == 1 // Linux console F1 to F5: one more letter follows.
	}
	for _, c := range rest {
		if c < 0x30 || c > 0x3f {
			return false // The final letter is here.
		}
	}
	return true
}

var csiFinal = map[byte]string{'A': "up", 'B': "down", 'C': "right", 'D': "left",
	'H': "home", 'F': "end", 'Z': "shifttab", 'P': "f1", 'Q': "f2", 'R': "f3", 'S': "f4"}

var tildeKeys = map[int]string{1: "home", 2: "insert", 3: "delete", 4: "end",
	5: "pageup", 6: "pagedown", 7: "home", 8: "end",
	11: "f1", 12: "f2", 13: "f3", 14: "f4", 15: "f5",
	17: "f6", 18: "f7", 19: "f8", 20: "f9", 21: "f10", 23: "f11", 24: "f12",
	25: "f13", 26: "f14", 28: "f15", 29: "f16", 31: "f17", 32: "f18", 33: "f19", 34: "f20"}

// shiftF turns f1 to f12 into f13 to f24.
func shiftF(k string) string {
	if !strings.HasPrefix(k, "f") || len(k) < 2 {
		return ""
	}
	n, err := strconv.Atoi(k[1:])
	if err != nil || n > 12 {
		return ""
	}
	return "f" + strconv.Itoa(n+12)
}

func csiKey(params string, final byte) string {
	mod := 1
	first := params
	if i := strings.IndexByte(params, ';'); i >= 0 {
		first = params[:i]
		mod, _ = strconv.Atoi(params[i+1:])
	}
	var k string
	if final == '~' {
		n, _ := strconv.Atoi(first)
		k = tildeKeys[n]
	} else {
		k = csiFinal[final]
	}
	if k == "" || mod == 1 || mod == 0 {
		return k
	}
	if mod == 2 {
		return shiftF(k)
	}
	return ""
}

// decodeKeys turns terminal bytes into key names. Printable keys are named by
// themselves.
func decodeKeys(b []byte) []string {
	var keys []string
	for i := 0; i < len(b); {
		c := b[i]
		switch {
		case c == 0x1b:
			if i+1 >= len(b) {
				keys = append(keys, "esc")
				i++
				continue
			}
			if b[i+1] == '[' {
				if i+3 < len(b) && b[i+2] == '[' {
					// Linux console F1 to F5.
					if b[i+3] >= 'A' && b[i+3] <= 'E' {
						keys = append(keys, "f"+strconv.Itoa(int(b[i+3]-'A')+1))
					}
					i += 4
					continue
				}
				j := i + 2
				for j < len(b) && b[j] >= 0x30 && b[j] <= 0x3f {
					j++
				}
				if j < len(b) {
					if k := csiKey(string(b[i+2:j]), b[j]); k != "" {
						keys = append(keys, k)
					}
				}
				i = j + 1
				continue
			}
			if b[i+1] == 'O' && i+2 < len(b) {
				if k := csiKey("", b[i+2]); k != "" {
					keys = append(keys, k)
				}
				i += 3
				continue
			}
			if b[i+1] == 0x1b {
				keys = append(keys, "esc")
				i++
				continue
			}
			// Alt plus a key: not used.
			i += 2
		case c == '\r' || c == '\n':
			keys = append(keys, "enter")
			i++
		case c == 0x7f || c == 0x08:
			keys = append(keys, "backspace")
			i++
		case c == '\t':
			keys = append(keys, "tab")
			i++
		case c >= 0x20 && c < 0x7f:
			keys = append(keys, string(rune(c)))
			i++
		default:
			i++
		}
	}
	return keys
}
