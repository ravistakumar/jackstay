package mailbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/internal/failpoint"
)

// Errors the package reports. Compare them with errors.Is.
var (
	// ErrExists means a message with that name is already published.
	ErrExists = errors.New("mailbox: message already exists")
	// ErrNotReady means a message still has a second link: its writer is
	// between link() and unlink(), or died there. Leave it for the next
	// poll; the sweeper finishes the publish if the writer is gone.
	ErrNotReady = errors.New("mailbox: message is still being published")
	// ErrTooLarge means a message is bigger than MaxMessageSize.
	ErrTooLarge = errors.New("mailbox: message is too large")
	// ErrNotRegular means what is in the queue under that name is not a
	// regular file: a symbolic link, a directory, a FIFO.
	ErrNotRegular = errors.New("mailbox: not a regular file")
	// ErrBadName means a name cannot be used for a message.
	ErrBadName = errors.New("mailbox: invalid message name")
)

// MaxMessageSize is the largest message Read accepts, and the largest Send
// and WriteReply write: 1 MiB.
const MaxMessageSize = 1 << 20

const (
	// tmpMark is what a staged file's name carries between the message name
	// and its random suffix: <name>.tmp-<16 hex digits>. Sweep takes the
	// name back out of it, and no message may have the mark in its own name.
	tmpMark = ".tmp-"

	maxNameLen = 128

	// writing is the mode a staged file has while it is being written, and
	// written the mode it has once its data is fsynced. Sweep trusts only
	// files in the second state: a writer that died halfway through has left
	// a short file that must never be shown to a reader.
	writing os.FileMode = 0o200
	written os.FileMode = 0o600

	dirMode os.FileMode = 0o700
)

// Failpoints in the publish protocol (see appendix L). The crash tests hit
// them to prove that a writer killed at either point leaves something Sweep
// can finish.
var (
	// fpBeforeLink: the staged file is complete and durable, new/ does not
	// have it yet.
	fpBeforeLink = failpoint.Declare("mailbox.publish.before_link")
	// fpAfterLink: the message is in new/, the staged name is not unlinked.
	fpAfterLink = failpoint.Declare("mailbox.publish.after_link")
)

// syncFn is how this package fsyncs a file or directory. It is a variable so
// that tests can watch the order of fsyncs. On macOS (*os.File).Sync issues
// F_FULLFSYNC, which a durable queue needs: a plain fsync there only reaches
// the drive's cache.
var syncFn = (*os.File).Sync

// syncDir flushes dir to stable storage, so that the names created or removed
// in it survive a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("mailbox: opening directory %s to sync it: %w", dir, err)
	}
	defer d.Close()
	if err := syncFn(d); err != nil {
		return fmt.Errorf("mailbox: syncing directory %s: %w", dir, err)
	}
	return nil
}

// checkName reports whether name may be used for a published message: 1 to
// 128 characters from A-Z a-z 0-9 . _ -, not starting with a dot, and not
// containing ".tmp-", which marks a staged file.
func checkName(name string) error {
	ok := len(name) >= 1 && len(name) <= maxNameLen && name[0] != '.' && !strings.Contains(name, tmpMark)
	for i := 0; ok && i < len(name); i++ {
		c := name[i]
		ok = c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
	}
	if !ok {
		return fmt.Errorf("mailbox: %w: %q", ErrBadName, name)
	}
	return nil
}

// checkElem is the check for names that readers and cleaners are given. It is
// looser than checkName, so that a file nobody should have put in a queue can
// still be read, quarantined and removed: it only insists that the name is a
// single path element.
func checkElem(name string) error {
	if name == "" || name == "." || name == ".." || len(name) > 255 || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("mailbox: %w: %q", ErrBadName, name)
	}
	return nil
}

// Publish makes data visible to readers of the queue at dir, as the message
// called name, all at once or not at all.
//
// It writes data to dir/tmp/<name>.tmp-<random>, fsyncs it, links it to
// dir/new/<name> (link fails with EEXIST rather than overwrite, so a name is
// only ever published once), unlinks the tmp name, and fsyncs dir/new.
// Directories that do not exist are created, mode 0700, and the message is
// mode 0600. If dir/new/<name> already exists Publish returns ErrExists and
// leaves it as it was.
//
// Publish returns only once the message is durable. A crash before then
// leaves either nothing, a staged file in dir/tmp, or the message with its
// staged link still there; Queue.Sweep resolves all three.
func Publish(dir, name string, data []byte) error {
	return publish(filepath.Join(dir, "tmp"), filepath.Join(dir, "new"), name, data, false)
}

// PublishFlat is Publish for a mailbox that is one directory of messages
// rather than a tmp/new pair (an attempt's out/ and in/, and replies/): the
// message ends up as dir/<name>, staged in dir/.tmp. Readers of such a
// directory must skip names that start with a dot.
func PublishFlat(dir, name string, data []byte) error {
	return publish(filepath.Join(dir, ".tmp"), dir, name, data, false)
}

// replaceFlat is PublishFlat for a message that may already exist: rename()
// puts the new one over it in a single step, so a reader sees the old message
// or the new one.
func replaceFlat(dir, name string, data []byte) error {
	return publish(filepath.Join(dir, ".tmp"), dir, name, data, true)
}

// publish stages data in stage, then makes it dest/name.
func publish(stage, dest, name string, data []byte, replace bool) error {
	if err := checkName(name); err != nil {
		return err
	}
	for _, d := range []string{stage, dest} {
		if err := os.MkdirAll(d, dirMode); err != nil {
			return fmt.Errorf("mailbox: %w", err)
		}
	}
	tmp, err := writeStaged(stage, name, data)
	if err != nil {
		return err
	}
	fpBeforeLink.Hit()

	final := filepath.Join(dest, name)
	if replace {
		// rename() takes the staged name away as it puts the message in
		// place, so there is no second link and nothing to unlink.
		if err := os.Rename(tmp, final); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("mailbox: publishing %s: %w", name, err)
		}
		fpAfterLink.Hit()
		return syncDir(dest)
	}
	if err := os.Link(tmp, final); err != nil {
		os.Remove(tmp)
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("mailbox: publishing %s: %w", name, ErrExists)
		}
		return fmt.Errorf("mailbox: publishing %s: %w", name, err)
	}
	fpAfterLink.Hit()
	// A sweeper may have finished the publish for us and removed the tmp
	// name; that is as good as doing it.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("mailbox: unlinking %s after publishing it: %w", tmp, err)
	}
	return syncDir(dest)
}

// writeStaged writes data to a new file in stage and returns its path. The
// file is created mode 0200, so that Sweep can tell it is unfinished, and
// becomes 0600 only after its data has been fsynced.
func writeStaged(stage, name string, data []byte) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", fmt.Errorf("mailbox: %w", err)
	}
	tmp := filepath.Join(stage, name+tmpMark+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, writing)
	if err != nil {
		return "", fmt.Errorf("mailbox: staging %s: %w", name, err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = syncFn(f)
	}
	if err == nil {
		err = f.Chmod(written)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("mailbox: staging %s: %w", name, err)
	}
	return tmp, nil
}

// messageName returns the message a staged file called base was staging, or
// false if base is not a name writeStaged makes.
func messageName(base string) (string, bool) {
	i := strings.LastIndex(base, tmpMark)
	if i < 0 {
		return "", false
	}
	if rest := base[i+len(tmpMark):]; len(rest) != 16 || strings.Trim(rest, "0123456789abcdef") != "" {
		return "", false
	}
	name := base[:i]
	return name, checkName(name) == nil
}

// sweep resolves the staged files in stage that are older than olderThan
// (all of them if olderThan is not positive), for a queue whose messages end
// up in dest:
//
//   - a file that is not fully written (the writer died before its fsync) was
//     never acknowledged to anyone, and is removed;
//   - a file whose message is already in dest (the writer died between link
//     and unlink, or lost a race with another publisher of the name) is
//     removed;
//   - any other file is a durable message that never got linked: it is
//     linked into dest, which completes the publish, and then removed.
//
// Files in stage whose names writeStaged does not make are left alone.
func sweep(stage, dest string, olderThan time.Duration) error {
	des, err := os.ReadDir(stage)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("mailbox: %w", err)
	}
	var (
		errs   []error
		linked bool
		now    = time.Now()
	)
	for _, de := range des {
		name, ok := messageName(de.Name())
		if !ok {
			continue
		}
		tmp := filepath.Join(stage, de.Name())
		fi, err := os.Lstat(tmp)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("mailbox: %w", err))
			continue
		}
		if !fi.Mode().IsRegular() || olderThan > 0 && now.Sub(fi.ModTime()) < olderThan {
			continue
		}
		if fi.Mode().Perm()&0o400 == 0 {
			errs = append(errs, removeIfThere(tmp))
			continue
		}
		final := filepath.Join(dest, name)
		if _, err := os.Lstat(final); err == nil {
			errs = append(errs, removeIfThere(tmp))
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("mailbox: %w", err))
			continue
		}
		if err := os.MkdirAll(dest, dirMode); err != nil {
			errs = append(errs, fmt.Errorf("mailbox: %w", err))
			continue
		}
		if err := os.Link(tmp, final); err != nil && !errors.Is(err, fs.ErrExist) {
			errs = append(errs, fmt.Errorf("mailbox: completing the publish of %s: %w", name, err))
			continue
		}
		linked = true
		errs = append(errs, removeIfThere(tmp))
	}
	if linked {
		errs = append(errs, syncDir(dest))
	}
	return errors.Join(errs...)
}

// removeIfThere unlinks path; a path that is already gone is not an error.
func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("mailbox: %w", err)
	}
	return nil
}
