package yamlite

import (
	"bytes"
	"fmt"
	"strings"
)

// This file reads the block structure: lines, indentation, mappings, lists
// and the values that start on a key's or a dash's line.

// A line is one line of the input.
type line struct {
	start, end int  // its bytes, without the line break
	nl         bool // it ended with a line break
	// Set by peek for a line with content: the column where the content
	// starts and its offset. A list item that begins a mapping moves them to
	// the mapping's first key.
	ready   bool
	ind, at int
}

type parser struct {
	data  []byte
	lines []line
	ln    int // the line being read
}

func newParser(data []byte, start int) *parser {
	p := &parser{data: data}
	s := start
	for s < len(data) {
		k := bytes.IndexByte(data[s:], '\n')
		if k < 0 {
			p.lines = append(p.lines, line{start: s, end: len(data)})
			break
		}
		end := s + k
		if end > s && data[end-1] == '\r' {
			end--
		}
		p.lines = append(p.lines, line{start: s, end: end, nl: true})
		s += k + 1
	}
	return p
}

func (p *parser) errf(off int, format string, args ...any) *Error {
	return &Error{off, fmt.Sprintf(format, args...)}
}

// lineOf returns the 1-based line number of offset off.
func (p *parser) lineOf(off int) int { return bytes.Count(p.data[:off], []byte("\n")) + 1 }

func isWS(c byte) bool { return c == ' ' || c == '\t' }

func (p *parser) skipWS(i, end int) int {
	for i < end && isWS(p.data[i]) {
		i++
	}
	return i
}

// peek skips blank and comment lines and returns the next line with
// content, or nil at the end of the input.
func (p *parser) peek() (*line, error) {
	for ; p.ln < len(p.lines); p.ln++ {
		l := &p.lines[p.ln]
		if l.ready {
			return l, nil
		}
		i := l.start
		for i < l.end && p.data[i] == ' ' {
			i++
		}
		if j := p.skipWS(i, l.end); j == l.end || p.data[j] == '#' {
			continue
		}
		if p.data[i] == '\t' {
			return nil, p.errf(i, "tabs are not allowed for indentation; use spaces")
		}
		l.ind, l.at, l.ready = i-l.start, i, true
		if l.ind == 0 && (p.marker(l, "---") || p.marker(l, "...")) {
			return nil, p.errf(i, "document markers (--- and ...) are not supported: a file holds exactly one document")
		}
		return l, nil
	}
	return nil, nil
}

func (p *parser) marker(l *line, m string) bool {
	s := p.data[l.at:l.end]
	return bytes.HasPrefix(s, []byte(m)) && (len(s) == 3 || isWS(s[3]))
}

// isDash reports whether a list item's dash is at off.
func (p *parser) isDash(off, end int) bool {
	return off < end && p.data[off] == '-' && (off+1 == end || isWS(p.data[off+1]))
}

// block reads the mapping or list that starts at l.
func (p *parser) block(l *line, depth int, root bool) (*Node, error) {
	if p.isDash(l.at, l.end) {
		return p.seq(l.ind, depth)
	}
	return p.mapping(l.ind, depth, root)
}

func (p *parser) checkDepth(off, depth int) error {
	if depth > MaxDepth {
		return p.errf(off, "nesting is deeper than %d levels", MaxDepth)
	}
	return nil
}

// mapping reads the keys at indentation ind.
func (p *parser) mapping(ind, depth int, root bool) (*Node, error) {
	n := &Node{Kind: Mapping, Off: -1}
	first := map[string]int{}
	for {
		l, err := p.peek()
		if err != nil {
			return nil, err
		}
		if l == nil || l.ind < ind {
			return n, nil
		}
		if n.Off < 0 {
			if err := p.checkDepth(l.at, depth); err != nil {
				return nil, err
			}
			n.Off = l.at
		}
		if l.ind > ind {
			return nil, p.errf(l.at, "inconsistent indentation: this line is indented more than the key before it")
		}
		if p.isDash(l.at, l.end) {
			return nil, p.errf(l.at, "a list item cannot appear among a mapping's keys")
		}
		key, keyOff, colon, err := p.key(l, root && len(n.Members) == 0)
		if err != nil {
			return nil, err
		}
		if f, dup := first[key]; dup {
			return nil, p.errf(keyOff, "duplicate key %q (first at line %d)", key, p.lineOf(f))
		}
		first[key] = keyOff
		val, err := p.blockValue(l, colon+1, ind, depth, key, keyOff)
		if err != nil {
			return nil, err
		}
		n.Members = append(n.Members, Member{Key: key, KeyOff: keyOff, Value: val})
	}
}

// rootMsg is the error for a document whose first line is not a key.
const rootMsg = "a document must be a mapping (key: value) or a list (- item)"

// key reads the key at the start of l's content and returns it, its offset
// and the offset of the colon after it.
func (p *parser) key(l *line, rootFirst bool) (string, int, int, error) {
	off, end := l.at, l.end
	var key string
	i := off
	switch c := p.data[off]; c {
	case '"', '\'':
		s, after, err := p.quoted(off, end)
		if err != nil {
			return "", 0, 0, err
		}
		key = s
		i = p.skipWS(after, end)
		if i >= end || p.data[i] != ':' || (i+1 < end && !isWS(p.data[i+1])) {
			if rootFirst {
				return "", 0, 0, p.errf(off, rootMsg)
			}
			return "", 0, 0, p.errf(i, "expected ': ' after the key")
		}
		return key, off, i, nil
	case '|':
		return "", 0, 0, p.errf(off, "a literal block cannot be a key")
	case '[', '{':
		return "", 0, 0, p.errf(off, "flow collections cannot be keys")
	case ':':
		if off+1 == end || isWS(p.data[off+1]) {
			return "", 0, 0, p.errf(off, "missing key before ':'")
		}
	default:
		if err := p.indicator(off, end); err != nil {
			return "", 0, 0, err
		}
	}
	for ; i < end; i++ {
		c := p.data[i]
		if isWS(c) && i+1 < end && p.data[i+1] == '#' {
			break
		}
		if c == ':' && (i+1 == end || isWS(p.data[i+1])) {
			key = strings.TrimRight(string(p.data[off:i]), " \t")
			if key == "<<" {
				return "", 0, 0, p.errf(off, "merge keys (<<) are not supported")
			}
			return key, off, i, nil
		}
	}
	if rootFirst {
		return "", 0, 0, p.errf(off, rootMsg)
	}
	return "", 0, 0, p.errf(off, "expected a key followed by ': '")
}

// indicator refuses a value or key that starts with a character YAML gives
// a meaning this package does not support.
func (p *parser) indicator(off, end int) error {
	c := p.data[off]
	switch c {
	case '&':
		return p.errf(off, "anchors (&) are not supported")
	case '*':
		return p.errf(off, "aliases (*) are not supported")
	case '!':
		return p.errf(off, "tags (!) are not supported")
	case '>':
		return p.errf(off, "folded blocks (>) are not supported; use a literal block (|)")
	case '%':
		return p.errf(off, "directives (%%) are not supported")
	case '@', '`':
		return p.errf(off, "%q is reserved in YAML; quote the value", c)
	case ',', ']', '}':
		return p.errf(off, "unexpected %q; quote the value", c)
	case '?':
		if off+1 == end || isWS(p.data[off+1]) {
			return p.errf(off, "complex keys (?) are not supported")
		}
	}
	return nil
}

// blockValue reads the value of key, whose colon is just before pos on l,
// in a mapping at indentation ind.
func (p *parser) blockValue(l *line, pos, ind, depth int, key string, keyOff int) (*Node, error) {
	pos = p.skipWS(pos, l.end)
	if pos < l.end && p.data[pos] != '#' {
		if p.isDash(pos, l.end) {
			return nil, p.errf(pos, "a list item cannot start on its key's line; put it on the next line")
		}
		return p.inline(l, pos, ind, depth+1)
	}
	p.ln++
	next, err := p.peek()
	if err != nil {
		return nil, err
	}
	switch {
	case next != nil && next.ind > ind:
		return p.block(next, depth+1, false)
	case next != nil && next.ind == ind && p.isDash(next.at, next.end):
		return p.seq(ind, depth+1)
	}
	return nil, p.errf(keyOff, "key %q has no value", key)
}

// seq reads the list items at indentation ind.
func (p *parser) seq(ind, depth int) (*Node, error) {
	n := &Node{Kind: Sequence, Off: -1}
	for {
		l, err := p.peek()
		if err != nil {
			return nil, err
		}
		if l == nil || l.ind < ind {
			return n, nil
		}
		if l.ind > ind {
			return nil, p.errf(l.at, "inconsistent indentation: this line is indented more than the list item before it")
		}
		if !p.isDash(l.at, l.end) {
			return n, nil
		}
		dash := l.at
		if n.Off < 0 {
			if err := p.checkDepth(dash, depth); err != nil {
				return nil, err
			}
			n.Off = dash
		}
		pos := p.skipWS(dash+1, l.end)
		var item *Node
		switch {
		case pos == l.end || p.data[pos] == '#':
			p.ln++
			next, err := p.peek()
			if err != nil {
				return nil, err
			}
			if next == nil || next.ind <= ind {
				return nil, p.errf(dash, "a list item has no value")
			}
			item, err = p.block(next, depth+1, false)
			if err != nil {
				return nil, err
			}
		case p.isDash(pos, l.end):
			return nil, p.errf(pos, "a list inside a list item must start on its own line")
		case p.isKeyLine(pos, l.end):
			if t := bytes.IndexByte(p.data[dash:pos], '\t'); t >= 0 {
				return nil, p.errf(dash+t, "tabs are not allowed for indentation; use spaces")
			}
			// The item is a mapping whose first key is on the dash's line:
			// its keys are indented to that column.
			l.ind, l.at = pos-l.start, pos
			item, err = p.mapping(l.ind, depth+1, false)
			if err != nil {
				return nil, err
			}
		default:
			item, err = p.inline(l, pos, ind, depth+1)
			if err != nil {
				return nil, err
			}
		}
		n.Items = append(n.Items, item)
	}
}

// isKeyLine reports whether the text at off begins a "key: value" pair.
func (p *parser) isKeyLine(off, end int) bool {
	i := off
	switch p.data[off] {
	case '"', '\'':
		_, after, err := p.quoted(off, end)
		if err != nil {
			return false
		}
		i = p.skipWS(after, end)
		return i < end && p.data[i] == ':' && (i+1 == end || isWS(p.data[i+1]))
	case '[', '{', '|', '>':
		return false
	}
	for ; i < end; i++ {
		c := p.data[i]
		if isWS(c) && i+1 < end && p.data[i+1] == '#' {
			return false
		}
		if c == ':' && (i+1 == end || isWS(p.data[i+1])) {
			return true
		}
	}
	return false
}

// inline reads a value that starts at pos on l: a scalar, a flow
// collection or a literal block. ind is the indentation of the collection
// the value belongs to. It leaves p at the line after the value.
func (p *parser) inline(l *line, pos, ind, depth int) (*Node, error) {
	end := l.end
	switch c := p.data[pos]; c {
	case '|':
		return p.literal(l, pos, ind)
	case '[', '{':
		if err := p.checkDepth(pos, depth); err != nil {
			return nil, err
		}
		n, after, err := p.flow(pos, end)
		if err != nil {
			return nil, err
		}
		return n, p.rest(after, end, "flow collection")
	case '"', '\'':
		s, after, err := p.quoted(pos, end)
		if err != nil {
			return nil, err
		}
		return &Node{Kind: Scalar, Off: pos, Value: s, Quoted: true}, p.rest(after, end, "quoted value")
	}
	if err := p.indicator(pos, end); err != nil {
		return nil, err
	}
	stop := end
	for i := pos; i < end; i++ {
		c := p.data[i]
		if isWS(c) && i+1 < end && p.data[i+1] == '#' {
			stop = i
			break
		}
		if c == ':' && (i+1 == end || isWS(p.data[i+1])) {
			return nil, p.errf(i, "a plain value cannot contain ': ' or end with ':'; quote it")
		}
	}
	p.ln++
	return &Node{Kind: Scalar, Off: pos, Value: strings.TrimRight(string(p.data[pos:stop]), " \t")}, nil
}

// rest checks that only whitespace and a comment follow a value that ended
// at i, and moves to the next line.
func (p *parser) rest(i, end int, what string) error {
	start := i
	i = p.skipWS(i, end)
	// A # starts a comment only after whitespace.
	if i < end && (p.data[i] != '#' || i == start) {
		return p.errf(i, "unexpected text after the %s", what)
	}
	p.ln++
	return nil
}
