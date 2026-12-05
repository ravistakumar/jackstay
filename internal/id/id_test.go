package id

import (
	"bytes"
	crand "crypto/rand"
	"errors"
	"math/big"
	"math/rand/v2"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

var shape = regexp.MustCompile(`^[a-z]{2,8}_[0-9a-hjkmnp-tv-z]{26}$`)

func TestNewHasPrefixedShape(t *testing.T) {
	for _, prefix := range []string{"run", "evt", "cmd", "ab", "abcdefgh"} {
		got := New(prefix)
		if !shape.MatchString(got) {
			t.Errorf("New(%q) = %q, does not match %v", prefix, got, shape)
		}
		if !strings.HasPrefix(got, prefix+"_") {
			t.Errorf("New(%q) = %q, missing prefix", prefix, got)
		}
		if len(got) != len(prefix)+1+26 {
			t.Errorf("New(%q) = %q, length %d", prefix, got, len(got))
		}
	}
}

func TestNewEmbedsCurrentTime(t *testing.T) {
	before := time.Now().Truncate(time.Millisecond)
	got := New("run")
	after := time.Now()
	_, ts, err := Parse(got)
	if err != nil {
		t.Fatalf("Parse(%q): %v", got, err)
	}
	if ts.Before(before) || ts.After(after) {
		t.Errorf("embedded time %v not within [%v, %v]", ts, before, after)
	}
}

func TestParseRoundTrip(t *testing.T) {
	times := []time.Time{
		time.UnixMilli(0),
		time.UnixMilli(1469918176385),
		time.Date(2026, 12, 5, 11, 54, 3, 987_000_000, time.UTC),
		time.UnixMilli(maxMillis),
	}
	for _, prefix := range []string{"run", "evt", "cmd", "xy", "abcdefgh"} {
		for _, want := range times {
			s := NewAt(prefix, want)
			gotPrefix, gotTime, err := Parse(s)
			if err != nil {
				t.Fatalf("Parse(%q): %v", s, err)
			}
			if gotPrefix != prefix {
				t.Errorf("Parse(%q) prefix = %q, want %q", s, gotPrefix, prefix)
			}
			if !gotTime.Equal(want.Truncate(time.Millisecond)) {
				t.Errorf("Parse(%q) time = %v, want %v", s, gotTime, want.Truncate(time.Millisecond))
			}
			if gotTime.Location() != time.UTC {
				t.Errorf("Parse(%q) location = %v, want UTC", s, gotTime.Location())
			}
		}
	}
}

// A published ULID, lowercased: the oklog/ulid README shows 1469918176385 ms
// encoding to 01ARYZ6S41 (the entropy part, TSV4RRFFQ69G5FAV, comes from the
// ULID specification's example).
const (
	knownMillis = 1469918176385
	knownBody   = "01aryz6s41tsv4rrffq69g5fav"
)

func TestKnownULID(t *testing.T) {
	_, ts, err := Parse("run_" + knownBody)
	if err != nil {
		t.Fatal(err)
	}
	if ts.UnixMilli() != knownMillis {
		t.Errorf("Parse = %d ms, want %d", ts.UnixMilli(), knownMillis)
	}
	if got := NewAt("run", time.UnixMilli(knownMillis))[len("run_"):][:timeChars]; got != knownBody[:timeChars] {
		t.Errorf("timestamp part = %q, want %q", got, knownBody[:timeChars])
	}
	if got := encode(knownMillis, entropyOf(t, knownBody[timeChars:])); got != knownBody {
		t.Errorf("encode = %q, want %q", got, knownBody)
	}
}

// encode is bit shuffling; reference computes the same thing with big-integer
// arithmetic, so the two share no logic.
func TestEncodeMatchesBigIntegerReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 5000 {
		var e [entropyBytes]byte
		for i := range e {
			e[i] = byte(rng.UintN(256))
		}
		ms := rng.Uint64N(maxMillis + 1)
		if got, want := encode(ms, e), reference(ms, e); got != want {
			t.Fatalf("encode(%d, %x) = %q, reference says %q", ms, e, got, want)
		}
	}
}

// reference encodes ms and entropy as one 128-bit integer in base 32 and
// translates Go's digit set (0-9a-v) to the Crockford alphabet.
func reference(ms uint64, entropy [entropyBytes]byte) string {
	n := new(big.Int).SetUint64(ms)
	n.Lsh(n, 8*entropyBytes)
	n.Or(n, new(big.Int).SetBytes(entropy[:]))
	digits := n.Text(32)
	digits = strings.Repeat("0", bodyChars-len(digits)) + digits
	out := []byte(digits)
	for i, c := range out {
		out[i] = alphabet[strings.IndexByte("0123456789abcdefghijklmnopqrstuv", c)]
	}
	return string(out)
}

// entropyOf decodes the 16-character entropy part of an ID back to 10 bytes.
func entropyOf(t *testing.T, chars string) [entropyBytes]byte {
	t.Helper()
	var goDigits []byte
	for i := range len(chars) {
		goDigits = append(goDigits, "0123456789abcdefghijklmnopqrstuv"[strings.IndexByte(alphabet, chars[i])])
	}
	n, ok := new(big.Int).SetString(string(goDigits), 32)
	if !ok {
		t.Fatalf("cannot decode %q", chars)
	}
	var e [entropyBytes]byte
	n.FillBytes(e[:])
	return e
}

func TestEncodeKnownValues(t *testing.T) {
	var zero, ones [entropyBytes]byte
	for i := range ones {
		ones[i] = 0xff
	}
	last := zero
	last[9] = 0xff
	tests := []struct {
		name    string
		ms      uint64
		entropy [entropyBytes]byte
		want    string
	}{
		{"zero", 0, zero, "00000000000000000000000000"},
		{"one ms", 1, zero, "00000000010000000000000000"},
		{"max ms", maxMillis, zero, "7zzzzzzzzz0000000000000000"},
		{"all ones", maxMillis, ones, "7zzzzzzzzzzzzzzzzzzzzzzzzz"},
		{"low entropy byte", 0, last, "0000000000000000000000007z"},
		{"entropy only", 0, ones, "0000000000zzzzzzzzzzzzzzzz"},
	}
	for _, tt := range tests {
		if got := encode(tt.ms, tt.entropy); got != tt.want {
			t.Errorf("%s: encode = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestSequentialIDsSortInCreationOrder(t *testing.T) {
	const n = 20000
	ids := make([]string, n)
	for i := range ids {
		ids[i] = New("evt")
	}
	assertStrictlyIncreasing(t, ids)
}

func TestSameMillisecondIDsSortInCreationOrder(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_123)
	ids := make([]string, 5000)
	for i := range ids {
		ids[i] = NewAt("evt", at)
	}
	assertStrictlyIncreasing(t, ids)
	for _, s := range ids {
		if _, ts, err := Parse(s); err != nil || !ts.Equal(at) {
			t.Fatalf("Parse(%q) = %v, %v; want %v", s, ts, err, at)
		}
	}
}

func TestIDsAcrossMillisecondsSortInTimeOrder(t *testing.T) {
	var ids []string
	for ms := int64(1_800_000_000_000); ms < 1_800_000_000_050; ms++ {
		for range 3 {
			ids = append(ids, NewAt("evt", time.UnixMilli(ms)))
		}
	}
	assertStrictlyIncreasing(t, ids)
}

func TestPrefixesShareOneSequence(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_456)
	a := NewAt("evt", at)
	b := NewAt("evt", at)
	if a[len("evt_"):] >= b[len("evt_"):] {
		t.Errorf("same-millisecond IDs not increasing: %q then %q", a, b)
	}
}

func TestIncrementCarriesAcrossBytes(t *testing.T) {
	rnd := &scripted{chunks: [][]byte{{0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff}}}
	g := &generator{rand: rnd}
	first := g.next(42)
	second := g.next(42)
	want := [entropyBytes]byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0}
	if first != [entropyBytes]byte{0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff} {
		t.Fatalf("first entropy = %v", first)
	}
	if second != want {
		t.Errorf("second entropy = %v, want %v", second, want)
	}
}

func TestEntropyOverflowDoesNotWrapToLowerID(t *testing.T) {
	all := bytes.Repeat([]byte{0xff}, entropyBytes)
	fresh := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 7}
	g := &generator{rand: &scripted{chunks: [][]byte{all, fresh}}}
	first := g.next(42)
	second := g.next(42)
	if second == ([entropyBytes]byte{}) {
		t.Fatalf("entropy wrapped to zero after %v", first)
	}
	if !bytes.Equal(second[:], fresh) {
		t.Errorf("second entropy = %v, want fresh draw %v", second, fresh)
	}
}

func TestNewAtClampsOutOfRangeTimes(t *testing.T) {
	tests := []struct {
		name string
		at   time.Time
		want int64
	}{
		{"zero time", time.Time{}, 0},
		{"before 1970", time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC), 0},
		{"far future", time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC), maxMillis},
		{"last representable millisecond", time.UnixMilli(maxMillis), maxMillis},
	}
	for _, tt := range tests {
		s := NewAt("run", tt.at)
		_, got, err := Parse(s)
		if err != nil {
			t.Errorf("%s: Parse(%q): %v", tt.name, s, err)
			continue
		}
		if got.UnixMilli() != tt.want {
			t.Errorf("%s: parsed time is %d ms, want %d", tt.name, got.UnixMilli(), tt.want)
		}
	}
}

// Within a millisecond IDs count up; a new millisecond starts from fresh
// randomness, which is what keeps two processes that made IDs in different
// milliseconds from ever producing the same one.
func TestNewMillisecondDrawsFreshRandomness(t *testing.T) {
	first := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	second := []byte{200, 190, 180, 170, 160, 150, 140, 130, 120, 110}
	g := &generator{rand: &scripted{chunks: [][]byte{first, second}}}
	if got := g.next(100); !bytes.Equal(got[:], first) {
		t.Fatalf("first entropy = %v, want %v", got, first)
	}
	if got := g.next(101); !bytes.Equal(got[:], second) {
		t.Errorf("entropy for a new millisecond = %v, want a fresh draw %v", got, second)
	}
}

// NewAt makes IDs for times the clock is not showing. It must not disturb the
// run of IDs New is making: if it did, a New in the same millisecond as an
// earlier New could draw fresh randomness and sort before it.
func TestNewAtDoesNotDisturbNew(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_500)
	first := []byte{0x80, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	elsewhere := []byte{0x70, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	lower := []byte{0x01, 1, 2, 3, 4, 5, 6, 7, 8, 9} // what a stray fresh draw would give
	g := &generator{
		rand: &scripted{chunks: [][]byte{first, elsewhere, lower}},
		now:  func() time.Time { return now },
	}

	ms, e1 := g.nextNow()
	g.next(ms - 1000) // an older time, as when an ID is derived from a recorded timestamp
	ms2, e2 := g.nextNow()
	if ms2 != ms {
		t.Fatalf("clock moved: %d then %d", ms, ms2)
	}
	if bytes.Compare(e1[:], e2[:]) >= 0 {
		t.Errorf("New after NewAt(older) drew %x, which does not sort after the earlier New's %x", e2, e1)
	}
}

// The reverse also holds: a New must not take NewAt's place when the clock is
// behind the time NewAt was given.
func TestNewDoesNotDisturbNewAtInThePast(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_500)
	g := &generator{rand: crand.Reader, now: func() time.Time { return now }}
	past := uint64(now.UnixMilli()) - 1000
	var got [][entropyBytes]byte
	for range 200 {
		got = append(got, g.next(past))
		g.nextNow()
	}
	for i := 1; i < len(got); i++ {
		if bytes.Compare(got[i-1][:], got[i][:]) >= 0 {
			t.Fatalf("NewAt IDs for one past millisecond do not increase at %d: %x then %x", i, got[i-1], got[i])
		}
	}
}

// Repeated NewAt calls for one older millisecond keep counting up, even though
// New has moved on past it.
func TestNewAtInThePastKeepsItsOwnOrder(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_500)
	g := &generator{rand: crand.Reader, now: func() time.Time { return now }}
	g.nextNow()
	past := uint64(now.UnixMilli()) - 1000
	var prev [entropyBytes]byte
	for i := range 1000 {
		e := g.next(past)
		if i > 0 && bytes.Compare(prev[:], e[:]) >= 0 {
			t.Fatalf("entropy %d (%x) does not sort after %x", i, e, prev)
		}
		prev = e
	}
}

// New and NewAt share a sequence within a millisecond, whichever is called
// first.
func TestNewAndNewAtShareAMillisecond(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_500)
	start := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xfe}
	g := &generator{rand: &scripted{chunks: [][]byte{start}}, now: func() time.Time { return now }}
	ms, e1 := g.nextNow()
	e2 := g.next(ms)
	_, e3 := g.nextNow()
	e4 := g.next(ms)
	for i, pair := range [][2][entropyBytes]byte{{e1, e2}, {e2, e3}, {e3, e4}} {
		if bytes.Compare(pair[0][:], pair[1][:]) >= 0 {
			t.Errorf("step %d: %x does not sort before %x", i, pair[0], pair[1])
		}
	}
}

// A NewAt for the far future must not stop New from counting up.
func TestNewAtInTheFutureDoesNotPoisonNew(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_500)
	g := &generator{rand: crand.Reader, now: func() time.Time { return now }}
	g.next(maxMillis)
	var prev [entropyBytes]byte
	for i := range 1000 {
		_, e := g.nextNow()
		if i > 0 && bytes.Compare(prev[:], e[:]) >= 0 {
			t.Fatalf("New entropy %d (%x) does not sort after %x", i, e, prev)
		}
		prev = e
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	const body = "01arz3ndektsv4rrffq69g5fav"
	tests := map[string]string{
		"empty":                 "",
		"no separator":          "run01arz3ndektsv4rrffq69g5fav",
		"no prefix":             "_" + body,
		"prefix too short":      "r_" + body,
		"prefix too long":       "abcdefghi_" + body,
		"uppercase prefix":      "Run_" + body,
		"digit in prefix":       "ru1_" + body,
		"dash in prefix":        "ru-n_" + body,
		"non-ascii prefix":      "rün_" + body,
		"second underscore":     "run__" + body,
		"underscore in prefix":  "a_b_" + body,
		"empty body":            "run_",
		"short body":            "run_" + body[:25],
		"long body":             "run_" + body + "0",
		"uppercase body":        "run_" + strings.ToUpper(body),
		"letter i":              "run_" + "i" + body[1:],
		"letter l":              "run_" + "l" + body[1:],
		"letter o":              "run_" + "o" + body[1:],
		"letter u":              "run_" + "u" + body[1:],
		"punctuation in body":   "run_" + body[:13] + "-" + body[14:],
		"space in body":         "run_" + body[:13] + " " + body[14:],
		"nul in body":           "run_" + body[:13] + "\x00" + body[14:],
		"non-ascii in body":     "run_" + body[:13] + "é" + body[15:],
		"leading space":         " run_" + body,
		"trailing newline":      "run_" + body + "\n",
		"timestamp overflow 8":  "run_8" + body[1:],
		"timestamp overflow zz": "run_zzzzzzzzzz" + body[10:],
	}
	for name, in := range tests {
		prefix, ts, err := Parse(in)
		if err == nil {
			t.Errorf("%s: Parse(%q) = %q, %v, nil; want error", name, in, prefix, ts)
			continue
		}
		if !strings.HasPrefix(err.Error(), "id: ") {
			t.Errorf("%s: error %q lacks the id: prefix", name, err)
		}
		if prefix != "" || !ts.IsZero() {
			t.Errorf("%s: Parse returned values with an error: %q, %v", name, prefix, ts)
		}
	}
}

func TestNewPanicsOnMalformedPrefix(t *testing.T) {
	for _, prefix := range []string{"", "r", "Run", "run_", "abcdefghi", "ru1"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("New(%q) did not panic", prefix)
				}
			}()
			New(prefix)
		}()
	}
}

func TestConcurrentIDsAreUniqueAndValid(t *testing.T) {
	const workers, each = 16, 2000
	results := make([][]string, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids := make([]string, each)
			for i := range ids {
				ids[i] = New("evt")
			}
			results[w] = ids
		}()
	}
	wg.Wait()

	seen := make(map[string]struct{}, workers*each)
	for w, ids := range results {
		// One goroutine's own IDs are made in sequence, so they must sort.
		assertStrictlyIncreasing(t, ids)
		for _, s := range ids {
			if _, dup := seen[s]; dup {
				t.Fatalf("worker %d: duplicate ID %q", w, s)
			}
			seen[s] = struct{}{}
			if _, _, err := Parse(s); err != nil {
				t.Fatalf("Parse(%q): %v", s, err)
			}
		}
	}
}

func TestConcurrentSameMillisecondIDsAreUnique(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_789)
	const workers, each = 8, 1000
	results := make([][]string, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids := make([]string, each)
			for i := range ids {
				ids[i] = NewAt("cmd", at)
			}
			results[w] = ids
		}()
	}
	wg.Wait()

	var all []string
	for _, ids := range results {
		assertStrictlyIncreasing(t, ids)
		all = append(all, ids...)
	}
	sort.Strings(all)
	assertStrictlyIncreasing(t, all) // strictly: no duplicates anywhere
}

// A goroutine that read the clock and was then descheduled must not come back
// with a stale millisecond and reset the sequence under later IDs. Reading the
// clock inside the lock rules that out; this pins it.
func TestNewReadsTheClockWhileHoldingTheLock(t *testing.T) {
	fixed := time.UnixMilli(1_800_000_000_000)
	g := &generator{rand: &scripted{chunks: [][]byte{make([]byte, entropyBytes)}}}
	g.now = func() time.Time {
		if g.mu.TryLock() {
			g.mu.Unlock()
			t.Error("clock read without holding the generator lock")
		}
		return fixed
	}
	ms1, e1 := g.nextNow()
	ms2, e2 := g.nextNow()
	if ms1 != uint64(fixed.UnixMilli()) || ms2 != ms1 {
		t.Errorf("times = %d, %d; want both %d", ms1, ms2, fixed.UnixMilli())
	}
	if bytes.Compare(e1[:], e2[:]) >= 0 {
		t.Errorf("second entropy %x does not follow first %x", e2, e1)
	}
}

func TestRandomnessFailureIsFatal(t *testing.T) {
	g := &generator{rand: &scripted{err: errors.New("entropy exhausted")}}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("next did not panic when the random source failed")
		}
		if msg, _ := r.(string); !strings.HasPrefix(msg, "id: ") {
			t.Errorf("panic value %v lacks the id: prefix", r)
		}
	}()
	g.next(1)
}

func assertStrictlyIncreasing(t *testing.T, ids []string) {
	t.Helper()
	for i := 1; i < len(ids); i++ {
		if ids[i-1] >= ids[i] {
			t.Fatalf("ids[%d] = %q is not before ids[%d] = %q", i-1, ids[i-1], i, ids[i])
		}
	}
}

// scripted is a random source that hands out fixed chunks, one per Read.
type scripted struct {
	chunks [][]byte
	err    error
}

func (s *scripted) Read(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	if len(s.chunks) == 0 {
		return 0, errors.New("scripted source exhausted")
	}
	c := s.chunks[0]
	s.chunks = s.chunks[1:]
	return copy(p, c), nil
}
