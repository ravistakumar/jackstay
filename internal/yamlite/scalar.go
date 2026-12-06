package yamlite

import "strings"

// This file reads quoted scalars and their escapes.

// quoted reads the quoted scalar that starts at off and returns its value
// and the offset after the closing quote. It must close before end.
func (p *parser) quoted(off, end int) (string, int, error) {
	q := p.data[off]
	var b strings.Builder
	for i := off + 1; i < end; {
		c := p.data[i]
		switch {
		case c == q && q == '\'':
			if i+1 < end && p.data[i+1] == '\'' {
				b.WriteByte('\'')
				i += 2
				continue
			}
			return b.String(), i + 1, nil
		case c == q:
			return b.String(), i + 1, nil
		case c == '\\' && q == '"':
			n, err := p.escape(&b, i, end)
			if err != nil {
				return "", 0, err
			}
			i += n
		default:
			b.WriteByte(c)
			i++
		}
	}
	return "", 0, p.errf(off, "a quoted value must close on the same line")
}

// escape decodes the escape sequence at i into b and returns its length.
func (p *parser) escape(b *strings.Builder, i, end int) (int, error) {
	if i+1 >= end {
		return 0, p.errf(i, "a quoted value must close on the same line")
	}
	switch e := p.data[i+1]; e {
	case '\\', '"', '/':
		b.WriteByte(e)
	case 'n':
		b.WriteByte('\n')
	case 't':
		b.WriteByte('\t')
	case 'r':
		b.WriteByte('\r')
	case 'u':
		r, ok := p.hex4(i, end)
		if !ok {
			return 0, p.errf(i, `invalid \u escape: want four hexadecimal digits`)
		}
		if r < 0xd800 || r > 0xdfff {
			b.WriteRune(r)
			return 6, nil
		}
		lo, ok := p.hex4(i+6, end)
		if r > 0xdbff || !ok || lo < 0xdc00 || lo > 0xdfff {
			return 0, p.errf(i, `invalid \u escape: a lone surrogate`)
		}
		b.WriteRune(0x10000 + (r-0xd800)<<10 + (lo - 0xdc00))
		return 12, nil
	default:
		return 0, p.errf(i, `unsupported escape \%c (use \\, \", \/, \n, \t, \r or \uXXXX)`, rune(e))
	}
	return 2, nil
}

// hex4 reads a \uXXXX escape at i.
func (p *parser) hex4(i, end int) (rune, bool) {
	if i+6 > end || p.data[i] != '\\' || p.data[i+1] != 'u' {
		return 0, false
	}
	var r rune
	for _, c := range p.data[i+2 : i+6] {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}
