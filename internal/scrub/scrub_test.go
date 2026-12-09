package scrub

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func mustNew(t *testing.T, vars map[string]string, names ...string) *Scrubber {
	t.Helper()
	s, _ := New(vars, names)
	return s
}

func TestBytesReplacesValue(t *testing.T) {
	s := mustNew(t, map[string]string{"TOKEN": "hunter2-very-secret", "PATH": "/bin"}, "TOKEN")
	out, c := s.Bytes([]byte("token=hunter2-very-secret; again hunter2-very-secret\n"))
	if want := "token=[env.secret TOKEN]; again [env.secret TOKEN]\n"; string(out) != want {
		t.Fatalf("got %q, want %q", out, want)
	}
	if c["TOKEN"] != 2 || len(c) != 1 {
		t.Fatalf("counts %v", c)
	}
}

func TestOnlyNamedVariablesAreScrubbed(t *testing.T) {
	s := mustNew(t, map[string]string{"TOKEN": "hunter2-very-secret", "HOME": "/home/someone-long"}, "TOKEN")
	out, _ := s.Bytes([]byte("/home/someone-long"))
	if string(out) != "/home/someone-long" {
		t.Fatalf("a variable not named secret was scrubbed: %q", out)
	}
}

func TestShortAndUnsetValuesAreSkipped(t *testing.T) {
	s, short := New(map[string]string{"PIN": "1234567", "TOKEN": "12345678", "EMPTY": ""}, []string{"PIN", "TOKEN", "EMPTY", "UNSET"})
	if len(short) != 1 || short[0] != "PIN" {
		t.Fatalf("short = %v, want [PIN]", short)
	}
	out, _ := s.Bytes([]byte("1234567 12345678"))
	if string(out) != "1234567 [env.secret TOKEN]" {
		t.Fatalf("got %q", out)
	}
}

func TestShortNamesHelper(t *testing.T) {
	got := Short(map[string]string{"A": "short", "B": "long-enough", "C": ""}, []string{"B", "A", "C"})
	if len(got) != 1 || got[0] != "A" {
		t.Fatalf("Short = %v", got)
	}
}

func TestLongestValueWins(t *testing.T) {
	s := mustNew(t, map[string]string{"INNER": "abcdefgh", "OUTER": "xxabcdefghyy"}, "INNER", "OUTER")
	out, c := s.Bytes([]byte("[xxabcdefghyy] [abcdefgh]"))
	if string(out) != "[[env.secret OUTER]] [[env.secret INNER]]" {
		t.Fatalf("got %q", out)
	}
	if c["OUTER"] != 1 || c["INNER"] != 1 {
		t.Fatalf("counts %v", c)
	}
}

func TestMultiLineValueWholeAndByLine(t *testing.T) {
	key := "-----BEGIN KEY-----\nAAAABBBBCCCC\nshort\n-----END KEY-----"
	s := mustNew(t, map[string]string{"KEY": key}, "KEY")
	out, _ := s.Bytes([]byte("whole:" + key + "|"))
	if string(out) != "whole:[env.secret KEY]|" {
		t.Fatalf("whole: got %q", out)
	}
	crlf := strings.ReplaceAll(key, "\n", "\r\n")
	out, _ = s.Bytes([]byte(crlf))
	if bytes.Contains(out, []byte("AAAABBBBCCCC")) {
		t.Fatalf("a line of the value survived: %q", out)
	}
	if !bytes.Contains(out, []byte("short")) {
		t.Fatalf("a line under the minimum was scrubbed: %q", out)
	}
}

func TestJSONEscapedFormIsScrubbed(t *testing.T) {
	val := `pa"ss<word>&more`
	s := mustNew(t, map[string]string{"PW": val}, "PW")
	b, _ := json.Marshal(map[string]string{"text": "x " + val + " y"})
	out, c := s.JSON(b)
	if c["PW"] != 1 {
		t.Fatalf("counts %v in %s", c, out)
	}
	var m map[string]string
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, out)
	}
	if m["text"] != "x [env.secret PW] y" {
		t.Fatalf("got %q", m["text"])
	}
}

func TestJSONStaysValid(t *testing.T) {
	// The raw value ends in a backslash; inside JSON it is escaped, and a
	// line of it could match across an escape.
	val := "abcdefgh\\"
	s := mustNew(t, map[string]string{"V": val}, "V")
	b, _ := json.Marshal(map[string]any{"a": val, "b": []any{"q" + val + "\"", 1.5}})
	out, _ := s.JSON(b)
	if !json.Valid(out) {
		t.Fatalf("not valid JSON: %s", out)
	}
	if bytes.Contains(out, []byte("abcdefgh")) {
		t.Fatalf("value survived: %s", out)
	}
}

func TestJSONWalkScrubsKeysAndKeepsNumbers(t *testing.T) {
	val := "secretkey\\"
	s := mustNew(t, map[string]string{"V": val}, "V")
	in := []byte(`{"x":` + string(mustJSON(val)) + `,"n":12345678901234567890,"` + `kA` + `":1}`)
	// Force the walk: make the byte pass produce invalid JSON by matching the
	// raw value (which ends in a backslash) inside an escape.
	in = append(in[:len(in)-1], []byte(`,"raw":"`+strings.ReplaceAll(val, `\`, `\\`)+`"}`)...)
	out, _ := s.JSON(in)
	if !json.Valid(out) || bytes.Contains(out, []byte("secretkey")) {
		t.Fatalf("got %s", out)
	}
	if !bytes.Contains(out, []byte("12345678901234567890")) {
		t.Fatalf("a number was rewritten: %s", out)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestCopyMatchesBytesAcrossChunks(t *testing.T) {
	s := mustNew(t, map[string]string{"A": "abcdefghij", "B": "abcdefghijklmnop", "C": "zzzzzzzz"}, "A", "B", "C")
	in := strings.Repeat("..abcdefghij..abcdefghijklmnop..zzzzzzzzz.abcdefghi", 500)
	want, wantC := s.Bytes([]byte(in))
	for _, r := range []struct {
		name string
		rd   func() *strings.Reader
	}{{"whole", func() *strings.Reader { return strings.NewReader(in) }}} {
		var out bytes.Buffer
		read, c, err := s.Copy(&out, iotest.OneByteReader(r.rd()))
		if err != nil {
			t.Fatal(err)
		}
		if read != int64(len(in)) {
			t.Fatalf("%s: read %d, want %d", r.name, read, len(in))
		}
		if out.String() != string(want) {
			t.Fatalf("%s: stream differs from Bytes", r.name)
		}
		if c["A"] != wantC["A"] || c["B"] != wantC["B"] || c["C"] != wantC["C"] {
			t.Fatalf("%s: counts %v, want %v", r.name, c, wantC)
		}
	}
	var out bytes.Buffer
	if _, _, err := s.Copy(&out, iotest.HalfReader(strings.NewReader(in))); err != nil || out.String() != string(want) {
		t.Fatalf("half reader: err %v, equal %v", err, out.String() == string(want))
	}
}

func TestNilScrubberPassesThrough(t *testing.T) {
	var s *Scrubber
	out, c := s.Bytes([]byte("anything"))
	if string(out) != "anything" || len(c) != 0 {
		t.Fatalf("got %q %v", out, c)
	}
	var buf bytes.Buffer
	n, _, err := s.Copy(&buf, strings.NewReader("abc"))
	if err != nil || n != 3 || buf.String() != "abc" {
		t.Fatalf("copy: %d %v %q", n, err, buf.String())
	}
	if !s.Empty() {
		t.Fatal("nil scrubber not empty")
	}
}

func TestLoadReadsEnvFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "env.json")
	if err := os.WriteFile(p, []byte(`{"TOKEN":"hunter2-very-secret","PATH":"/bin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(p, []string{"TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := s.String("hunter2-very-secret"); out != "[env.secret TOKEN]" {
		t.Fatalf("got %q", out)
	}
	s, err = Load(filepath.Join(dir, "missing.json"), []string{"TOKEN"})
	if err != nil || !s.Empty() {
		t.Fatalf("missing file: %v, empty %v", err, s.Empty())
	}
}

func TestRewriteRun(t *testing.T) {
	run := t.TempDir()
	att := filepath.Join(run, "attempts", "build.1.1")
	if err := os.MkdirAll(filepath.Join(att, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"stdout.log":    "echo hunter2-very-secret\n",
		"stderr.log":    "+ curl -H hunter2-very-secret\n",
		"out/0001.json": `{"args":{"text":"hunter2-very-secret"}}`,
		"prompt.md":     "hunter2-very-secret stays: not output",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(att, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := mustNew(t, map[string]string{"TOKEN": "hunter2-very-secret"}, "TOKEN")
	for i := 0; i < 2; i++ { // idempotent
		if err := RewriteRun(run, s); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"stdout.log", "stderr.log", "out/0001.json"} {
		b, err := os.ReadFile(filepath.Join(att, name))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte("hunter2")) || !bytes.Contains(b, []byte("[env.secret TOKEN]")) {
			t.Fatalf("%s: %q", name, b)
		}
		fi, _ := os.Stat(filepath.Join(att, name))
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: mode %v", name, fi.Mode().Perm())
		}
	}
	if !json.Valid(must(os.ReadFile(filepath.Join(att, "out", "0001.json")))) {
		t.Fatal("out file is no longer JSON")
	}
	// A link is not followed.
	target := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(target, []byte("hunter2-very-secret"), 0o600)
	os.Remove(filepath.Join(att, "stdout.log"))
	if err := os.Symlink(target, filepath.Join(att, "stdout.log")); err != nil {
		t.Fatal(err)
	}
	if err := RewriteRun(run, s); err != nil {
		t.Fatal(err)
	}
	if string(must(os.ReadFile(target))) != "hunter2-very-secret" {
		t.Fatal("followed a link out of the attempt directory")
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// TestTailMasksAValueThatStraddlesTheCut: a tail read from the middle of
// a file must not keep the end of a value whose start was cut off.
func TestTailMasksAValueThatStraddlesTheCut(t *testing.T) {
	s := mustNew(t, map[string]string{"TOKEN": "hunter2-very-secret"}, "TOKEN")
	b := []byte("xx hunter2-very-secret yy hunter2-very-secret")
	for skip := 0; skip <= len(b); skip++ {
		got := string(s.Tail(b, skip))
		if strings.Contains(got, "secret") && !strings.Contains(got, "[env.secret") {
			t.Fatalf("skip %d: %q keeps part of the value", skip, got)
		}
		for _, frag := range []string{"very-secret", "ry-secret", "-secret"} {
			if strings.Contains(strings.ReplaceAll(got, "[env.secret TOKEN]", ""), frag) {
				t.Fatalf("skip %d: %q keeps %q", skip, got, frag)
			}
		}
	}
	if got := string(s.Tail(b, 3)); got != "[env.secret TOKEN] yy [env.secret TOKEN]" {
		t.Fatalf("skip 3: %q", got)
	}
	if got := string(s.Tail(b, 10)); got != "[env.secret TOKEN] yy [env.secret TOKEN]" {
		t.Fatalf("skip 10: a straddling value is replaced whole: %q", got)
	}
	if got := string(s.Tail(b, 23)); got != "yy [env.secret TOKEN]" {
		t.Fatalf("skip 23: %q", got)
	}
	var none *Scrubber
	if got := string(none.Tail(b, 3)); got != string(b[3:]) || none.MaxLen() != 0 {
		t.Fatalf("nil: %q", got)
	}
}
