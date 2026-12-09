// Package scrub masks the values of a run's env.secret variables in what
// jackstay records: a stage's stdout and stderr, an agent's tool calls,
// artifacts, notes, summaries and questions. Each value is replaced by
// "[env.secret NAME]", so the journal, the blob store and the attempt files
// that outlive the run's env.json never hold it.
//
// Matching is exact: only values the workflow names in env.secret, and only
// those at least MinLen bytes long, since a shorter one turns up inside
// ordinary text. A value with line breaks is matched whole and line by line
// (each line of MinLen bytes or more), so a key printed with other line
// endings is still caught, and in the escaped form JSON gives it. At any
// position the longest value wins, so a secret that contains another is
// replaced whole.
package scrub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
)

// MinLen is the shortest value that is scrubbed, in bytes.
const MinLen = 8

// Placeholder is what replaces a value of the variable name.
func Placeholder(name string) string { return "[env.secret " + name + "]" }

// Counts is how many values were replaced, by variable name.
type Counts map[string]int

// Add adds o to c.
func (c Counts) Add(o Counts) {
	for k, n := range o {
		c[k] += n
	}
}

type pattern struct {
	val  []byte
	repl []byte
	name string
}

// Scrubber replaces secret values. A nil or empty Scrubber changes nothing.
type Scrubber struct {
	pats   []pattern // longest first
	maxLen int
}

// New returns a Scrubber for the variables names in vars, and the names
// whose value is set but shorter than MinLen, which it leaves alone.
func New(vars map[string]string, names []string) (*Scrubber, []string) {
	s := &Scrubber{}
	seen := map[string]bool{}
	add := func(v, name string) {
		if len(v) < MinLen || seen[v] {
			return
		}
		seen[v] = true
		s.pats = append(s.pats, pattern{val: []byte(v), repl: []byte(Placeholder(name)), name: name})
		s.maxLen = max(s.maxLen, len(v))
	}
	for _, name := range slices.Sorted(slices.Values(uniq(names))) {
		v := vars[name]
		if len(v) < MinLen {
			continue
		}
		forms := []string{v}
		if strings.ContainsAny(v, "\r\n") {
			for l := range strings.SplitSeq(strings.ReplaceAll(v, "\r\n", "\n"), "\n") {
				forms = append(forms, strings.TrimSuffix(l, "\r"))
			}
		}
		for _, f := range forms {
			add(f, name)
			if j := jsonForm(f); j != f {
				add(j, name)
			}
		}
	}
	slices.SortStableFunc(s.pats, func(a, b pattern) int { return len(b.val) - len(a.val) })
	return s, Short(vars, names)
}

// Short returns, sorted, the names whose value in vars is set but shorter
// than MinLen: what New does not scrub.
func Short(vars map[string]string, names []string) []string {
	var out []string
	for _, name := range uniq(names) {
		if v := vars[name]; v != "" && len(v) < MinLen {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func uniq(names []string) []string {
	m := map[string]bool{}
	var out []string
	for _, n := range names {
		if !m[n] {
			m[n] = true
			out = append(out, n)
		}
	}
	return out
}

// jsonForm is v as it appears inside a JSON string written by
// encoding/json (which escapes <, > and &, too).
func jsonForm(v string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	return string(b[1 : len(b)-1])
}

// Load reads a run's env.json at path, as the daemon wrote it, and returns
// a Scrubber for its variables names. A missing file gives an empty
// Scrubber: the run is sealed and its outputs were scrubbed already.
func Load(path string, names []string) (*Scrubber, error) {
	if len(names) == 0 {
		return &Scrubber{}, nil
	}
	b, err := fsread.Read(path, 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return &Scrubber{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scrub: %w", err)
	}
	var vars map[string]string
	if err := json.Unmarshal(b, &vars); err != nil {
		return nil, fmt.Errorf("scrub: %s: %w", path, err)
	}
	s, _ := New(vars, names)
	return s, nil
}

// Empty reports whether s replaces nothing.
func (s *Scrubber) Empty() bool { return s == nil || len(s.pats) == 0 }

// next finds the first value in b at or after from: the earliest, and the
// longest of those that start there.
func (s *Scrubber) next(b []byte, from int) (int, *pattern) {
	pos, best := -1, (*pattern)(nil)
	for i := range s.pats {
		p := &s.pats[i]
		j := bytes.Index(b[from:], p.val)
		if j >= 0 && (pos < 0 || from+j < pos) {
			pos, best = from+j, p
		}
	}
	return pos, best
}

// scan writes b to w with every value replaced, up to the point after
// which a value could still be completed by more input (all of it if
// final), and returns how far it got.
func (s *Scrubber) scan(w *bytes.Buffer, b []byte, final bool, c Counts) int {
	cut := len(b)
	if !final {
		cut = len(b) - (s.maxLen - 1)
	}
	i := 0
	for {
		pos, p := s.next(b, i)
		if p == nil || pos >= cut {
			break
		}
		w.Write(b[i:pos])
		w.Write(p.repl)
		c[p.name]++
		i = pos + len(p.val)
	}
	if cut < i {
		cut = i
	}
	w.Write(b[i:cut])
	return cut
}

// Bytes returns b with every value replaced, and the counts. b is returned
// itself when nothing matched.
func (s *Scrubber) Bytes(b []byte) ([]byte, Counts) {
	c := Counts{}
	if s.Empty() {
		return b, c
	}
	var w bytes.Buffer
	s.scan(&w, b, true, c)
	if len(c) == 0 {
		return b, c
	}
	return w.Bytes(), c
}

// MaxLen is the length of the longest value s replaces: a reader that cuts
// a window out of a file reads MaxLen-1 bytes before it, so that Tail can
// find a value the cut runs through.
func (s *Scrubber) MaxLen() int {
	if s.Empty() {
		return 0
	}
	return s.maxLen
}

// Tail returns b[skip:] with every value replaced, where b[:skip] is
// context read before the part wanted. A value that starts in the context
// and ends after it is replaced whole, so no end of a value survives the
// cut; the rest of the context is dropped. Give skip at least MaxLen-1
// bytes of context, or all there is.
func (s *Scrubber) Tail(b []byte, skip int) []byte {
	skip = min(max(skip, 0), len(b))
	if s.Empty() {
		return b[skip:]
	}
	var w bytes.Buffer
	i := 0
	for {
		pos, p := s.next(b, i)
		if p == nil {
			break
		}
		end := pos + len(p.val)
		if end > skip {
			if pos > skip {
				w.Write(b[max(i, skip):pos])
			}
			w.Write(p.repl)
		}
		i = end
	}
	w.Write(b[max(i, skip):])
	return w.Bytes()
}

// String is Bytes for a string.
func (s *Scrubber) String(x string) (string, Counts) {
	if s.Empty() {
		return x, Counts{}
	}
	b, c := s.Bytes([]byte(x))
	return string(b), c
}

// JSON scrubs the JSON value b and returns valid JSON. A replacement made
// on the bytes that would break an escape sequence is done again on the
// decoded strings, keys included, and the value re-encoded.
func (s *Scrubber) JSON(b []byte) ([]byte, Counts) {
	out, c := s.Bytes(b)
	if len(c) == 0 || json.Valid(out) {
		return out, c
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return out, c // b was not JSON to begin with
	}
	c = Counts{}
	enc, err := json.Marshal(s.walk(v, c))
	if err != nil {
		return out, c
	}
	return enc, c
}

func (s *Scrubber) walk(v any, c Counts) any {
	switch x := v.(type) {
	case string:
		y, n := s.String(x)
		c.Add(n)
		return y
	case []any:
		for i := range x {
			x[i] = s.walk(x[i], c)
		}
		return x
	case map[string]any:
		m := make(map[string]any, len(x))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			nk, n := s.String(k)
			c.Add(n)
			m[nk] = s.walk(x[k], c)
		}
		return m
	}
	return v
}

// Copy copies src to dst with every value replaced, holding back only as
// much as the longest value needs. It returns how many bytes it read from
// src and the counts.
func (s *Scrubber) Copy(dst io.Writer, src io.Reader) (int64, Counts, error) {
	c := Counts{}
	if s.Empty() {
		n, err := io.Copy(dst, src)
		return n, c, err
	}
	var (
		read  int64
		carry []byte
		w     bytes.Buffer
		chunk = make([]byte, 32<<10)
	)
	for {
		n, err := src.Read(chunk)
		read += int64(n)
		final := errors.Is(err, io.EOF)
		if err != nil && !final {
			return read, c, err
		}
		carry = append(carry, chunk[:n]...)
		w.Reset()
		k := s.scan(&w, carry, final, c)
		if _, werr := dst.Write(w.Bytes()); werr != nil {
			return read, c, werr
		}
		carry = append(carry[:0], carry[k:]...)
		if final {
			return read, c, nil
		}
	}
}

// RewriteRun rewrites, scrubbed, the output files of every attempt under
// the run directory runDir: stdout.log, stderr.log and the tool calls the
// agent spooled in out/. Each is written aside, synced and renamed over the
// original, so it is safe to repeat after a crash. Files that are not
// regular are left alone, never followed.
func RewriteRun(runDir string, s *Scrubber) error {
	if s.Empty() {
		return nil
	}
	atts, err := os.ReadDir(filepath.Join(runDir, "attempts"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("scrub: %w", err)
	}
	for _, a := range atts {
		if !a.IsDir() {
			continue
		}
		dir := filepath.Join(runDir, "attempts", a.Name())
		paths := []string{filepath.Join(dir, shim.StdoutFile), filepath.Join(dir, shim.StderrFile)}
		spooled, _ := filepath.Glob(filepath.Join(dir, mcp.OutDir, "*.json"))
		paths = append(paths, spooled...)
		for _, p := range paths {
			if err := rewriteFile(p, s, strings.HasSuffix(p, ".json")); err != nil {
				return err
			}
		}
	}
	return nil
}

// rewriteFile scrubs the regular file at p in place, if it holds a value.
func rewriteFile(p string, s *Scrubber, asJSON bool) error {
	f, fi, err := fsread.Open(p)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fsread.ErrNotRegular):
		return nil
	case err != nil:
		return fmt.Errorf("scrub: %w", err)
	}
	defer f.Close()
	dir := filepath.Dir(p)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(p)+".scrub-*")
	if err != nil {
		return fmt.Errorf("scrub: %w", err)
	}
	defer os.Remove(tmp.Name()) // a no-op after the rename
	var c Counts
	if asJSON {
		var b []byte
		if b, err = io.ReadAll(f); err == nil {
			b, c = s.JSON(b)
			_, err = tmp.Write(b)
		}
	} else {
		_, c, err = s.Copy(tmp, f)
	}
	if err == nil {
		err = tmp.Chmod(fi.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("scrub: rewriting %s: %w", p, err)
	}
	if len(c) == 0 {
		return nil
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return fmt.Errorf("scrub: %w", err)
	}
	return journal.SyncDir(dir)
}
