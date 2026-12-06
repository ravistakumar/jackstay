package yamlite

import (
	"errors"
	"testing"
)

// FuzzParse checks that Parse never panics, that every refusal is an *Error
// with an offset inside the input, that every accepted tree's offsets are
// inside the input, and that parsing the same bytes twice gives the same
// result.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"", "a: b\n", "- a\n- b\n", "a:\n  - b: c\n    d: [e, 'f']\n  - {g: h}\n",
		"a: |\n  x\n\n  y\n", "a: |-\n  x\n", "a: |+\n  x\n\n", "a: \"\\u00e9 \\ud83d\\ude00\"\n",
		"a: 'it''s'\n", "\xef\xbb\xbfa: b\n", "a: b\r\nc: d\r\n", "---\na: b\n", "a: &x b\n", "a:\n\tb: c\n",
		"a: [b, [c]]\n", "a: [b,\n  c]\n", "a: 1\na: 2\n", "- - a\n", "-\n  -\n    -\n", "a: |2\n  x\n",
		"? a\n: b\n", "<<: a\n", "a: b: c\n", "a:\n", "\xff", "a: \"\\q\"\n", "  a: b\nc: d\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		n, err := Parse(data)
		n2, err2 := Parse(data)
		if err != nil {
			var e *Error
			if n != nil || !errors.As(err, &e) {
				t.Fatalf("Parse = %v, %T %v", n, err, err)
			}
			if e.Off < 0 || e.Off > len(data) || e.Msg == "" {
				t.Fatalf("bad error %+v for %d bytes", e, len(data))
			}
			if err2 == nil || err2.Error() != err.Error() {
				t.Fatalf("not deterministic: %v then %v", err, err2)
			}
			return
		}
		if err2 != nil || dump(n) != dump(n2) {
			t.Fatalf("not deterministic: %s then %v %v", dump(n), n2, err2)
		}
		for _, off := range offsets(n) {
			if off < 0 || off >= len(data) {
				t.Fatalf("offset %d outside %d bytes: %s", off, len(data), dump(n))
			}
		}
		if o1, o2 := offsets(n), offsets(n2); len(o1) != len(o2) {
			t.Fatalf("offsets differ: %v %v", o1, o2)
		}
	})
}
