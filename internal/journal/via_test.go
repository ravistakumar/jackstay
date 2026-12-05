package journal

import (
	"strings"
	"testing"
)

// An actor's via (how the command arrived) is written after auth, and left
// out when empty, so a record made without it has the bytes it always had.
func TestActorVia(t *testing.T) {
	d := Draft{TS: t0, Type: "gate.decided", Actor: Actor{Kind: "human", Principal: "uid:501", Auth: "file-owner", Via: "cli"}}
	rec, err := Build(Head{Hash: testRoot}, testRun, 1, d, counterIDs())
	if err != nil {
		t.Fatal(err)
	}
	want := `"actor":{"kind":"human","principal":"uid:501","auth":"file-owner","via":"cli"}`
	if !strings.Contains(string(rec.Raw), want) {
		t.Fatalf("Raw = %s, want it to contain %s", rec.Raw, want)
	}
	back, err := Decode(Frame(rec)[:len(Frame(rec))-1])
	if err != nil {
		t.Fatal(err)
	}
	if back.Actor.Via != "cli" {
		t.Fatalf("decoded actor %+v", back.Actor)
	}

	d.Actor.Via = ""
	rec, err = Build(Head{Hash: testRoot}, testRun, 1, d, counterIDs())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rec.Raw), "via") {
		t.Fatalf("Raw = %s, want no via", rec.Raw)
	}
}
