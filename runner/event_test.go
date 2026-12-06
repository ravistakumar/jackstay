package runner

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// sampleEvents has one event of every kind, every field of the kind set.
func sampleEvents() []Event {
	reset := time.Date(2026, 12, 6, 15, 4, 5, 0, time.UTC)
	return []Event{
		{Kind: KindSessionBound, Offset: 10, Session: "6f1c-session", Model: "fake-model", Version: "1.2.3"},
		{Kind: KindMessage, Offset: 20, Text: "Reading the spec.\nThen \"code\" <&> é"},
		{Kind: KindToolCall, Offset: 30, ToolID: "t1", Tool: "jackstay_note", Input: json.RawMessage(`{"text":"hi","n":[1,2]}`)},
		{Kind: KindToolResult, Offset: 40, ToolID: "t1", Output: "noted", IsError: true},
		{Kind: KindUsage, Offset: 50, Usage: &Usage{In: 1200, Out: 340, CacheRead: 9000, CacheWrite: 512, CostUSD: 0.0123, Cumulative: true}},
		{Kind: KindTurnEnded, Offset: 60, Reason: ReasonLimit, ResetAt: &reset, Text: "usage window used up"},
		{Kind: KindWarning, Offset: 70, Text: "tool search indirection"},
		{Kind: KindRaw, Offset: 80, Raw: "not json \uFFFD", RawLen: 12},
	}
}

// Every kind marshals to JSON and back without loss, and the bytes are
// stable across a second round.
func TestEventJSONRoundTrip(t *testing.T) {
	evs := sampleEvents()
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var back Event
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if !reflect.DeepEqual(back, e) {
			t.Fatalf("round trip of %s:\n got %+v\nwant %+v", b, back, e)
		}
		again, err := json.Marshal(back)
		if err != nil || !bytes.Equal(again, b) {
			t.Fatalf("second marshal = %s, %v; want %s", again, err, b)
		}
	}
	if !slices.Equal(kinds, Kinds) {
		t.Fatalf("samples cover %v, want every kind %v", kinds, Kinds)
	}
}

// A turn_ended of every reason round-trips too.
func TestTurnEndedReasonsRoundTrip(t *testing.T) {
	want := []string{"ok", "limit", "budget", "auth", "transient", "error", "resume_unavailable"}
	if !slices.Equal(Reasons, want) {
		t.Fatalf("Reasons = %v, want %v", Reasons, want)
	}
	for _, r := range Reasons {
		e := Event{Kind: KindTurnEnded, Offset: 1, Reason: r}
		b, _ := json.Marshal(e)
		var back Event
		if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, e) {
			t.Fatalf("%s: %+v, %v", b, back, err)
		}
	}
}

func TestRawEvent(t *testing.T) {
	long := strings.Repeat("x", MaxRawBytes+100)
	cases := []struct {
		name string
		line string
		raw  string
		n    int
	}{
		{"short", "hello", "hello", 5},
		{"empty", "", "", 0},
		{"capped", long, long[:MaxRawBytes], MaxRawBytes + 100},
		{"invalid utf-8", "a\xff\xfeb", "a\uFFFDb", 4},
		// Each invalid byte becomes a 3-byte replacement character; the
		// result is still capped, at a rune boundary.
		{"invalid bytes grow", strings.Repeat("a\xff", MaxRawBytes), strings.Repeat("a\uFFFD", MaxRawBytes/4), 2 * MaxRawBytes},
		// A character the cap cuts in two is dropped.
		{"cut rune", strings.Repeat("x", MaxRawBytes-1) + "é", strings.Repeat("x", MaxRawBytes-1), MaxRawBytes + 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := RawEvent([]byte(c.line), 99)
			if e.Kind != KindRaw || e.Offset != 99 || e.Raw != c.raw || e.RawLen != c.n {
				t.Fatalf("RawEvent = %.80q (%d bytes), RawLen %d; want %.80q (%d bytes), %d", e.Raw, len(e.Raw), e.RawLen, c.raw, len(c.raw), c.n)
			}
		})
	}
}
