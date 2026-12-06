// Package yamlite reads a deliberately small, strict subset of YAML: the
// part a workflow file needs and nothing more.
//
// It exists because jackstay uses the Go standard library only, and because
// full YAML has features that surprise people who write configuration by
// hand: plain words that silently become booleans or nulls ("no", "on",
// "~"), numbers that lose digits ("1.10"), anchors and merge keys that make
// one value depend on another, and several documents in one file. None of
// that is wanted in a workflow, so instead of being half supported it is
// refused, with the byte offset of the offending character so that a caller
// can say which line and column.
//
// What is accepted: block mappings and block lists (indented with spaces),
// plain, 'single' and "double" quoted scalars, literal blocks (|, |- and |+),
// one-line flow lists and mappings of scalars ([a, b] and {a: 1}), and
// comments that start with # after whitespace. Every scalar is a string:
// the package does no implicit typing at all, and the caller converts what
// it needs. Each node remembers the byte offset in the input where it
// begins, and each mapping key its own offset.
//
// What is refused: tabs used for indentation, anchors (&), aliases (*), tags
// (!), directives (%), document markers (--- and ...), folded blocks (>),
// merge keys (<<), complex keys (?), nested or multi-line flow collections,
// duplicate keys in one mapping, keys with no value, inconsistent
// indentation, invalid UTF-8, control characters, a byte order mark anywhere
// but at the start, an empty document, nesting deeper than [MaxDepth] and
// input larger than [MaxSize].
package yamlite

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Limits on what Parse accepts.
const (
	// MaxDepth is how deeply collections may nest; the outermost counts as 1.
	MaxDepth = 64
	// MaxSize is the largest input, in bytes.
	MaxSize = 1 << 20
)

// Kind says what a Node is.
type Kind uint8

// The kinds of node.
const (
	// Mapping is a set of keys, each with a value, in the order written.
	Mapping Kind = iota + 1
	// Sequence is a list of values.
	Sequence
	// Scalar is a string.
	Scalar
)

// A Node is one value in a document.
type Node struct {
	// Kind says which of the fields below apply.
	Kind Kind
	// Off is the byte offset in the input where the node begins: a mapping's
	// first key, a list's first dash, a flow collection's bracket, a
	// scalar's first character (its opening quote, if quoted) or a literal
	// block's |.
	Off int
	// Value is a scalar's string.
	Value string
	// Quoted says whether a scalar was written in quotes.
	Quoted bool
	// Members are a mapping's keys and values, in the order written. Keys
	// are unique.
	Members []Member
	// Items are a sequence's values.
	Items []*Node
}

// A Member is one key of a mapping and its value.
type Member struct {
	// Key is the key's string.
	Key string
	// KeyOff is the byte offset of the key in the input.
	KeyOff int
	// Value is the key's value.
	Value *Node
}

// Error is what Parse returns for input it refuses.
type Error struct {
	// Off is the byte offset of the offending character, or the length of
	// the input if the problem is that it ended.
	Off int
	// Msg says what is wrong.
	Msg string
}

// Error returns the message with its offset.
func (e *Error) Error() string { return fmt.Sprintf("yamlite: offset %d: %s", e.Off, e.Msg) }

// Parse reads data, which must be one document whose root is a mapping or a
// list. It returns the tree, or nil and an *[Error].
func Parse(data []byte) (*Node, error) {
	if len(data) > MaxSize {
		return nil, &Error{MaxSize, fmt.Sprintf("the input is larger than %d bytes", MaxSize)}
	}
	start := 0
	if bytes.HasPrefix(data, []byte("\xef\xbb\xbf")) {
		start = 3
	}
	if err := validate(data, start); err != nil {
		return nil, err
	}
	p := newParser(data, start)
	l, err := p.peek()
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, &Error{len(data), "empty document: there is nothing but comments and blank lines"}
	}
	rootInd := l.ind
	root, err := p.block(l, 1, true)
	if err != nil {
		return nil, err
	}
	l, err = p.peek()
	if err != nil {
		return nil, err
	}
	if l != nil {
		if l.ind != rootInd {
			return nil, p.errf(l.at, "inconsistent indentation: this line is indented less than the first line of the document")
		}
		// Only a list stops at a line of its own indentation (a mapping
		// reports a stray list item itself).
		return nil, p.errf(l.at, `expected a list item ("- ..."): a list cannot be followed by a key at the same indentation`)
	}
	return root, nil
}

// validate refuses invalid UTF-8, control characters and a byte order mark
// after the start.
func validate(data []byte, start int) error {
	for i := start; i < len(data); {
		c := data[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '\n' || c == '\t':
			case c == '\r':
				if i+1 >= len(data) || data[i+1] != '\n' {
					return &Error{i, "control character U+000D (a carriage return not followed by a newline) is not allowed"}
				}
			case c < 0x20 || c == 0x7f:
				return &Error{i, fmt.Sprintf("control character U+%04X is not allowed", c)}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(data[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			return &Error{i, "invalid UTF-8"}
		case r == 0xfeff:
			return &Error{i, "a byte order mark (U+FEFF) is allowed only at the start of the input"}
		}
		i += size
	}
	return nil
}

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
		return "", 0, 0, p.errf(off, "a document must be a mapping (key: value) or a list (- item)")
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
	i = p.skipWS(i, end)
	if i < end && p.data[i] != '#' {
		return p.errf(i, "unexpected text after the %s", what)
	}
	p.ln++
	return nil
}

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

// flow reads the one-line flow list or mapping that starts at off and
// returns it with the offset after its closing bracket.
func (p *parser) flow(off, end int) (*Node, int, error) {
	isMap := p.data[off] == '{'
	closer := byte(']')
	n := &Node{Kind: Sequence, Off: off}
	if isMap {
		closer = '}'
		n.Kind = Mapping
	}
	first := map[string]int{}
	unclosed := func(i int) error {
		return p.errf(i, "a flow collection must close on the same line, before any comment")
	}
	i := p.skipWS(off+1, end)
	if i < end && p.data[i] == closer {
		return n, i + 1, nil
	}
	for {
		if i >= end || p.data[i] == '#' {
			return nil, 0, unclosed(i)
		}
		v, after, err := p.flowScalar(i, end)
		if err != nil {
			return nil, 0, err
		}
		i = p.skipWS(after, end)
		if isMap {
			key, keyOff := v.Value, v.Off
			if i >= end || p.data[i] != ':' {
				if i < end && (p.data[i] == ',' || p.data[i] == closer) {
					return nil, 0, p.errf(i, "key %q has no value", key)
				}
				if i >= end || p.data[i] == '#' {
					return nil, 0, unclosed(i)
				}
				return nil, 0, p.errf(i, "expected ':' after the key")
			}
			if f, dup := first[key]; dup {
				return nil, 0, p.errf(keyOff, "duplicate key %q (first at line %d)", key, p.lineOf(f))
			}
			first[key] = keyOff
			i = p.skipWS(i+1, end)
			if i >= end || p.data[i] == '#' {
				return nil, 0, unclosed(i)
			}
			if p.data[i] == ',' || p.data[i] == closer {
				return nil, 0, p.errf(i, "key %q has no value", key)
			}
			if v, after, err = p.flowScalar(i, end); err != nil {
				return nil, 0, err
			}
			n.Members = append(n.Members, Member{Key: key, KeyOff: keyOff, Value: v})
			i = p.skipWS(after, end)
		} else {
			if i < end && p.data[i] == ':' {
				return nil, 0, p.errf(i, "a mapping inside a flow list is not supported")
			}
			n.Items = append(n.Items, v)
		}
		switch {
		case i >= end || p.data[i] == '#':
			return nil, 0, unclosed(i)
		case p.data[i] == closer:
			return n, i + 1, nil
		case p.data[i] != ',':
			return nil, 0, p.errf(i, "expected ',' or %q", closer)
		}
		i = p.skipWS(i+1, end)
		if i < end && p.data[i] == closer {
			return nil, 0, p.errf(i, "expected a value after ','")
		}
	}
}

// flowScalar reads a scalar inside a flow collection.
func (p *parser) flowScalar(i, end int) (*Node, int, error) {
	switch c := p.data[i]; c {
	case '"', '\'':
		s, after, err := p.quoted(i, end)
		if err != nil {
			return nil, 0, err
		}
		return &Node{Kind: Scalar, Off: i, Value: s, Quoted: true}, after, nil
	case '[', '{':
		return nil, 0, p.errf(i, "nested flow collections are not supported")
	case '|':
		return nil, 0, p.errf(i, "a literal block cannot be inside a flow collection")
	case ',':
		return nil, 0, p.errf(i, "expected a value")
	case ':':
		if i+1 == end || isWS(p.data[i+1]) {
			return nil, 0, p.errf(i, "missing key before ':'")
		}
	}
	if err := p.indicator(i, end); err != nil {
		return nil, 0, err
	}
	j := i
	for ; j < end; j++ {
		c := p.data[j]
		if strings.IndexByte(",[]{}", c) >= 0 {
			break
		}
		if isWS(c) && j+1 < end && p.data[j+1] == '#' {
			break
		}
		if c == ':' && (j+1 == end || isWS(p.data[j+1]) || strings.IndexByte(",]}", p.data[j+1]) >= 0) {
			break
		}
	}
	return &Node{Kind: Scalar, Off: i, Value: strings.TrimRight(string(p.data[i:j]), " \t")}, j, nil
}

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
