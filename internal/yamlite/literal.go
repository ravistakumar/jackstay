package yamlite

import "strings"

// This file reads literal blocks: |, |- and |+.

type chomp uint8

const (
	clip chomp = iota
	strip
	keep
)

// literal reads the literal block whose | is at off on l, in a collection at
// indentation parent.
func (p *parser) literal(l *line, off, parent int) (*Node, error) {
	i, end := off+1, l.end
	mode := clip
	if i < end && p.data[i] == '-' {
		mode, i = strip, i+1
	} else if i < end && p.data[i] == '+' {
		mode, i = keep, i+1
	}
	if i < end && p.data[i] >= '0' && p.data[i] <= '9' {
		return nil, p.errf(i, "indentation indicators (|2) are not supported: the indentation is taken from the first line")
	}
	if i < end && !isWS(p.data[i]) {
		return nil, p.errf(i, "unexpected text after the literal block indicator")
	}
	if i = p.skipWS(i, end); i < end && p.data[i] != '#' {
		return nil, p.errf(i, "unexpected text after the literal block indicator")
	}
	p.ln++

	type text struct {
		s       string
		content bool
		nl      bool
	}
	var (
		texts      []text
		ind        = -1 // the block's indentation, once known
		overIndent = -1 // the first leading blank line with more spaces than any line yet
		maxBlank   = 0
	)
	for ; p.ln < len(p.lines); p.ln++ {
		bl := p.lines[p.ln]
		sp := 0
		for bl.start+sp < bl.end && p.data[bl.start+sp] == ' ' {
			sp++
		}
		empty := bl.start+sp == bl.end
		if ind < 0 {
			if empty {
				if sp > maxBlank {
					maxBlank, overIndent = sp, bl.start
				}
				texts = append(texts, text{nl: bl.nl})
				continue
			}
			if sp <= parent {
				break
			}
			ind = sp
			if maxBlank > ind {
				return nil, p.errf(overIndent, "a blank line at the start of a literal block has more spaces than its first line")
			}
		}
		if sp < ind {
			if empty {
				texts = append(texts, text{nl: bl.nl})
				continue
			}
			if p.data[bl.start+sp] == '\t' {
				return nil, p.errf(bl.start+sp, "tabs are not allowed for indentation; use spaces")
			}
			break
		}
		texts = append(texts, text{s: string(p.data[bl.start+ind : bl.end]), content: true, nl: bl.nl})
	}

	last := -1
	for k, t := range texts {
		if t.content {
			last = k
		}
	}
	var b strings.Builder
	for k, t := range texts {
		if mode != keep && k > last {
			break
		}
		b.WriteString(t.s)
		if t.nl && (k < last || mode != strip) {
			b.WriteByte('\n')
		}
	}
	return &Node{Kind: Scalar, Off: off, Value: b.String()}, nil
}
