// Package blob is jackstay's content-addressed store: files named by the
// SHA-256 of their bytes, kept under <home>/blobs/sha256/<first 2 hex>/<hex>.
//
// Journal records never hold large or sensitive content themselves; they hold
// a Ref to a blob (its digest, size and media type), and the blob is put in
// place, durably, before the record that cites it is written. A blob is
// written to a temporary file, fsynced, renamed into place and made read-only,
// so a reader sees either the whole blob or none. Putting the same content
// twice is harmless. Deleting a blob (one that leaked a secret, say) leaves
// every journal intact: Check then reports it missing, not tampered with.
package blob

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Errors Check and Open report. Compare them with errors.Is.
var (
	// ErrMissing means there is no blob with that digest.
	ErrMissing = errors.New("blob: missing")
	// ErrMismatch means the blob's bytes do not have the digest or size
	// they should.
	ErrMismatch = errors.New("blob: content does not match its digest")
)

// Ref is how a journal record cites a blob.
type Ref struct {
	SHA256 string `json:"sha256"`         // lowercase hex SHA-256 of the content
	Size   int64  `json:"size"`           // length in bytes
	Type   string `json:"type,omitempty"` // media type, for readers; not part of the identity
}

// Store is the blob store of one data directory. It is safe for concurrent
// use, by several goroutines and several processes.
type Store struct {
	root string // <home>/blobs
}

// New returns the store under home. It creates nothing until the first Put.
func New(home string) *Store {
	return &Store{root: filepath.Join(home, "blobs")}
}

// Path returns where the blob with digest sha is, or would be, stored. It
// does not check sha; Open and Check do.
func (s *Store) Path(sha string) string {
	if len(sha) < 2 {
		return filepath.Join(s.root, "sha256", sha)
	}
	return filepath.Join(s.root, "sha256", sha[:2], sha)
}

// PutBytes is Put for content already in memory.
func (s *Store) PutBytes(b []byte, typ string) (Ref, error) {
	return s.Put(bytes.NewReader(b), typ)
}

// Put stores everything r yields and returns its Ref, with Type set to typ.
// The content is written to a file in <home>/blobs/tmp, fsynced, made
// read-only (0444) and renamed into place, and the directory is fsynced, so
// once Put returns the blob survives a crash. If the blob is already there
// and intact, the new copy is discarded and the directory is still flushed;
// if it is there but damaged, it is replaced.
func (s *Store) Put(r io.Reader, typ string) (Ref, error) {
	tmpDir := filepath.Join(s.root, "tmp")
	if err := mkdirs(tmpDir); err != nil {
		return Ref{}, err
	}
	tmp, err := os.CreateTemp(tmpDir, "put-*")
	if err != nil {
		return Ref{}, fmt.Errorf("blob: %w", err)
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err == nil {
		err = tmp.Chmod(0o444)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Ref{}, fmt.Errorf("blob: writing %s: %w", tmpName, err)
	}
	ref := Ref{SHA256: hex.EncodeToString(h.Sum(nil)), Size: n, Type: typ}

	dir := filepath.Dir(s.Path(ref.SHA256))
	if s.Check(ref) == nil {
		// Already stored; the deferred Remove drops the copy. The blob may
		// have been renamed into place by a Put that has not yet flushed
		// the directory (or by a process that died first), so flush it
		// before saying the blob is durable.
		if err := syncDirFn(dir); err != nil {
			return Ref{}, err
		}
		return ref, nil
	}
	if err := mkdirs(dir); err != nil {
		return Ref{}, err
	}
	if err := os.Rename(tmpName, s.Path(ref.SHA256)); err != nil {
		return Ref{}, fmt.Errorf("blob: %w", err)
	}
	keep = true
	if err := syncDirFn(dir); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

// Open opens the blob with digest sha for reading. A blob that is not there
// is an error matching ErrMissing. Open does not verify the content; Check
// does.
func (s *Store) Open(sha string) (*os.File, error) {
	if !isDigest(sha) {
		return nil, fmt.Errorf("blob: %q is not a SHA-256 digest (64 lowercase hex digits)", sha)
	}
	f, err := os.Open(s.Path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrMissing, sha)
	}
	if err != nil {
		return nil, fmt.Errorf("blob: %w", err)
	}
	return f, nil
}

// Check reads the blob ref cites and reports whether it is intact: nil if
// its bytes have ref's digest and size, an error matching ErrMissing if it is
// not there, and one matching ErrMismatch if it differs. Type is not checked.
func (s *Store) Check(ref Ref) error {
	f, err := s.Open(ref.SHA256)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("blob: reading %s: %w", ref.SHA256, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != ref.SHA256 || n != ref.Size {
		return fmt.Errorf("%w: %s holds %d bytes with SHA-256 %s, want %d bytes", ErrMismatch, s.Path(ref.SHA256), n, got, ref.Size)
	}
	return nil
}

// ReadChecked returns the content of the blob ref cites, or with tail > 0
// only its last tail bytes, after checking the whole of it against ref's
// digest and size in the same read: what it returns is what it checked.
// A blob that does not match gives an error matching ErrMismatch and no
// bytes.
func (s *Store) ReadChecked(ref Ref, tail int64) ([]byte, error) {
	f, err := s.Open(ref.SHA256)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	var keep []byte
	buf := make([]byte, 64<<10)
	var n int64
	for {
		k, err := f.Read(buf)
		if k > 0 {
			h.Write(buf[:k])
			n += int64(k)
			keep = append(keep, buf[:k]...)
			if tail > 0 && int64(len(keep)) > 2*tail+int64(len(buf)) {
				keep = append(keep[:0:0], keep[int64(len(keep))-tail:]...)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("blob: reading %s: %w", ref.SHA256, err)
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != ref.SHA256 || n != ref.Size {
		return nil, fmt.Errorf("%w: %s holds %d bytes with SHA-256 %s, want %d bytes", ErrMismatch, s.Path(ref.SHA256), n, got, ref.Size)
	}
	if tail > 0 && int64(len(keep)) > tail {
		keep = keep[int64(len(keep))-tail:]
	}
	if keep == nil {
		keep = []byte{} // an empty blob is content, not none
	}
	return keep, nil
}

// mkdirs makes dir and its parents (mode 0700), and fsyncs the parent of
// each directory it creates, so that the new directory survives a crash.
func mkdirs(dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := mkdirs(parent); err != nil {
			return err
		}
	}
	err := os.Mkdir(dir, 0o700)
	if errors.Is(err, fs.ErrExist) {
		return nil // made by someone else meanwhile
	}
	if err != nil {
		return fmt.Errorf("blob: %w", err)
	}
	return syncDirFn(parent)
}

// syncDirFn is how Put and mkdirs fsync a directory; tests watch it.
var syncDirFn = syncDir

// syncDir fsyncs the directory dir.
func syncDir(dir string) error {
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("blob: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("blob: syncing %s: %w", dir, err)
	}
	return nil
}

// isDigest reports whether s is 64 lowercase hex digits.
func isDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
