package journal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testRun = "run_01kf3x7q9p2m4n6r8s0t1v3w5y"

var (
	testRoot = hashOf("the ledger's run.created record for the test run")
	t0       = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
)

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// counterIDs returns an ID source with predictable output: evt_000...001, then
// ...002 and so on.
func counterIDs() func() string {
	n := 0
	return func() string {
		n++
		return fmt.Sprintf("evt_%026d", n)
	}
}

// link says what one record of a test chain looks like where it matters to the
// chain rules; everything else about the record is varied but valid.
type link struct {
	run   string
	epoch uint64
	ts    time.Time
}

// goodLinks returns n links of one run: epoch 1 for the first half and 2 for
// the rest, times that rise every second record (so equal times occur).
func goodLinks(n int) []link {
	links := make([]link, n)
	for i := range links {
		links[i] = link{
			run:   testRun,
			epoch: 1,
			ts:    t0.Add(time.Duration(i/2)*time.Millisecond + 7*time.Microsecond),
		}
		if i >= n/2 {
			links[i].epoch = 2
		}
	}
	return links
}

// buildChain makes real records through Build, one per link, each pointing at
// the one before and the first at root. It hides the chain's time from Build
// so that a link may carry a time earlier than its predecessor's: that is how
// the tests make chains Build would never write.
func buildChain(t testing.TB, root string, links []link) []Record {
	t.Helper()
	newID := counterIDs()
	head := Head{Hash: root}
	recs := make([]Record, 0, len(links))
	for i, l := range links {
		chain := head
		chain.TS = time.Time{}
		rec, err := Build(chain, l.run, l.epoch, sampleDraft(i, l.ts), newID)
		if err != nil {
			t.Fatalf("Build record %d: %v", i+1, err)
		}
		recs = append(recs, rec)
		head = rec.Head()
	}
	return recs
}

// standardChain is n valid records rooted at testRoot.
func standardChain(t testing.TB, n int) []Record {
	t.Helper()
	return buildChain(t, testRoot, goodLinks(n))
}

// sampleDraft varies the optional fields, the actor and the shape of the data
// from one record to the next, so that tampering tests meet every encoding.
func sampleDraft(i int, ts time.Time) Draft {
	d := Draft{TS: ts, Type: fmt.Sprintf("test.event%d", i%3), Actor: Actor{Kind: "system"}}
	switch i % 4 {
	case 1:
		d.Actor = Actor{Kind: "human", Principal: "alice", Auth: "cli"}
		d.Cause = fmt.Sprintf("cmd:%d", i)
		d.Data = map[string]any{"i": i, "note": "tab\there, newline\nthere, <b>&amp;</b>, é, " + string(rune(0x2028))}
	case 2:
		d.Stage, d.Visit, d.Attempt, d.Effect = "implement", 1+i%3, 1, "commit"
		d.Data = struct {
			List   []int             `json:"list"`
			Nested map[string]string `json:"nested"`
		}{List: []int{i, i + 1}, Nested: map[string]string{"k": "v"}}
	case 3:
		d.Actor = Actor{Kind: "agent", Principal: "claude"}
		d.Data = json.RawMessage("{\n  \"raw\": [1, 2, 3]\n}")
	}
	return d
}

func frameList(recs []Record) [][]byte {
	out := make([][]byte, len(recs))
	for i, r := range recs {
		out[i] = Frame(r)
	}
	return out
}

func concat(parts [][]byte) []byte {
	return bytes.Join(parts, nil)
}

// startOffsets returns the byte offset at which each frame starts.
func startOffsets(frames [][]byte) []int64 {
	out := make([]int64, len(frames))
	var off int64
	for i, f := range frames {
		out[i] = off
		off += int64(len(f))
	}
	return out
}

func TestBuildFillsTheEnvelope(t *testing.T) {
	chain := Head{Seq: 6, Hash: strings.Repeat("c", 64), TS: t0, Epoch: 2}
	d := Draft{
		TS:      t0.Add(time.Second),
		Type:    "stage.entered",
		Actor:   Actor{Kind: "agent", Principal: "claude", Auth: "token"},
		Cause:   "out:implement.1.1/4",
		Stage:   "implement",
		Visit:   2,
		Attempt: 3,
		Effect:  "implement.2.commit",
		Data:    map[string]int{"n": 1},
	}
	rec, err := Build(chain, testRun, 3, d, counterIDs())
	if err != nil {
		t.Fatal(err)
	}

	if rec.V != Version || rec.Run != testRun || rec.Seq != 7 || rec.Prev != chain.Hash ||
		rec.ID != "evt_00000000000000000000000001" || rec.Epoch != 3 || rec.Type != "stage.entered" {
		t.Errorf("envelope wrong: %+v", rec)
	}
	if rec.Actor != d.Actor || rec.Cause != d.Cause || rec.Stage != d.Stage || rec.Visit != 2 ||
		rec.Attempt != 3 || rec.Effect != d.Effect {
		t.Errorf("draft fields not carried over: %+v", rec)
	}
	if !rec.TS.Equal(t0.Add(time.Second)) {
		t.Errorf("TS = %v", rec.TS)
	}
	if string(rec.Data) != `{"n":1}` {
		t.Errorf("Data = %s", rec.Data)
	}
	sum := sha256.Sum256(rec.Raw)
	if rec.Hash != hex.EncodeToString(sum[:]) {
		t.Errorf("Hash = %s, want the SHA-256 of Raw", rec.Hash)
	}
	if got := rec.Head(); got != (Head{Seq: 7, Hash: rec.Hash, TS: rec.TS, Epoch: 3}) {
		t.Errorf("Head() = %+v", got)
	}
}

// These two literals freeze the wire format: field names, their order,
// omitempty, the timestamp layout. Their hashes were computed outside Go.
func TestBuildProducesTheDocumentedBytes(t *testing.T) {
	zeros := strings.Repeat("0", 64)
	tests := []struct {
		name     string
		chain    Head
		run      string
		epoch    uint64
		draft    Draft
		wantRaw  string
		wantHash string
	}{
		{
			name:  "genesis record of a ledger, zone and nanoseconds normalised",
			chain: Head{Hash: ZeroHash},
			epoch: 1,
			draft: Draft{
				TS:    time.Date(2026, 12, 5, 12, 0, 0, 123456789, time.FixedZone("UTC+5", 5*3600)),
				Type:  "run.created",
				Actor: Actor{Kind: "human", Principal: "alice", Auth: "cli"},
				Data:  map[string]any{"b": 2, "a": "x"},
			},
			wantRaw: `{"v":1,"seq":1,"prev":"` + zeros + `","id":"evt_00000000000000000000000001",` +
				`"ts":"2026-12-05T07:00:00.123456Z","epoch":1,"type":"run.created",` +
				`"actor":{"kind":"human","principal":"alice","auth":"cli"},"data":{"a":"x","b":2}}`,
			wantHash: "3086675bb5442b847c182837cba32b7af63bfd3bfa95d85567af9e7db22eee02",
		},
		{
			name:  "every optional field present, data omitted",
			chain: Head{Seq: 7, Hash: strings.Repeat("ab", 32), TS: t0, Epoch: 2},
			run:   testRun,
			epoch: 3,
			draft: Draft{
				TS: t0.Add(time.Second), Type: "attempt.requested", Actor: Actor{Kind: "agent"},
				Cause: "cmd:c1", Stage: "implement", Visit: 2, Attempt: 3, Effect: "commit",
			},
			wantRaw: `{"v":1,"run":"` + testRun + `","seq":8,"prev":"` + strings.Repeat("ab", 32) +
				`","id":"evt_00000000000000000000000001","ts":"2026-12-05T12:00:01Z","epoch":3,` +
				`"type":"attempt.requested","actor":{"kind":"agent"},"cause":"cmd:c1","stage":"implement",` +
				`"visit":2,"attempt":3,"effect":"commit","data":{}}`,
			wantHash: "19cf7a780e48f95173e59f672ae0a05787f159584a29b2a616bffc11e5a83415",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, err := Build(tt.chain, tt.run, tt.epoch, tt.draft, counterIDs())
			if err != nil {
				t.Fatal(err)
			}
			if string(rec.Raw) != tt.wantRaw {
				t.Errorf("Raw =\n%s\nwant\n%s", rec.Raw, tt.wantRaw)
			}
			if rec.Hash != tt.wantHash {
				t.Errorf("Hash = %s, want %s", rec.Hash, tt.wantHash)
			}
			if want := tt.wantHash + " " + tt.wantRaw + "\n"; string(Frame(rec)) != want {
				t.Errorf("Frame =\n%s\nwant\n%s", Frame(rec), want)
			}
		})
	}
}

func TestBuildNormalisesTimestamps(t *testing.T) {
	zone := time.FixedZone("UTC-8", -8*3600)
	in := time.Date(2026, 12, 5, 4, 0, 0, 123456789, zone) // 12:00:00.123456789 UTC
	rec, err := Build(Head{Hash: ZeroHash}, "", 1, Draft{TS: in, Type: "x"}, counterIDs())
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 5, 12, 0, 0, 123456000, time.UTC)
	if !rec.TS.Equal(want) || rec.TS.Location() != time.UTC {
		t.Errorf("TS = %v (%v), want %v UTC", rec.TS, rec.TS.Location(), want)
	}
	if !bytes.Contains(rec.Raw, []byte(`"ts":"2026-12-05T12:00:00.123456Z"`)) {
		t.Errorf("Raw has the wrong ts: %s", rec.Raw)
	}
}

func TestBuildZeroTimestampMeansNow(t *testing.T) {
	before := time.Now().UTC().Truncate(time.Microsecond)
	rec, err := Build(Head{Hash: ZeroHash}, "", 1, Draft{Type: "x"}, counterIDs())
	after := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	if rec.TS.Before(before) || rec.TS.After(after) {
		t.Errorf("TS = %v, want within [%v, %v]", rec.TS, before, after)
	}
	if rec.TS.Nanosecond()%1000 != 0 || rec.TS.Location() != time.UTC {
		t.Errorf("TS = %v is not UTC at microsecond precision", rec.TS)
	}
}

func TestBuildClampsTimestampToThePreviousRecord(t *testing.T) {
	prev := t0.Add(time.Hour)
	tests := []struct {
		name    string
		chainTS time.Time
		ts      time.Time
		want    time.Time
	}{
		{"earlier is raised to the previous", prev, prev.Add(-time.Minute), prev},
		{"one microsecond earlier is raised", prev, prev.Add(-time.Microsecond), prev},
		{"equal stays", prev, prev, prev},
		{"later stays", prev, prev.Add(time.Second), prev.Add(time.Second)},
		{"now is raised when the chain is ahead of the clock", t0.AddDate(100, 0, 0), time.Time{}, t0.AddDate(100, 0, 0)},
	}
	for _, tt := range tests {
		chain := Head{Seq: 1, Hash: testRoot, TS: tt.chainTS, Epoch: 1}
		rec, err := Build(chain, "", 1, Draft{TS: tt.ts, Type: "x"}, counterIDs())
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if !rec.TS.Equal(tt.want) {
			t.Errorf("%s: TS = %v, want %v", tt.name, rec.TS, tt.want)
		}
	}
}

func TestBuildDoesNotTouchItsArguments(t *testing.T) {
	chain := Head{Seq: 3, Hash: testRoot, TS: t0, Epoch: 1}
	before := chain
	if _, err := Build(chain, testRun, 1, Draft{Type: "x"}, counterIDs()); err != nil {
		t.Fatal(err)
	}
	if chain != before {
		t.Errorf("chain changed: %+v", chain)
	}
}

func TestBuildMarshalsDataOnce(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
		N    int    `json:"n,omitempty"`
	}
	tests := []struct {
		name string
		data any
		want string
	}{
		{"nil becomes an empty object", nil, `{}`},
		{"nil map", map[string]int(nil), `{}`},
		{"nil pointer", (*payload)(nil), `{}`},
		{"nil raw message", json.RawMessage(nil), `{}`},
		{"raw null", json.RawMessage("null"), `{}`},
		{"nil slice", []string(nil), `{}`},
		{"empty map stays empty", map[string]int{}, `{}`},
		{"nil inside a struct stays", struct{ P *int }{}, `{"P":null}`},
		{"struct", payload{Name: "a"}, `{"name":"a"}`},
		{"map keys sorted", map[string]int{"z": 1, "a": 2}, `{"a":2,"z":1}`},
		{"raw message is compacted", json.RawMessage("{\n  \"a\" : [1,\n 2]\n}"), `{"a":[1,2]}`},
		{"a line feed in a string is escaped", map[string]string{"s": "one\ntwo"}, `{"s":"one\ntwo"}`},
		{"scalar", "just text", `"just text"`},
	}
	for _, tt := range tests {
		rec, err := Build(Head{Hash: ZeroHash}, "", 1, Draft{Type: "x", Data: tt.data}, counterIDs())
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if string(rec.Data) != tt.want {
			t.Errorf("%s: Data = %s, want %s", tt.name, rec.Data, tt.want)
		}
		if !bytes.Contains(rec.Raw, []byte(`"data":`+tt.want+`}`)) {
			t.Errorf("%s: Raw does not end with the data: %s", tt.name, rec.Raw)
		}
		if bytes.IndexByte(rec.Raw, '\n') >= 0 {
			t.Errorf("%s: Raw contains a line feed", tt.name)
		}
	}
}

func TestBuildRejectsDataItCannotMarshal(t *testing.T) {
	for name, data := range map[string]any{
		"channel":      make(chan int),
		"function":     func() {},
		"invalid json": json.RawMessage("not json"),
	} {
		_, err := Build(Head{Hash: ZeroHash}, "", 1, Draft{Type: "x", Data: data}, counterIDs())
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if !strings.HasPrefix(err.Error(), "journal: ") {
			t.Errorf("%s: error %q lacks the journal: prefix", name, err)
		}
	}
}

func TestBuildRequiresAnIDSource(t *testing.T) {
	if _, err := Build(Head{Hash: ZeroHash}, "", 1, Draft{Type: "x"}, nil); err == nil {
		t.Fatal("Build with a nil newID succeeded")
	}
}

func TestBuildRejectsATimestampJSONCannotHold(t *testing.T) {
	far := time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := Build(Head{Hash: ZeroHash}, "", 1, Draft{TS: far, Type: "x"}, counterIDs()); err == nil {
		t.Fatal("Build with a year-12000 timestamp succeeded")
	}
}

func TestBuildEnforcesTheSizeLimit(t *testing.T) {
	build := func(n int) (Record, error) {
		return Build(Head{Hash: ZeroHash}, "", 1, Draft{TS: t0, Type: "x", Data: strings.Repeat("x", n)}, counterIDs())
	}
	base, err := build(0)
	if err != nil {
		t.Fatal(err)
	}
	fit := MaxRecord - len(base.Raw)

	rec, err := build(fit)
	if err != nil {
		t.Fatalf("a record of exactly MaxRecord bytes was rejected: %v", err)
	}
	if len(rec.Raw) != MaxRecord {
		t.Fatalf("test arithmetic is off: Raw is %d bytes, want %d", len(rec.Raw), MaxRecord)
	}
	if _, err := build(fit + 1); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a record of MaxRecord+1 bytes: err = %v, want ErrTooLarge", err)
	}
}

func TestCheckWritable(t *testing.T) {
	if err := checkWritable([]byte(`{"a":1}`)); err != nil {
		t.Errorf("small record: %v", err)
	}
	if err := checkWritable([]byte("{\"a\":\n1}")); err == nil {
		t.Error("a record with a line feed was accepted")
	} else if errors.Is(err, ErrTooLarge) {
		t.Errorf("line feed reported as ErrTooLarge: %v", err)
	}
	if err := checkWritable(make([]byte, MaxRecord+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversize: err = %v, want ErrTooLarge", err)
	}
	if err := checkWritable(make([]byte, MaxRecord)); err != nil {
		t.Errorf("exactly MaxRecord: %v", err)
	}
}

func TestFrameLayout(t *testing.T) {
	rec := standardChain(t, 1)[0]
	frame := Frame(rec)
	if want := rec.Hash + " " + string(rec.Raw) + "\n"; string(frame) != want {
		t.Errorf("Frame = %q, want %q", frame, want)
	}
	if len(rec.Hash) != 64 || rec.Hash != strings.ToLower(rec.Hash) {
		t.Errorf("Hash %q is not 64 lowercase hex characters", rec.Hash)
	}
	if bytes.Count(frame, []byte("\n")) != 1 {
		t.Errorf("frame has %d line feeds, want exactly the final one", bytes.Count(frame, []byte("\n")))
	}
}

func TestFrameDecodeRoundTripIsByteIdentical(t *testing.T) {
	for _, rec := range standardChain(t, 20) {
		frame := Frame(rec)
		got, err := Decode(frame[:len(frame)-1])
		if err != nil {
			t.Fatalf("seq %d: %v", rec.Seq, err)
		}
		if !reflect.DeepEqual(got, rec) {
			t.Errorf("seq %d: Decode(Frame(r)) differs from r:\n got  %+v\n want %+v", rec.Seq, got, rec)
		}
		if again := Frame(got); !bytes.Equal(again, frame) {
			t.Errorf("seq %d: Frame(Decode(frame)) is not byte-identical", rec.Seq)
		}
	}
}

func TestDecodeKeepsACopyOfTheBytes(t *testing.T) {
	rec := standardChain(t, 1)[0]
	frame := Frame(rec)
	line := bytes.Clone(frame[:len(frame)-1])
	got, err := Decode(line)
	if err != nil {
		t.Fatal(err)
	}
	for i := range line {
		line[i] = 'X'
	}
	if !bytes.Equal(got.Raw, rec.Raw) || got.Hash != rec.Hash || !bytes.Equal(got.Data, rec.Data) {
		t.Error("the decoded record changed when the caller reused its buffer")
	}
}

// frameOf makes a frame (without its LF) around arbitrary JSON text, with a
// correct hash, so that a test can isolate what is wrong with the JSON.
func frameOf(text string) []byte {
	return []byte(hashOf(text) + " " + text)
}

func TestDecodeRejectsMalformedFrames(t *testing.T) {
	good := frameOf(`{"v":1,"seq":1}`)
	hash := good[:64]
	flipped := bytes.Clone(good)
	flipped[3] ^= 0x01
	upper := bytes.Clone(good)
	for i := range 64 {
		if upper[i] >= 'a' && upper[i] <= 'f' {
			upper[i] -= 'a' - 'A'
			break
		}
	}
	if bytes.Equal(upper, good) {
		t.Fatal("test input has no hex letter to upcase; pick other JSON")
	}
	tests := []struct {
		name string
		line []byte
		want string // substring of the reason
	}{
		{"empty", nil, "short"},
		{"shorter than a hash", []byte("abc"), "short"},
		{"hash only", good[:64], "short"},
		{"hash and space only", good[:65], "short"},
		{"no space after the hash", append(bytes.Clone(hash), append([]byte("\t"), good[65:]...)...), "space"},
		{"two spaces", append(bytes.Clone(hash), append([]byte("  "), good[65:]...)...), "hash"},
		{"non-hex hash", append([]byte(strings.Repeat("g", 64)), good[64:]...), "hash"},
		{"uppercase hash", upper, "hash"},
		{"wrong hash", flipped, "hash"},
		{"hash of other bytes", append([]byte(hashOf("other")), good[64:]...), "hash"},
		{"invalid JSON", frameOf(`{"v":1,"seq":`), "JSON"},
		{"trailing garbage", frameOf(`{"v":1}x`), "JSON"},
		{"two objects", frameOf(`{"v":1}{"v":1}`), "JSON"},
		{"array", frameOf(`[1]`), "JSON"},
		{"string", frameOf(`"text"`), "JSON"},
		{"seq of the wrong type", frameOf(`{"v":1,"seq":"1"}`), "JSON"},
		{"negative seq", frameOf(`{"v":1,"seq":-1}`), "JSON"},
		{"bad timestamp", frameOf(`{"v":1,"ts":"yesterday"}`), "JSON"},
		{"null", frameOf(`null`), "version"},
		{"empty object has no version", frameOf(`{}`), "version"},
		{"version zero", frameOf(`{"v":0,"seq":1}`), "version"},
		{"negative version", frameOf(`{"v":-1,"seq":1}`), "version"},
		{"newer version", frameOf(fmt.Sprintf(`{"v":%d,"seq":1}`, Version+1)), "version"},
		{"much newer version", frameOf(`{"v":99,"seq":1,"future":true}`), "version"},
		{"line feed inside valid JSON", frameOf("{\"v\":1,\n\"seq\":1}"), "line feed"},
		{"line feed after the hash", append(bytes.Clone(good), '\n'), "line feed"},
	}
	for _, tt := range tests {
		_, err := Decode(tt.line)
		if err == nil {
			t.Errorf("%s: Decode accepted %q", tt.name, tt.line)
			continue
		}
		var ce *CorruptError
		if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) {
			t.Errorf("%s: err = %v, want a *CorruptError matching ErrCorrupt", tt.name, err)
			continue
		}
		if !strings.Contains(ce.Reason, tt.want) {
			t.Errorf("%s: reason %q does not mention %q", tt.name, ce.Reason, tt.want)
		}
	}
}

func TestDecodeRejectsAnOversizeRecord(t *testing.T) {
	pad := func(n int) string { return `{"v":1,"pad":"` + strings.Repeat("x", n) + `"}` }
	fit := MaxRecord - len(pad(0))
	if _, err := Decode(frameOf(pad(fit))); err != nil {
		t.Errorf("a record of exactly MaxRecord bytes was rejected: %v", err)
	}
	_, err := Decode(frameOf(pad(fit + 1)))
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("MaxRecord+1 bytes: err = %v, want ErrCorrupt", err)
	}
}

func TestDecodeToleratesFieldsFromTheFuture(t *testing.T) {
	text := `{"v":1,"seq":4,"prev":"p","type":"t","future":{"x":[1,2,{"y":null}]},"data":{"d":1}}`
	rec, err := Decode(frameOf(text))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Seq != 4 || rec.Type != "t" || string(rec.Data) != `{"d":1}` {
		t.Errorf("known fields lost: %+v", rec)
	}
	if string(rec.Raw) != text {
		t.Errorf("Raw = %s, want the stored bytes unchanged, unknown field included", rec.Raw)
	}
	if !bytes.Equal(Frame(rec), append(frameOf(text), '\n')) {
		t.Error("Frame does not reproduce the stored frame")
	}
}

func TestDecodeDoesNotNormaliseTheJSON(t *testing.T) {
	// Whitespace and key order a different writer might use: hashed as stored.
	text := `{ "seq" : 1 , "v" : 1 , "data" : { "b":1, "a":2 } }`
	rec, err := Decode(frameOf(text))
	if err != nil {
		t.Fatal(err)
	}
	if string(rec.Raw) != text || rec.Hash != hashOf(text) {
		t.Errorf("Raw/Hash were normalised: %q %s", rec.Raw, rec.Hash)
	}
}

func FuzzDecode(f *testing.F) {
	f.Add([]byte(nil))
	f.Add([]byte("x"))
	f.Add(frameOf(`{"v":1}`))
	f.Add(frameOf(`{"v":2}`))
	f.Add(frameOf(`{"v":1,"future":[1,2,3]}`))
	f.Add(frameOf("{\"v\":1,\n}"))
	for _, rec := range standardChain(f, 8) {
		frame := Frame(rec)
		f.Add(frame[:len(frame)-1])
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		rec, err := Decode(line)
		if err != nil {
			var ce *CorruptError
			if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) || ce.Reason == "" {
				t.Fatalf("Decode(%q) = %v, want a *CorruptError with a reason", line, err)
			}
			return
		}
		// Whatever Decode accepts must be exactly the bytes it was given, and
		// hash to what the frame says.
		if got := Frame(rec); !bytes.Equal(got, append(bytes.Clone(line), '\n')) {
			t.Fatalf("Frame(Decode(%q)) = %q", line, got)
		}
		sum := sha256.Sum256(rec.Raw)
		if rec.Hash != hex.EncodeToString(sum[:]) {
			t.Fatalf("Hash %s is not the SHA-256 of Raw", rec.Hash)
		}
		if rec.V < 1 || rec.V > Version || len(rec.Raw) > MaxRecord || bytes.IndexByte(rec.Raw, '\n') >= 0 {
			t.Fatalf("Decode accepted an invalid record: v=%d, %d bytes", rec.V, len(rec.Raw))
		}
	})
}
