package effects_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/effects"
	"github.com/ravistakumar/jackstay/internal/blob"
)

// readBlob returns a blob's bytes, failing the test unless it is intact.
func readBlob(t *testing.T, s *blob.Store, ref blob.Ref) []byte {
	t.Helper()
	if err := s.Check(ref); err != nil {
		t.Fatalf("blob %s: %v", ref.SHA256, err)
	}
	f, err := s.Open(ref.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// built makes a worktree with one commit on top of the base and returns the
// commit.
func (f *fixture) built(t *testing.T) string {
	t.Helper()
	f.makeWorktree(t)
	writeFile(t, f.wt, "built.txt", "artefact\n")
	writeFile(t, f.wt, "a.txt", "one\n2\nthree\n")
	id, spec := f.commitSpec(hash(1))
	return wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec)).Result.SHA
}

func materialSpec(base, head string, show ...string) engine.EffectSpec {
	return engine.EffectSpec{Kind: engine.EffectGateMaterial, Try: 1, Params: engine.EffectParams{
		Show: show, Base: base, Head: head,
		Results: map[string]engine.StageResult{
			"verify": {Attempt: "verify.2.a1", Code: 0, Stdout: &blob.Ref{SHA256: strings.Repeat("ab", 32), Size: 7}},
			"build":  {Attempt: "build.1.a1", Code: 3},
		},
	}}
}

func TestGateMaterialManifest(t *testing.T) {
	f := newFixture(t)
	head := f.built(t)
	before := snapshot(t, f.repo)
	id := engine.MaterialEffectID("approve", 1)
	spec := materialSpec(f.base, head, "diff", "build", "verify")
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec))
	ref := got.Result.Manifest
	if ref == nil || ref.Type != "application/json" {
		t.Fatalf("manifest ref = %+v, want an application/json blob", ref)
	}
	raw := readBlob(t, f.blobs, *ref)
	sum := sha256.Sum256(raw)
	if got.Result.Digest != hex.EncodeToString(sum[:]) || ref.SHA256 != got.Result.Digest {
		t.Fatalf("digest %s, manifest %s, sha256 of the bytes %x: want all equal", got.Result.Digest, ref.SHA256, sum)
	}

	// The format: compact JSON with sorted keys, ending in one LF.
	if !bytes.HasSuffix(raw, []byte("}\n")) || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatalf("manifest is not one line ending in LF: %q", raw)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil || compact.Len() != len(raw)-1 {
		t.Fatalf("manifest is not compact JSON (%v): %q", err, raw)
	}
	wantPrefix := `{"artifacts":{},"base":"` + f.base + `","diff":{"behind":0,"conflicts":false,"numstat":[`
	if !strings.HasPrefix(string(raw), wantPrefix) {
		t.Fatalf("manifest = %s\nwant prefix %s", raw, wantPrefix)
	}
	checkSortedKeys(t, raw)

	var m effects.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m.V != effects.ManifestVersion || m.Base != f.base || m.Head != head {
		t.Fatalf("manifest = %+v", m)
	}
	if m.Diff == nil {
		t.Fatal("diff missing though show has diff")
	}
	paths := []string{}
	for _, st := range m.Diff.Numstat {
		paths = append(paths, st.Path)
	}
	if !slices.Equal(paths, []string{"a.txt", "built.txt"}) {
		t.Fatalf("numstat paths = %v", paths)
	}
	if st := m.Diff.Numstat[0]; st.Added != 1 || st.Deleted != 1 || st.Binary {
		t.Fatalf("a.txt numstat = %+v", st)
	}
	patch := readBlob(t, f.blobs, m.Diff.Patch)
	if m.Diff.Patch.Type != "text/x-diff" || !bytes.Contains(patch, []byte("+artefact")) {
		t.Fatalf("patch %+v = %q", m.Diff.Patch, patch)
	}
	want := map[string]effects.Result{
		"verify": {Attempt: "verify.2.a1", Code: 0, Stdout: spec.Params.Results["verify"].Stdout},
		"build":  {Attempt: "build.1.a1", Code: 3},
	}
	if len(m.Results) != 2 || m.Results["build"] != want["build"] ||
		m.Results["verify"].Attempt != "verify.2.a1" || *m.Results["verify"].Stdout != *want["verify"].Stdout {
		t.Fatalf("results = %+v, want %+v", m.Results, want)
	}
	if m.Artifacts == nil || len(m.Artifacts) != 0 {
		t.Fatalf("artifacts = %v, want {}", m.Artifacts)
	}

	// Deterministic: the same inputs give the same bytes and digest, so a
	// re-run after a crash reconciles to the same subject.
	again := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec))
	if again.Result.Digest != got.Result.Digest || *again.Result.Manifest != *ref {
		t.Fatalf("second Do = %+v, first %+v", again.Result, got.Result)
	}
	if after := snapshot(t, f.repo); after != before {
		t.Fatalf("user checkout changed: %+v -> %+v", before, after)
	}
}

// checkSortedKeys fails unless every object in the JSON has its keys in
// sorted order.
func checkSortedKeys(t *testing.T, raw []byte) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	type frame struct {
		object bool
		keys   []string
		expect bool // the next string token is a key
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if k, isKey := tok.(string); isKey && top != nil && top.object && top.expect {
			if n := len(top.keys); n > 0 && top.keys[n-1] >= k {
				t.Fatalf("key %q follows %q: keys are not sorted in %s", k, top.keys[n-1], raw)
			}
			top.keys = append(top.keys, k)
			top.expect = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &frame{object: true, expect: true})
			continue
		case json.Delim('['):
			stack = append(stack, &frame{})
			continue
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:len(stack)-1]
		}
		if len(stack) > 0 && stack[len(stack)-1].object {
			stack[len(stack)-1].expect = true
		}
	}
}

func TestGateMaterialWithoutDiff(t *testing.T) {
	f := newFixture(t)
	head := f.built(t)
	spec := materialSpec(f.base, head, "build")
	spec.Params.Results = nil
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.MaterialEffectID("approve", 1), spec))
	raw := readBlob(t, f.blobs, *got.Result.Manifest)
	want := `{"artifacts":{},"base":"` + f.base + `","head":"` + head + `","results":{},"v":1}` + "\n"
	if string(raw) != want {
		t.Fatalf("manifest = %q\nwant       %q", raw, want)
	}
}

func TestGateMaterialNeedsABlobStore(t *testing.T) {
	f := newFixture(t)
	head := f.built(t)
	x := effects.New(effects.Options{Logf: t.Logf})
	wantFailed(t, x.Do(context.Background(), testRun, f.s, engine.MaterialEffectID("approve", 1), materialSpec(f.base, head, "diff")), false)
}

func TestGateMaterialUnknownHeadFails(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	wantFailed(t, f.x.Do(context.Background(), testRun, f.s, engine.MaterialEffectID("approve", 1),
		materialSpec(f.base, strings.Repeat("1", 40), "diff")), false)
}

// A gate that shows an artifact cites its blob in the manifest, so the
// digest a decision echoes covers the artifact's text; an artifact whose
// blob is missing fails the material rather than showing nothing.
func TestGateMaterialArtifacts(t *testing.T) {
	f := newFixture(t)
	head := f.built(t)
	spec, err := f.blobs.PutBytes([]byte("# Spec\nDo it.\n"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	ms := materialSpec(f.base, head, "spec")
	ms.Params.Results = nil
	ms.Params.Artifacts = map[string]blob.Ref{"spec": spec}
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.MaterialEffectID("approve", 1), ms))
	raw := readBlob(t, f.blobs, *got.Result.Manifest)
	var m effects.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Artifacts) != 1 || m.Artifacts["spec"] != spec || m.Diff != nil {
		t.Fatalf("manifest %s", raw)
	}
	checkSortedKeys(t, raw)

	ms.Params.Artifacts["gone"] = blob.Ref{SHA256: strings.Repeat("cd", 32), Size: 3}
	d := f.x.Do(context.Background(), testRun, f.s, engine.MaterialEffectID("approve", 2), ms)
	if d.Type != engine.EventEffectFailed || !strings.Contains(d.Data.(engine.EffectFailed).Error, "gone") {
		t.Fatalf("missing artifact blob: %+v", d)
	}
}

// Artifacts the gate shows that were never written are listed as missing,
// in sorted order, in their own key.
func TestGateMaterialMissing(t *testing.T) {
	f := newFixture(t)
	head := f.built(t)
	ms := materialSpec(f.base, head, "spec", "plan")
	ms.Params.Results = nil
	ms.Params.Missing = []string{"spec", "plan"}
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.MaterialEffectID("approve", 1), ms))
	raw := readBlob(t, f.blobs, *got.Result.Manifest)
	var m effects.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Missing, []string{"plan", "spec"}) {
		t.Fatalf("manifest %s", raw)
	}
	checkSortedKeys(t, raw)
}

// A feedback effect stores the feedback text (quoting the tail of the
// failed output) and the visit prompt, and reports their digests; an
// output blob that is gone is left out, not an error. It needs no git.
func TestFeedbackEffect(t *testing.T) {
	f := newFixture(t)
	out, err := f.blobs.PutBytes([]byte(strings.Repeat("x", engine.MaxFeedbackOutput)+"--- FAIL: TestY\n"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	fb := &engine.Feedback{Stage: "implement", Visit: 2, Origin: engine.FeedbackFail,
		From: &engine.StageFrom{Stage: "verify", Visit: 1, Class: engine.ClassExit, Reason: "exit status 1"}, Class: engine.ClassExit,
		Commands: []string{"go test ./..."}, Attempt: "verify.1.a1", Code: 1, Output: &out}
	spec := engine.EffectSpec{Kind: engine.EffectFeedback, Try: 1, Params: engine.EffectParams{Feedback: fb}}
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.FeedbackEffectID("implement", 2), spec)).Result
	text, prompt := readSHA(t, f.blobs, got.Digest), readSHA(t, f.blobs, got.Prompt)
	if text != engine.FeedbackText(*fb, []byte(strings.Repeat("x", engine.MaxFeedbackOutput)+"--- FAIL: TestY\n")) ||
		!strings.Contains(text, "--- FAIL: TestY") || !strings.Contains(text, "go test ./...") {
		t.Fatalf("feedback text:\n%s", text)
	}
	if prompt != engine.VisitPrompt(testRun, *fb, text) || !strings.Contains(prompt, "visit 2") {
		t.Fatalf("visit prompt:\n%s", prompt)
	}
	// The output is gone: the text says so.
	fb.Output = &blob.Ref{SHA256: strings.Repeat("cd", 32), Size: 3}
	got = wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.FeedbackEffectID("implement", 3), spec)).Result
	if text := readSHA(t, f.blobs, got.Digest); !strings.Contains(text, "no longer stored") {
		t.Fatalf("feedback text:\n%s", text)
	}
	// Without feedback params it fails, not retryable.
	wantFailed(t, f.x.Do(context.Background(), testRun, f.s, "x.1.feedback", engine.EffectSpec{Kind: engine.EffectFeedback, Try: 1}), false)
}

// readSHA returns the content of the blob named sha.
func readSHA(t *testing.T, s *blob.Store, sha string) string {
	t.Helper()
	f, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
