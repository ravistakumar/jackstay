package effects

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/gitws"
)

// ManifestVersion is the V of the manifests this package writes.
const ManifestVersion = 1

// Media types of the blobs gate material stores.
const (
	ManifestType = "application/json"
	PatchType    = "text/x-diff"
)

// ShowDiff is the item of a gate's show list that asks for the diff.
const ShowDiff = "diff"

// Manifest is what an approval gate shows (see doc.go for the format). The
// struct fields are declared in the order of their JSON names, so the
// encoding has sorted keys; maps are sorted by encoding/json.
type Manifest struct {
	// Artifacts maps the names of the artifacts the gate shows to their
	// blobs (each artifact's latest version).
	Artifacts map[string]blob.Ref `json:"artifacts"`
	// Base and Head are the full SHAs of the commits compared.
	Base string `json:"base"`
	// Diff is present when the gate's show list names "diff".
	Diff *Diff  `json:"diff,omitempty"`
	Head string `json:"head"`
	// Missing names the artifacts the gate shows that were never written
	// (an agent stage produces them, but none did), sorted.
	Missing []string `json:"missing,omitempty"`
	// Results maps command stage IDs to their latest results.
	Results map[string]Result `json:"results"`
	// V is ManifestVersion.
	V int `json:"v"`
}

// Diff is the change Base..Head.
type Diff struct {
	// Behind counts commits on the base ref since Base; zero in M1, which
	// gives no base ref.
	Behind int `json:"behind"`
	// Conflicts says merging Head into the base ref would conflict; false
	// in M1.
	Conflicts bool `json:"conflicts"`
	// Numstat has one entry per changed file, in git's order.
	Numstat []FileStat `json:"numstat"`
	// Patch is the whole change, stored as a text/x-diff blob.
	Patch blob.Ref `json:"patch"`
}

// FileStat is one file's line of the numstat.
type FileStat struct {
	Added   int  `json:"added"`
	Binary  bool `json:"binary"`
	Deleted int  `json:"deleted"`
	// OldPath is the path at Base of a renamed or copied file.
	OldPath string `json:"old_path,omitempty"`
	Path    string `json:"path"`
}

// Result is a command stage's latest result.
type Result struct {
	Attempt string    `json:"attempt"`
	Code    int       `json:"code"`
	Stdout  *blob.Ref `json:"stdout,omitempty"`
}

// Encode returns the manifest's canonical bytes: compact JSON with sorted
// keys, no HTML escaping, and one trailing LF. Nil maps and a nil numstat
// encode as {} and [], so equal manifests give equal bytes.
func (m Manifest) Encode() ([]byte, error) {
	if m.Artifacts == nil {
		m.Artifacts = map[string]blob.Ref{}
	}
	if m.Results == nil {
		m.Results = map[string]Result{}
	}
	if m.Diff != nil && m.Diff.Numstat == nil {
		d := *m.Diff
		d.Numstat = []FileStat{}
		m.Diff = &d
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, fmt.Errorf("effects: encoding the manifest: %w", err)
	}
	return buf.Bytes(), nil
}

// material builds the gate's manifest, stores it (the patch first, so every
// blob it cites is in place) and reports the manifest's digest: the
// lowercase hex SHA-256 of its bytes, which is also its blob's SHA256.
func (x *executor) material(ctx context.Context, repo string, spec engine.EffectSpec) (engine.EffectResult, error) {
	if x.opt.Blobs == nil {
		return engine.EffectResult{}, errors.New("effects: gate material needs a blob store")
	}
	p := spec.Params
	m := Manifest{V: ManifestVersion, Base: p.Base, Head: p.Head}
	if slices.Contains(p.Show, ShowDiff) {
		// git writes the patch into the blob store through a pipe, so a
		// change of any size passes through without being held in memory.
		pr, pw := io.Pipe()
		var mat gitws.Material
		var gitErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			mat, gitErr = gitws.GateMaterial(ctx, repo, p.Base, p.Head, "", pw)
			pw.CloseWithError(gitErr) // nil: the reader sees EOF
		}()
		patch, putErr := x.opt.Blobs.Put(pr, PatchType)
		pr.CloseWithError(errors.New("effects: the blob store stopped reading the patch"))
		<-done
		if gitErr != nil {
			return engine.EffectResult{}, gitErr
		}
		if putErr != nil {
			return engine.EffectResult{}, fmt.Errorf("effects: storing the patch: %w", putErr)
		}
		m.Base, m.Head = mat.Base, mat.Head
		m.Diff = &Diff{Behind: mat.Behind, Conflicts: mat.Conflicts, Patch: patch, Numstat: make([]FileStat, 0, len(mat.Numstat))}
		for _, f := range mat.Numstat {
			m.Diff.Numstat = append(m.Diff.Numstat, FileStat{
				Added: f.Added, Binary: f.Binary, Deleted: f.Deleted, OldPath: f.OldPath, Path: f.Path,
			})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Artifacts)) {
		r := p.Artifacts[name]
		// The person approves what the artifact says: one whose blob is
		// gone cannot be shown, so the material fails.
		if err := x.opt.Blobs.Check(r); err != nil {
			return engine.EffectResult{}, fmt.Errorf("effects: artifact %s cannot be shown: %w", name, err)
		}
		if m.Artifacts == nil {
			m.Artifacts = map[string]blob.Ref{}
		}
		m.Artifacts[name] = r
	}
	m.Missing = slices.Sorted(slices.Values(p.Missing))
	for name, r := range p.Results {
		if m.Results == nil {
			m.Results = map[string]Result{}
		}
		m.Results[name] = Result{Attempt: r.Attempt, Code: r.Code, Stdout: r.Stdout}
		if r.Stdout != nil {
			if err := x.opt.Blobs.Check(*r.Stdout); err != nil {
				// Not fatal: a blob that leaked a secret may be deleted.
				x.opt.Logf("effects: the manifest cites %s's output, which is not intact: %v", name, err)
			}
		}
	}
	raw, err := m.Encode()
	if err != nil {
		return engine.EffectResult{}, err
	}
	ref, err := x.opt.Blobs.PutBytes(raw, ManifestType)
	if err != nil {
		return engine.EffectResult{}, fmt.Errorf("effects: storing the manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if ref.SHA256 != digest {
		return engine.EffectResult{}, fmt.Errorf("effects: the manifest blob is %s, its bytes hash to %s", ref.SHA256, digest)
	}
	return engine.EffectResult{Digest: digest, Manifest: &ref}, nil
}
