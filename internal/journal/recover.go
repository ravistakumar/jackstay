package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Repair describes the torn tail that Open cut off a journal. The bytes were
// copied to SavedAs first, so recovery never destroys them without a trace;
// the caller records the repair in the ledger.
type Repair struct {
	Bytes   int64  // how many bytes were cut
	SHA256  string // lowercase hex SHA-256 of those bytes
	SavedAs string // the file they were copied to: the journal's path plus ".torn-<unixnano>"
}

// opened is what the open rule leaves: a file ready to append to (or, if it
// is sealed, only to be read), and where its chain ends.
type opened struct {
	f      *os.File
	head   Head
	size   int64 // the file's length once the open rule is done with it
	sealed bool
	repair *Repair
}

// openJournal applies the open rule to the journal at path.
//
// It scans every record. The bytes after the last good record, if any, are
// either one unfinished line, which is what a crash during a write leaves and
// is repaired, or something else, which is reported as ErrCorrupt with nothing
// modified. Everything that can refuse the file (damage, a different run, an
// epoch that is too low) is checked before the first byte is changed.
//
// A file whose mode has no write bit is sealed. It is opened read-only and
// never repaired. It is complete by definition, so an unfinished last line in
// it is corruption like any other.
func openJournal(path string, opt Options) (*opened, error) {
	if !isHash(opt.Root) {
		return nil, fmt.Errorf("journal: opening %s: Options.Root %q is not a hash (64 lowercase hex digits; ZeroHash for a ledger)", path, opt.Root)
	}
	f, sealed, err := openForRule(path, opt)
	if err != nil {
		return nil, err
	}
	o, err := applyOpenRule(f, path, opt, sealed)
	if err != nil {
		f.Close()
		return nil, err
	}
	return o, nil
}

// openForRule opens (or, if asked, creates) the file at path with the flags
// its mode calls for, and says whether the mode makes it sealed.
func openForRule(path string, opt Options) (*os.File, bool, error) {
	// A second pass covers losing a race to create the file: it finds it.
	for range 2 {
		info, err := os.Stat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist) && opt.Create:
			f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_EXCL|syscall.O_CLOEXEC, 0o600)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			if err != nil {
				return nil, false, fmt.Errorf("journal: creating %s: %w", path, err)
			}
			// The file is empty, so there is nothing to flush in it, but its
			// name must survive a crash.
			if err := syncDir(filepath.Dir(path), opt.NoSync); err != nil {
				f.Close()
				return nil, false, err
			}
			return f, false, nil
		case err != nil:
			return nil, false, fmt.Errorf("journal: opening %s: %w", path, err)
		case !info.Mode().IsRegular():
			return nil, false, fmt.Errorf("journal: opening %s: not a regular file", path)
		case opt.Create && info.Size() == 0:
			// An earlier Open may have created the file and failed before
			// its directory entry was flushed: flush it now.
			if err := syncDir(filepath.Dir(path), opt.NoSync); err != nil {
				return nil, false, err
			}
		}

		// os.OpenFile sets O_CLOEXEC itself; it is spelled out so that the
		// flags read as the open rule says.
		flags := os.O_RDWR | os.O_APPEND | syscall.O_CLOEXEC
		sealed := info.Mode().Perm()&0o222 == 0
		if sealed {
			flags = os.O_RDONLY | syscall.O_CLOEXEC
		}
		f, err := os.OpenFile(path, flags, 0)
		if err != nil {
			return nil, false, fmt.Errorf("journal: opening %s: %w", path, err)
		}
		return f, sealed, nil
	}
	return nil, false, fmt.Errorf("journal: opening %s: the file keeps appearing and vanishing", path)
}

func applyOpenRule(f *os.File, path string, opt Options, sealed bool) (*opened, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	size := info.Size()

	var firstRun, anchored string
	rep, err := Scan(io.NewSectionReader(f, 0, size), opt.Root, func(r Record) error {
		if r.Seq == 1 {
			firstRun = r.Run
		}
		if r.Seq == opt.anchorSeq {
			anchored = r.Hash
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	if opt.anchorSeq != 0 {
		switch {
		case rep.Head.Seq < opt.anchorSeq:
			return nil, fmt.Errorf("%w: %s ends at seq %d, but the ledger anchored seq %d", ErrRollback, path, rep.Head.Seq, opt.anchorSeq)
		case anchored != opt.anchorHash:
			return nil, fmt.Errorf("%w: %s has hash %s at seq %d, but the ledger anchored %s", ErrRollback, path, anchored, opt.anchorSeq, opt.anchorHash)
		}
	}
	if rep.GoodBytes+int64(len(rep.Pending)) != size {
		return nil, fmt.Errorf("journal: opening %s: scanned %d bytes of %d", path, rep.GoodBytes+int64(len(rep.Pending)), size)
	}

	if rep.Records > 0 && firstRun != opt.Run {
		return nil, fmt.Errorf("%w: %s belongs to run %q, not %q", ErrConflict, path, firstRun, opt.Run)
	}

	o := &opened{f: f, head: rep.Head, size: rep.GoodBytes, sealed: sealed}
	if sealed {
		if len(rep.Pending) > 0 {
			ce := &CorruptError{Seq: rep.Head.Seq + 1, Offset: rep.GoodBytes, Reason: "a sealed journal ends in an unfinished line"}
			return nil, fmt.Errorf("journal: opening %s: %w", path, ce)
		}
		return o, nil
	}

	if opt.Epoch < rep.Head.Epoch {
		return nil, fmt.Errorf("%w: %s: epoch %d is lower than the last record's epoch %d", ErrConflict, path, opt.Epoch, rep.Head.Epoch)
	}
	if len(rep.Pending) > 0 {
		o.repair, err = repairTail(f, path, rep.GoodBytes, rep.Pending, opt.NoSync)
		if err != nil {
			return nil, err
		}
	}
	return o, nil
}

// repairTail cuts tail, the unfinished last line that starts at good, off the
// journal. It first copies the bytes to a file of their own and flushes that
// file and its directory entry, then truncates and flushes the journal; if
// the copy cannot be made, nothing is cut.
func repairTail(f *os.File, path string, good int64, tail []byte, noSync bool) (*Repair, error) {
	saved, err := saveTorn(path, tail, noSync)
	if err != nil {
		return nil, fmt.Errorf("journal: %s ends in an unfinished write, but its %d bytes could not be set aside (%w); nothing was changed", path, len(tail), err)
	}
	if err := f.Truncate(good); err != nil {
		return nil, fmt.Errorf("journal: cutting the torn tail off %s: %w", path, err)
	}
	if err := syncFile(f, noSync); err != nil {
		return nil, fmt.Errorf("journal: syncing %s after cutting the torn tail: %w", path, err)
	}
	sum := sha256.Sum256(tail)
	return &Repair{Bytes: int64(len(tail)), SHA256: hex.EncodeToString(sum[:]), SavedAs: saved}, nil
}

// saveTorn writes tail to a new file next to path, named for the time, and
// makes it durable. It returns the file's name.
func saveTorn(path string, tail []byte, noSync bool) (string, error) {
	ns := time.Now().UnixNano()
	for range 1000 {
		name := fmt.Sprintf("%s.torn-%d", path, ns)
		dst, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_CLOEXEC, 0o600)
		if errors.Is(err, fs.ErrExist) {
			ns++ // a coarse clock gave the same time twice
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = dst.Write(tail)
		if err == nil {
			err = syncFile(dst, noSync)
		}
		if cerr := dst.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = syncDir(filepath.Dir(path), noSync)
		}
		if err != nil {
			os.Remove(name)
			return "", err
		}
		return name, nil
	}
	return "", errors.New("every torn-file name was taken")
}

// isHash reports whether s is 64 lowercase hex digits, the form of a hash and
// so of a root.
func isHash(s string) bool {
	if len(s) != hashLen {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
