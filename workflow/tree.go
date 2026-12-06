package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// This file reads JSON into a tree that remembers where in the file each key
// and value began. encoding/json cannot do that, and it silently keeps the
// last of two equal keys, so the workflow file is read with a token walk
// instead: the schema checks in validate.go then work on the tree.

// A source is the text of a file and the means to say where in it things are.
type source struct {
	name   string
	data   []byte
	starts []int // the offset at which each line begins
}

func newSource(name string, data []byte) *source {
	starts := []int{0}
	for i, b := range data {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return &source{name: name, data: data, starts: starts}
}

// lineCol converts a byte offset into a 1-based line and a 1-based column.
// The column counts characters, not bytes, as an editor shows it. An offset
// past the end is the end.
func (s *source) lineCol(off int) (line, col int) {
	off = max(0, min(off, len(s.data)))
	i := sort.Search(len(s.starts), func(i int) bool { return s.starts[i] > off }) - 1
	return i + 1, utf8.RuneCount(s.data[s.starts[i]:off]) + 1
}

// syntaxError reports where data stops being JSON: the byte offset of the
// character that does not belong, or of the end of the input if it stops
// short, and what is wrong. It is the check that makes the token walk below
// safe, because by then the input is known to be well formed.
func syntaxError(data []byte) (off int, msg string, bad bool) {
	var raw json.RawMessage
	err := json.Unmarshal(data, &raw)
	if err == nil {
		return 0, "", false
	}
	var se *json.SyntaxError
	if !errors.As(err, &se) {
		return 0, err.Error(), true
	}
	// Offset counts the bytes read, the offending one included; a document
	// that ends too soon has no offending byte.
	off = int(se.Offset) - 1
	if strings.HasPrefix(se.Error(), "unexpected end") {
		off = int(se.Offset)
	}
	return max(0, min(off, len(data))), se.Error(), true
}

type kind uint8

const (
	kNull kind = iota
	kBool
	kNumber
	kString
	kArray
	kObject
)

// A node is a JSON value and the offset of its first byte.
type node struct {
	kind kind
	off  int
	str  string // a string's value, or a number's text as written
	// yaml marks a string that is a YAML scalar. YAML has no types, so where
	// a number or a boolean belongs the schema reads one from such a string;
	// a JSON string keeps its type.
	yaml    bool
	b       bool
	elems   []*node  // an array's elements
	members []member // an object's members, in file order, without repeats
}

// A member is one key and value of an object.
type member struct {
	key    string
	keyOff int
	val    *node
}

// A dupKey is a key that appeared a second time in an object. Only the first
// is kept in the tree.
type dupKey struct {
	key      string
	off      int // of the repeat
	firstOff int
}

// parseTree reads data, which must be valid JSON, into a tree. It also
// returns the keys that were repeated within an object.
func parseTree(data []byte) (*node, []dupKey, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	w := &walker{dec: dec, data: data}
	root, err := w.value()
	if err != nil {
		return nil, nil, err
	}
	return root, w.dups, nil
}

type walker struct {
	dec  *json.Decoder
	data []byte
	pos  int // the offset just after the last token read
	dups []dupKey
}

// token reads the next token and returns it with the offset of its first byte.
func (w *walker) token() (json.Token, int, error) {
	tok, err := w.dec.Token()
	if err != nil {
		return nil, 0, err
	}
	// The decoder says where each token ended. It began after whatever
	// separated it from the one before.
	start := w.pos
	for start < len(w.data) && strings.IndexByte(" \t\r\n,:", w.data[start]) >= 0 {
		start++
	}
	w.pos = int(w.dec.InputOffset())
	return tok, start, nil
}

func (w *walker) value() (*node, error) {
	tok, off, err := w.token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			return w.object(off)
		case '[':
			return w.array(off)
		}
	case string:
		return &node{kind: kString, off: off, str: t}, nil
	case json.Number:
		return &node{kind: kNumber, off: off, str: t.String()}, nil
	case bool:
		return &node{kind: kBool, off: off, b: t}, nil
	case nil:
		return &node{kind: kNull, off: off}, nil
	}
	return nil, fmt.Errorf("unexpected token %v at offset %d", tok, off)
}

func (w *walker) object(off int) (*node, error) {
	n := &node{kind: kObject, off: off}
	firstAt := make(map[string]int)
	for w.dec.More() {
		tok, keyOff, err := w.token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected token %v at offset %d, want a key", tok, keyOff)
		}
		val, err := w.value()
		if err != nil {
			return nil, err
		}
		if first, dup := firstAt[key]; dup {
			w.dups = append(w.dups, dupKey{key: key, off: keyOff, firstOff: first})
			continue
		}
		firstAt[key] = keyOff
		n.members = append(n.members, member{key: key, keyOff: keyOff, val: val})
	}
	if _, _, err := w.token(); err != nil { // the closing brace
		return nil, err
	}
	return n, nil
}

func (w *walker) array(off int) (*node, error) {
	n := &node{kind: kArray, off: off}
	for w.dec.More() {
		el, err := w.value()
		if err != nil {
			return nil, err
		}
		n.elems = append(n.elems, el)
	}
	if _, _, err := w.token(); err != nil { // the closing bracket
		return nil, err
	}
	return n, nil
}
