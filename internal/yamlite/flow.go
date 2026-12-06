package yamlite

import "strings"

// This file reads one-line flow collections: [a, b] and {a: 1}.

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
