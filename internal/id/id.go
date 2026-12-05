// Package id makes the prefixed identifiers jackstay puts on runs, journal
// events and commands.
//
// An ID looks like "run_01kf3x7q9p2m4n6r8s0t1v3w5y": a short lowercase prefix
// saying what kind of thing it names, an underscore, and a 26-character ULID
// in lowercase Crockford base32 (48 bits of millisecond time, then 80 bits of
// randomness). Because the time comes first, IDs made later sort later, which
// keeps directory listings and logs in creation order. Within one process IDs
// made in the same millisecond still increase: the random part of the next ID
// is the previous one plus one.
//
// The package validates the shape of a prefix but keeps no list of them; the
// callers own the vocabulary ("run", "evt", "cmd").
package id

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const (
	// alphabet is Crockford's base32 in lowercase: no i, l, o or u, so an ID
	// read aloud or typed from a screenshot is hard to get wrong.
	alphabet = "0123456789abcdefghjkmnpqrstvwxyz"

	timeChars    = 10 // 50 bits on the wire, 48 of them used
	entropyBytes = 10 // 80 bits
	bodyChars    = 26 // timeChars + 16 characters of randomness

	// maxMillis is the largest time a ULID holds: 2^48-1 ms, the year 10889.
	maxMillis = 1<<48 - 1

	minPrefix, maxPrefix = 2, 8
)

// New returns prefix + "_" + a ULID for the current time. It is safe for
// concurrent use. IDs sort in the order New returned them, including those
// returned within one millisecond, unless the system clock steps backwards:
// an ID carries the time it was made, so it then sorts before earlier ones.
//
// New panics if prefix is not 2 to 8 lowercase ASCII letters, because the ID
// it would return could never be parsed again; prefixes are program
// constants, so that is a bug in the caller.
func New(prefix string) string {
	mustBeValid(prefix)
	ms, entropy := std.nextNow()
	return prefix + "_" + encode(ms, entropy)
}

// NewAt is New for the time t, for tests and for deriving an ID from a
// recorded time. A t before 1970 or after the year 10889 is clamped to the
// nearest time a ULID can hold.
//
// All prefixes share one sequence: of two IDs made for the same millisecond,
// the one made second sorts second, whatever their prefixes. Making an ID for
// some other time leaves that alone: a NewAt for an older time does not make a
// later New sort before an earlier one.
func NewAt(prefix string, t time.Time) string {
	mustBeValid(prefix)
	ms := millis(t)
	return prefix + "_" + encode(ms, std.next(ms))
}

// millis is t in milliseconds since the Unix epoch, clamped to what 48 bits
// hold.
func millis(t time.Time) uint64 {
	ms := t.UnixMilli()
	switch {
	case ms < 0:
		return 0
	case ms > maxMillis:
		return maxMillis
	}
	return uint64(ms)
}

func mustBeValid(prefix string) {
	if !validPrefix(prefix) {
		panic(fmt.Sprintf("id: malformed prefix %q (want %d to %d lowercase letters)", prefix, minPrefix, maxPrefix))
	}
}

// Parse splits an ID made by New into its prefix and the time it embeds, in
// UTC with millisecond precision. It checks the shape only: a prefix of 2 to 8
// lowercase letters, an underscore, and exactly 26 characters of the lowercase
// Crockford alphabet whose time part fits in 48 bits.
func Parse(s string) (prefix string, t time.Time, err error) {
	sep := strings.IndexByte(s, '_')
	if sep < 0 {
		return "", time.Time{}, fmt.Errorf("id: %q has no prefix separator", s)
	}
	prefix, body := s[:sep], s[sep+1:]
	if !validPrefix(prefix) {
		return "", time.Time{}, fmt.Errorf("id: %q has a malformed prefix (want %d to %d lowercase letters)", s, minPrefix, maxPrefix)
	}
	if len(body) != bodyChars {
		return "", time.Time{}, fmt.Errorf("id: %q has %d characters after the prefix, want %d", s, len(body), bodyChars)
	}
	var ms uint64
	for i := range len(body) {
		v := strings.IndexByte(alphabet, body[i])
		if v < 0 {
			return "", time.Time{}, fmt.Errorf("id: %q has a character outside the Crockford alphabet at position %d", s, sep+1+i)
		}
		if i < timeChars {
			ms = ms<<5 | uint64(v)
		}
	}
	if ms > maxMillis {
		return "", time.Time{}, fmt.Errorf("id: %q has a time beyond 48 bits", s)
	}
	return prefix, time.UnixMilli(int64(ms)).UTC(), nil
}

func validPrefix(p string) bool {
	if len(p) < minPrefix || len(p) > maxPrefix {
		return false
	}
	for i := range len(p) {
		if p[i] < 'a' || p[i] > 'z' {
			return false
		}
	}
	return true
}

// encode writes the 128-bit ULID (48-bit big-endian time, then the entropy)
// as 26 base32 characters, most significant bits first. 128 is not a multiple
// of 5, so the first character carries only 3 bits; treating the value as 130
// bits with two leading zeros makes every character 5 bits.
func encode(ms uint64, entropy [entropyBytes]byte) string {
	var raw [6 + entropyBytes]byte
	for i := range 6 {
		raw[i] = byte(ms >> (8 * (5 - i)))
	}
	copy(raw[6:], entropy[:])

	var out [bodyChars]byte
	for i := range out {
		var v byte
		for j := range 5 {
			pos := 5*i + j - 2 // bit index into raw; negative for the two pad bits
			v <<= 1
			if pos >= 0 {
				v |= raw[pos/8] >> (7 - pos%8) & 1
			}
		}
		out[i] = alphabet[v]
	}
	return string(out[:])
}

// std is the generator New and NewAt share, so that IDs stay ordered across
// goroutines and across prefixes.
var std = &generator{rand: rand.Reader, now: time.Now}

// lane is a run of IDs made for one millisecond: that millisecond and the
// random part of the last ID made for it.
type lane struct {
	seen    bool
	ms      uint64
	entropy [entropyBytes]byte
}

// generator hands out the random part of each ID.
//
// New and NewAt each keep their own lane. NewAt is given times the clock is
// not showing, usually older ones, and if it shared New's lane it would
// overwrite the state that keeps New's IDs in order: a New in the same
// millisecond as an earlier one would then draw fresh randomness and could sort
// before it. IDs made for a millisecond that either lane already holds still
// follow the highest of them, so within a millisecond the later ID sorts later
// whichever of the two made it.
type generator struct {
	rand io.Reader
	now  func() time.Time

	mu    sync.Mutex
	clock lane // New: the last millisecond read from the clock
	at    lane // NewAt: the last time it was given
}

// nextNow returns the current time in milliseconds and the random part for an
// ID made then. The clock is read while holding the lock: read before it, a
// goroutine that was descheduled for a millisecond would return holding a
// stale time, reset the sequence, and hand out an ID that sorts before IDs
// already made. As it is, New's IDs increase for as long as the wall clock
// does not step backwards.
func (g *generator) nextNow() (ms uint64, entropy [entropyBytes]byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ms = millis(g.now())
	return ms, g.draw(&g.clock, ms)
}

// next returns the random part for an ID made at ms by NewAt.
func (g *generator) next(ms uint64) [entropyBytes]byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.draw(&g.at, ms)
}

// draw returns fresh randomness for an ID made at ms or, when an ID was
// already made for that ms, the randomness of the latest of them plus one, so
// the new ID sorts after it. It records the result in own. The caller holds
// g.mu.
func (g *generator) draw(own *lane, ms uint64) [entropyBytes]byte {
	var last *[entropyBytes]byte
	for _, l := range [...]*lane{&g.clock, &g.at} {
		if l.seen && l.ms == ms && (last == nil || bytes.Compare(l.entropy[:], last[:]) > 0) {
			last = &l.entropy
		}
	}
	if last != nil {
		e := *last
		if increment(&e) {
			*own = lane{seen: true, ms: ms, entropy: e}
			return e
		}
		// Adding one wrapped past 2^80. That needs a random draw within a
		// handful of values of the top, so it does not happen in practice;
		// drawing again beats handing out an ID that sorts before its
		// predecessor.
	}

	var e [entropyBytes]byte
	if _, err := io.ReadFull(g.rand, e[:]); err != nil {
		panic("id: reading random bytes: " + err.Error())
	}
	*own = lane{seen: true, ms: ms, entropy: e}
	return e
}

// increment adds one to e as a big-endian integer and reports whether it did
// so without overflowing.
func increment(e *[entropyBytes]byte) bool {
	for i := len(e) - 1; i >= 0; i-- {
		e[i]++
		if e[i] != 0 {
			return true
		}
	}
	return false
}
