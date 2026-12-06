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
