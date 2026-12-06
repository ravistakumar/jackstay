package runner

import (
	"testing"
	"time"
)

// ZoneOf reads the zone Codex prints its times in from the run's TZ: a
// zone name (with or without POSIX's leading colon), the local zone when
// TZ is unset, and UTC for a TZ that names no zone, as the C library does.
func TestZoneOf(t *testing.T) {
	for _, tc := range []struct {
		set   bool
		value string
		want  string
	}{
		{set: true, value: "Asia/Tokyo", want: "Asia/Tokyo"},
		{set: true, value: ":Europe/Paris", want: "Europe/Paris"},
		{set: true, value: "", want: "UTC"},
		{set: true, value: "Not/AZone", want: "UTC"},
		{want: time.Local.String()},
	} {
		got := ZoneOf(tc.value, tc.set)
		if got.String() != tc.want {
			t.Errorf("ZoneOf(%q, %v) = %s, want %s", tc.value, tc.set, got, tc.want)
		}
	}
}

// A Codex decoder placed in a zone reads the reset times Codex prints in
// that zone, whatever the daemon's own.
func TestCodexDecoderInZone(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip("no zone data:", err)
	}
	d := NewCodex("jackstay").NewDecoderIn(tokyo)
	line := `{"type":"turn.failed","error":{"message":"You've hit your usage limit. Try again at Dec 9th, 2026 3:15 PM."}}`
	evs := d.Decode([]byte(line), int64(len(line)+1))
	var end *Event
	for i := range evs {
		if evs[i].Kind == KindTurnEnded {
			end = &evs[i]
		}
	}
	want := time.Date(2026, 12, 9, 6, 15, 0, 0, time.UTC)
	if end == nil || end.ResetAt == nil || !end.ResetAt.Equal(want) {
		t.Fatalf("events %+v, want a limit resetting at %s", evs, want)
	}
}
