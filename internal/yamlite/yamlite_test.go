package yamlite

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// marked removes every § from doc and returns the byte offset in the result
// of the character that followed each one, in order.
func marked(doc string) (string, []int) {
	var out strings.Builder
	var offs []int
	for {
		i := strings.Index(doc, "§")
		if i < 0 {
			out.WriteString(doc)
			return out.String(), offs
		}
		out.WriteString(doc[:i])
		offs = append(offs, out.Len())
		doc = doc[i+len("§"):]
	}
}

// dump renders a tree compactly: scalars as Go strings (q before a quoted
// one), mappings as {k: v, ...}, sequences as [a, ...].
func dump(n *Node) string {
	switch n.Kind {
	case Scalar:
		if n.Quoted {
			return fmt.Sprintf("q%q", n.Value)
		}
		return fmt.Sprintf("%q", n.Value)
	case Mapping:
		parts := make([]string, len(n.Members))
		for i, m := range n.Members {
			parts[i] = m.Key + ": " + dump(m.Value)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case Sequence:
		parts := make([]string, len(n.Items))
		for i, it := range n.Items {
			parts[i] = dump(it)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprintf("<kind %d>", n.Kind)
}

// offsets lists a tree's offsets in pre-order: a node's own, then for a
// mapping each key's followed by its value's, for a sequence each item's.
func offsets(n *Node) []int {
	out := []int{n.Off}
	for _, m := range n.Members {
		out = append(out, m.KeyOff)
		out = append(out, offsets(m.Value)...)
	}
	for _, it := range n.Items {
		out = append(out, offsets(it)...)
	}
	return out
}

func TestParseAccepts(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string // § before every node and key, in pre-order
		want string
	}{
		{"one pair", "§§a: §b\n", `{a: "b"}`},
		{"no final newline", "§§a: §b", `{a: "b"}`},
		{"plain scalars are strings", "§§a: §no\n§b: §1.10\n§c: §on\n§d: §~\n§e: §null\n§f: §-3\n",
			`{a: "no", b: "1.10", c: "on", d: "~", e: "null", f: "-3"}`},
		{"inner spaces and trailing spaces", "§§a: §go test ./...   \n", `{a: "go test ./..."}`},
		{"comments", "# top\n§§a: §b # trailing\n  # indented\n\n§c: §d#not a comment\n",
			`{a: "b", c: "d#not a comment"}`},
		{"colon without a space", "§§url: §http://x:80/y\n", `{url: "http://x:80/y"}`},
		{"nested mapping", "§§a:\n  §§b: §c\n  §d: §e\n§f: §g\n", `{a: {b: "c", d: "e"}, f: "g"}`},
		{"list under a key, indented", "§§a:\n  §- §x\n  - §y\n", `{a: ["x", "y"]}`},
		{"list under a key, same indent", "§§a:\n§- §x\n- §y\n§b: §z\n", `{a: ["x", "y"], b: "z"}`},
		{"list at the root", "§- §a\n- §b\n", `["a", "b"]`},
		{"mappings in a list", "§§stages:\n  §- §§id: §a\n    §type: §command\n  - §§id: §b\n",
			`{stages: [{id: "a", type: "command"}, {id: "b"}]}`},
		{"a list in a list item's mapping", "§- §§run:\n    §- §x\n  §id: §a\n", `[{run: ["x"], id: "a"}]`},
		{"a block under a dash", "§-\n  §§a: §b\n-\n  §- §c\n", `[{a: "b"}, ["c"]]`},
		{"double quoted", `§§a: §"x \"y\" \\ \/ \n\t\r \u00e9 \ud83d\ude00 # not a comment"` + "\n",
			`{a: q"x \"y\" \\ / \n\t\r é 😀 # not a comment"}`},
		{"single quoted", "§§a: §'it''s # here'\n", `{a: q"it's # here"}`},
		{"quoted keys", "§§\"a b\": §1\n§'c: d': §2\n", `{a b: "1", c: d: "2"}`},
		{"empty quoted", "§§a: §\"\"\n§b: §''\n", `{a: q"", b: q""}`},
		{"flow list", "§§a: §[§x, §\"y z\", §'w']\n", `{a: ["x", q"y z", q"w"]}`},
		{"empty flow list", "§§a: §[]\n§b: §[ ]\n", `{a: [], b: []}`},
		{"flow mapping", "§§a: §{§b: §1, §c: §\"2\"}\n", `{a: {b: "1", c: q"2"}}`},
		{"empty flow mapping", "§§a: §{}\n", `{a: {}}`},
		{"flow list in a list", "§- §[§a]\n", `[["a"]]`},
		{"flow then comment", "§§a: §[§x] # c\n", `{a: ["x"]}`},
		{"literal clip", "§§a: §|\n  one\n  two\n\n§b: §c\n", `{a: "one\ntwo\n", b: "c"}`},
		{"literal strip", "§§a: §|-\n  one\n  two\n\n\n", `{a: "one\ntwo"}`},
		{"literal keep", "§§a: §|+\n  one\n  two\n\n\n", `{a: "one\ntwo\n\n\n"}`},
		{"literal keeps more indentation and #", "§§a: §|\n  one\n    two\n  # three\n", `{a: "one\n  two\n# three\n"}`},
		{"literal with a blank line inside", "§§a: §|\n  x\n\n  y\n", `{a: "x\n\ny\n"}`},
		{"literal indent from the first line", "§§a: §|\n    deep\n    more\n§b: §c\n", `{a: "deep\nmore\n", b: "c"}`},
		{"literal at end without newline", "§§a: §|\n  x", `{a: "x"}`},
		{"literal with a comment after the indicator", "§§a: §| # c\n  x\n", `{a: "x\n"}`},
		{"literal in a list", "§- §|\n  x\n- §y\n", `["x\n", "y"]`},
		{"empty literal", "§§a: §|\n§b: §c\n", `{a: "", b: "c"}`},
		{"literal with tabs after its indent", "§§a: §|\n  \tx\n", `{a: "\tx\n"}`},
		{"CRLF line ends", "§§a: §b\r\n§c:\r\n  §- §d\r\n", `{a: "b", c: ["d"]}`},
		{"BOM at the start", "\ufeff§§a: §b\n", `{a: "b"}`},
		{"indented root", "  §§a: §b\n  §c: §d\n", `{a: "b", c: "d"}`},
		{"dash-prefixed plain value", "§§a: §-x\n", `{a: "-x"}`},
		{"tab as inline space", "§§a:\t§b\t# c\n", `{a: "b"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, want := marked(tc.doc)
			n, err := Parse([]byte(doc))
			if err != nil {
				t.Fatalf("Parse(%q): %v", doc, err)
			}
			if got := dump(n); got != tc.want {
				t.Errorf("Parse(%q) =\n %s\nwant\n %s", doc, got, tc.want)
			}
			if got := offsets(n); !slices.Equal(got, want) {
				t.Errorf("Parse(%q) offsets = %v, want %v", doc, got, want)
			}
		})
	}
}

func TestParseRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string // § marks where the error is
		msg  string // a substring of the message
	}{
		{"empty", "§", "empty document"},
		{"only comments", "# a\n\n  # b\n§", "empty document"},
		{"tab indentation", "a:\n§\tb: c\n", "tabs"},
		{"tab after spaces in indentation", "a:\n  §\tb: c\n", "tabs"},
		{"tab in a literal's indentation", "a: |\n  x\n §\ty\n", "tabs"},
		{"anchor", "a: §&x b\n", "anchors"},
		{"alias", "a: §*x\n", "aliases"},
		{"tag", "a: §!!str b\n", "tags"},
		{"anchor on a key", "§&a b: c\n", "anchors"},
		{"document start", "§---\na: b\n", "document markers"},
		{"document end", "a: b\n§...\n", "document markers"},
		{"second document", "a: b\n§---\nc: d\n", "document markers"},
		{"folded block", "a: §>\n  x\n", "folded"},
		{"merge key", "a: b\n§<<: c\n", "merge keys"},
		{"complex key", "§? a\n: b\n", "complex keys"},
		{"duplicate key", "a: 1\nb: 2\n§a: 3\n", `duplicate key "a" (first at line 1)`},
		{"duplicate quoted key", "a: 1\n§\"a\": 3\n", `duplicate key "a" (first at line 1)`},
		{"duplicate key in a flow mapping", "a: {b: 1, §b: 2}\n", `duplicate key "b" (first at line 1)`},
		{"more indented line", "a: b\n  §c: d\n", "indentation"},
		{"less indented than its siblings", "a:\n    b: c\n  §d: e\n", "indentation"},
		{"list item more indented", "- a\n  §- b\n", "indentation"},
		{"continuation of a plain value", "a: b\n  §c\n", "indentation"},
		{"key with no value at the end", "a: b\n§c:\n", `key "c" has no value`},
		{"key with no value before a sibling", "§a:\nb: c\n", `key "a" has no value`},
		{"empty list item at the end", "§-\n", "no value"},
		{"invalid UTF-8", "a: b§\xff\n", "UTF-8"},
		{"BOM later", "a: §\ufeffb\n", "byte order mark"},
		{"control character", "a: b§\x01\n", "control character"},
		{"lone CR", "a: b§\rc: d\n", "control character"},
		{"nested flow", "a: [b, §[c]]\n", "nested"},
		{"nested flow in a mapping", "a: {b: §{c: d}}\n", "nested"},
		{"multi-line flow", "a: [b,§\n  c]\n", "same line"},
		{"comment inside flow", "a: [b §# c\n", "same line"},
		{"flow mapping in a flow list", "a: [b§: c]\n", "flow list"},
		{"flow key with no value", "a: {b§}\n", "no value"},
		{"empty flow entry", "a: [b, §]\n", "expected a value"},
		{"text after a flow list", "a: [b] §c\n", "after"},
		{"unknown escape", `a: "x§\q"` + "\n", "escape"},
		{"lone surrogate", `a: "§\ud800"` + "\n", "surrogate"},
		{"short unicode escape", `a: "§\u12"` + "\n", "escape"},
		{"unclosed double quote", "a: §\"b\n", "same line"},
		{"unclosed single quote", "a: §'b\n", "same line"},
		{"text after a quoted value", "a: \"b\" §c\n", "after"},
		{"comment without space after a quoted value", "a: 'x'§#c\n", "after"},
		{"comment without space after a flow list", "a: [b]§#c\n", "after"},
		{"comment without space after a flow mapping", "a: {b: c}§#c\n", "after"},
		{"a quoted scalar root", "§\"hello\"\n", "mapping"},
		{"a single-quoted scalar root", "§'hello' # c\n", "mapping"},
		{"colon space inside a value", "a: b§: c\n", "quote"},
		{"colon at the end of a value", "a: b§:\n", "quote"},
		{"a bare scalar in a mapping", "a: b\n§c\n", "key"},
		{"a list item in a mapping", "a: b\n§- c\n", "list item"},
		{"a key in a list", "- a\n§b: c\n", "key"},
		{"a scalar root", "§hello\n", "mapping"},
		{"a list on the dash line of another", "- §- a\n", "own line"},
		{"value after a nested key", "a: §- b\n", "list item"},
		{"indentation indicator", "a: |§2\n  x\n", "indentation indicator"},
		{"text after a literal indicator", "a: |§x\n", "after"},
		{"over-indented leading blank line in a literal", "a: |\n§     \n  x\n", "blank line"},
		{"reserved indicator", "a: §@b\n", "reserved"},
		{"directive", "§%YAML 1.2\n", "directive"},
		{"missing key", "§: b\n", "key"},
		{"flow collection as a key", "§[a]: b\n", "key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, offs := marked(tc.doc)
			if len(offs) != 1 {
				t.Fatalf("test bug: %d markers", len(offs))
			}
			n, err := Parse([]byte(doc))
			if err == nil {
				t.Fatalf("Parse(%q) = %s, want an error", doc, dump(n))
			}
			if n != nil {
				t.Errorf("Parse returned a tree with an error")
			}
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("error %T %v is not an *Error", err, err)
			}
			if !strings.Contains(e.Msg, tc.msg) {
				t.Errorf("message %q does not contain %q", e.Msg, tc.msg)
			}
			if e.Off != offs[0] {
				t.Errorf("offset %d (%q), want %d (%q)", e.Off, doc[min(e.Off, len(doc)):], offs[0], doc[offs[0]:])
			}
			if !strings.HasPrefix(err.Error(), "yamlite: ") {
				t.Errorf("Error() = %q, want the package prefix", err.Error())
			}
		})
	}
}

func TestParseLimits(t *testing.T) {
	// 64 levels are fine; 65 are not.
	deep := func(levels int) string {
		var b strings.Builder
		for i := range levels - 1 {
			b.WriteString(strings.Repeat(" ", i) + "k:\n")
		}
		b.WriteString(strings.Repeat(" ", levels-1) + "k: v\n")
		return b.String()
	}
	if _, err := Parse([]byte(deep(MaxDepth))); err != nil {
		t.Errorf("depth %d: %v", MaxDepth, err)
	}
	_, err := Parse([]byte(deep(MaxDepth + 1)))
	var e *Error
	if !errors.As(err, &e) || !strings.Contains(e.Msg, "deeper") {
		t.Errorf("depth %d: %v, want a nesting error", MaxDepth+1, err)
	}
	// Deep nesting through list dashes and flow collections counts too.
	var b strings.Builder
	for i := range MaxDepth + 1 {
		b.WriteString(strings.Repeat(" ", 2*i) + "-\n")
	}
	b.WriteString(strings.Repeat(" ", 2*(MaxDepth+1)) + "- x\n")
	if _, err := Parse([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "deeper") {
		t.Errorf("deep list: %v, want a nesting error", err)
	}

	big := "a: " + strings.Repeat("x", MaxSize) + "\n"
	_, err = Parse([]byte(big))
	if !errors.As(err, &e) || !strings.Contains(e.Msg, "larger") || e.Off != MaxSize {
		t.Errorf("big input: %v, want a size error at %d", err, MaxSize)
	}
}

func TestParseIsDeterministicAndOwnsItsStrings(t *testing.T) {
	src := []byte("a: b\nc:\n  - d\n  - e: f\n")
	n1, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	want := dump(n1)
	for i := range src {
		src[i] = 'z'
	}
	if got := dump(n1); got != want {
		t.Errorf("changing the input changed the tree: %s, was %s", got, want)
	}
}

func TestErrorString(t *testing.T) {
	e := &Error{Off: 7, Msg: "bad"}
	if got := e.Error(); got != "yamlite: offset 7: bad" {
		t.Errorf("Error() = %q", got)
	}
}
