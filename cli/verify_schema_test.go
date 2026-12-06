package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/effects"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

var refType = reflect.TypeFor[blob.Ref]()

// refPaths returns the dotted JSON paths, in blobFields' notation, of every
// blob.Ref or *blob.Ref inside a value of type t. A blob reference inside a
// slice gets a "[]" segment, which blobFields cannot express, so it fails
// the comparison below rather than being skipped.
func refPaths(t reflect.Type, prefix string, depth int) []string {
	if depth > 12 {
		return nil
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == refType {
		return []string{prefix}
	}
	join := func(seg string) string {
		if prefix == "" {
			return seg
		}
		return prefix + "." + seg
	}
	var out []string
	switch t.Kind() {
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			if f.Anonymous && name == "" {
				out = append(out, refPaths(f.Type, prefix, depth+1)...)
				continue
			}
			if name == "" {
				name = f.Name
			}
			out = append(out, refPaths(f.Type, join(name), depth+1)...)
		}
	case reflect.Map:
		out = refPaths(t.Elem(), join("*"), depth+1)
	case reflect.Slice, reflect.Array:
		out = refPaths(t.Elem(), join("[]"), depth+1)
	}
	return out
}

// fieldPaths returns the paths of fields whose kind is one of kinds.
func fieldPaths(fields []refField, kinds ...refKind) []string {
	var out []string
	for _, f := range fields {
		if slices.Contains(kinds, f.kind) {
			out = append(out, f.path)
		}
	}
	slices.Sort(out)
	return out
}

// blobFields is tied to the event schema: every blob.Ref field of every
// event payload Evolve decodes is in the table, and the table names no
// other, so a blob-bearing field added to engine/event.go and not to
// blobFields fails here. Likewise manifestFields and effects.Manifest.
func TestBlobFieldsMatchEventSchema(t *testing.T) {
	types := engine.EventTypes()
	if len(types) == 0 {
		t.Fatal("no event types")
	}
	for typ := range blobFields {
		if !slices.Contains(types, typ) {
			t.Errorf("blobFields names %q, which is not an event type", typ)
		}
	}
	for _, typ := range types {
		pt, ok := engine.PayloadType(typ)
		if !ok {
			t.Fatalf("no payload type for %q", typ)
		}
		got := refPaths(pt, "", 0)
		slices.Sort(got)
		want := fieldPaths(blobFields[typ], refBlob, refManifest)
		if !slices.Equal(got, want) {
			t.Errorf("%s (%s): blob.Ref fields %q, blobFields lists %q", typ, pt, got, want)
		}
		for _, f := range blobFields[typ] {
			if f.kind == refManifest && !strings.HasSuffix(f.path, "manifest") {
				t.Errorf("%s: %s is read as a manifest", typ, f.path)
			}
		}
	}
	got := refPaths(reflect.TypeFor[effects.Manifest](), "", 0)
	slices.Sort(got)
	if want := fieldPaths(manifestFields, refBlob); !slices.Equal(got, want) || len(manifestFields) != len(want) {
		t.Errorf("effects.Manifest blob.Ref fields %q, manifestFields lists %q", got, fieldPaths(manifestFields, refBlob, refManifest, refDigest))
	}
}

// at builds JSON data holding v at the dotted path, with "*" as key "k".
func at(path string, v any) any {
	segs := strings.Split(path, ".")
	for i := len(segs) - 1; i >= 0; i-- {
		k := segs[i]
		if k == "*" {
			k = "k"
		}
		v = map[string]any{k: v}
	}
	return v
}

// Each row of blobFields and manifestFields is checked on its own: a record
// whose only citation of a blob is that field fails verify when the blob's
// bytes changed, naming the blob and the record. (TestVerifyEveryBlobField
// changes the blobs of a real run, but there a blob cited twice is caught by
// its first citation, so later rows went untested.)
func TestVerifyEachBlobFieldRow(t *testing.T) {
	type row struct {
		typ string
		f   refField
	}
	var rows []row
	for typ, fields := range blobFields {
		for _, f := range fields {
			rows = append(rows, row{typ, f})
		}
	}
	for _, f := range manifestFields {
		rows = append(rows, row{"manifest", f})
	}
	if len(rows) != 27 {
		t.Fatalf("%d rows; update this test", len(rows))
	}
	for _, rw := range rows {
		t.Run(rw.typ+"/"+rw.f.path, func(t *testing.T) {
			home := t.TempDir()
			blobs := blob.New(home)
			// A manifest row's blob must itself read as a manifest.
			orig, changed := []byte("the original bytes"), []byte("the changed  bytes")
			if rw.f.kind == refManifest {
				orig, changed = []byte(`{"v":1}`), []byte(`{"v":2}`)
			}
			bad, err := blobs.PutBytes(orig, "text/plain")
			if err != nil {
				t.Fatal(err)
			}
			p := blobs.Path(bad.SHA256)
			os.Chmod(p, 0o644)
			if err := os.WriteFile(p, changed, 0o644); err != nil {
				t.Fatal(err)
			}
			cite := any(bad)
			if rw.f.kind == refDigest {
				cite = bad.SHA256
			}
			typ, data := rw.typ, at(rw.f.path, cite)
			if typ == "manifest" {
				raw, _ := json.Marshal(data)
				man, err := blobs.PutBytes(raw, "application/json")
				if err != nil {
					t.Fatal(err)
				}
				typ, data = engine.EventGateOpened, at("subject.manifest", man)
			}
			raw, _ := json.Marshal(data)
			v := &verifier{home: home, blobs: blobs, checked: map[string]bool{}}
			got := v.recordBlobs(journal.Record{Seq: 7, Type: typ, Data: raw})
			if !strings.Contains(got, bad.SHA256) || !strings.Contains(got, "record seq 7 ("+typ+")") {
				t.Fatalf("got %q", got)
			}
			// The intact blob passes.
			os.WriteFile(p, orig, 0o644)
			v = &verifier{home: home, blobs: blobs, checked: map[string]bool{}}
			if got := v.recordBlobs(journal.Record{Seq: 7, Type: typ, Data: raw}); got != "" {
				t.Fatalf("intact: %q", got)
			}
		})
	}
}

// effect.succeeded result.digest cites a blob for both kinds that write
// it: a feedback effect's text (a damaged one is reported) and a gate
// material effect's manifest (the same blob as result.manifest, intact,
// so nothing is reported).
func TestVerifyEffectResultDigest(t *testing.T) {
	home := t.TempDir()
	blobs := blob.New(home)
	text, err := blobs.PutBytes([]byte("feedback text"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	prompt, _ := blobs.PutBytes([]byte("visit prompt"), "text/plain")
	os.Chmod(blobs.Path(text.SHA256), 0o644)
	os.WriteFile(blobs.Path(text.SHA256), []byte("feedback TEXT"), 0o644)
	raw, _ := json.Marshal(engine.EffectSucceeded{Result: engine.EffectResult{Digest: text.SHA256, Prompt: prompt.SHA256}})
	v := &verifier{home: home, blobs: blobs, checked: map[string]bool{}}
	if got := v.recordBlobs(journal.Record{Seq: 9, Type: engine.EventEffectSucceeded, Data: raw}); !strings.Contains(got, text.SHA256) {
		t.Fatalf("a damaged feedback blob went unreported: %q", got)
	}
	man, _ := blobs.PutBytes([]byte(`{"artifacts":{},"results":{},"v":1}`+"\n"), effects.ManifestType)
	raw, _ = json.Marshal(engine.EffectSucceeded{Result: engine.EffectResult{Digest: man.SHA256, Manifest: &man}})
	v = &verifier{home: home, blobs: blobs, checked: map[string]bool{}}
	if got := v.recordBlobs(journal.Record{Seq: 10, Type: engine.EventEffectSucceeded, Data: raw}); got != "" {
		t.Fatalf("gate material: %q", got)
	}
}
