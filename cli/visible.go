package cli

import (
	"fmt"
	"unicode/utf8"
)

// visible returns b with every character that could move the cursor,
// recolour or repaint a terminal, or reorder what it shows written out
// visibly: a \r not followed by \n as \r; other C0 controls but \n and \t,
// DEL and invalid UTF-8 bytes as \xNN; C1 controls and bidirectional overrides
// as \uNNNN. Everything the journal, a blob or the repository holds may
// have been written by an agent, so the CLI passes it through visible
// before it reaches a terminal.
func visible(b []byte) []byte {
	if !needsEscape(b) {
		return b
	}
	out := make([]byte, 0, len(b)+16)
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		switch {
		case r == utf8.RuneError && n <= 1:
			out = fmt.Appendf(out, `\x%02x`, b[i])
		case r == '\n' || r == '\t':
			out = append(out, b[i])
		case r == '\r' && i+1 < len(b) && b[i+1] == '\n':
			out = append(out, b[i])
		case r == '\r':
			out = append(out, `\r`...)
		case r < 0x20 || r == 0x7f:
			out = fmt.Appendf(out, `\x%02x`, r)
		case isC1(r) || isBidi(r):
			out = fmt.Appendf(out, `\u%04x`, r)
		default:
			out = append(out, b[i:i+n]...)
		}
		i += n
	}
	return out
}

// needsEscape reports whether visible would change b.
func needsEscape(b []byte) bool {
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		switch {
		case r == utf8.RuneError && n <= 1:
			return true
		case r == '\n' || r == '\t':
		case r == '\r' && i+1 < len(b) && b[i+1] == '\n':
		case r < 0x20 || r == 0x7f || isC1(r) || isBidi(r):
			return true
		}
		i += n
	}
	return false
}

func isC1(r rune) bool { return r >= 0x80 && r <= 0x9f }

// isBidi reports the bidirectional embedding, override and isolate
// characters, which make text display in another order than it reads.
func isBidi(r rune) bool { return (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) }
