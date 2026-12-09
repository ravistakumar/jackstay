package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/internal/scrub"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
)

// follow polls the attempt directory dir until the attempt ends, reporting
// progress past from.Offset (coalesced to one observation per
// ProgressEvery), the tool calls spooled past from.OutSeq (each as it is
// published, in order), and then the end. The end is reported only once
// child.lock is free, whether the shim recorded an exit or died: until then
// something from the attempt still runs. Before it, the spool is drained,
// so an attempt's tool calls are reported before its end (the output is
// reported whole with an exit). It returns nil once the end was reported, ctx's error when
// ctx is done first, and another error only when the directory cannot be
// read.
func (s *Supervisor) follow(ctx context.Context, ref engine.AttemptRef, spec engine.AttemptSpec, dir string, from engine.Cursor, sink engine.Sink) error {
	out := &tail{path: filepath.Join(dir, shim.StdoutFile), scanned: from.Offset, lineEnd: from.Offset}
	var agent *agentStream
	if spec.Kind == engine.AttemptKindAgent {
		var err error
		if agent, err = s.newAgentStream(ref, spec, dir, from.Offset); errors.Is(err, errNoStart) {
			// Followed without decoding: the end is still reported.
			s.opt.Logf("supervisor: %s: the output is not decoded: %v", filepath.Base(dir), err)
		} else if err != nil {
			return err
		}
	}
	// Everything recorded from the attempt has the run's env.secret values
	// replaced: the output and stderr blobs, the tool calls and what they
	// carry, and every text an observation holds.
	sc, err := scrub.Load(envFile(s.opt.Home, ref.Run), spec.Secret)
	if err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	sink = scrubSink{sink: sink, sc: sc}
	if agent != nil {
		agent.scrub = sc
	}
	sp := &spoolTail{dir: filepath.Join(dir, mcp.OutDir), next: from.OutSeq + 1, scrub: sc}
	reported, lastAt := from.Offset, time.Now()
	var swept time.Time
	heldSaid := false
	for {
		v, err := shim.Probe(dir)
		if err != nil {
			return fmt.Errorf("supervisor: %w", err)
		}
		switch v.State {
		case shim.Exited:
			if s.childLockHeld(dir) {
				// exit.json is written, but something the child started
				// still holds child.lock: a descendant that left the
				// child's process group, which the shim's sweep missed.
				// The end is reported only once nothing from the attempt
				// runs, because harness git on the worktree follows it at
				// once (design appendix K, "Precondition"). The engine's
				// stage timeout still runs meanwhile: the attempt is not
				// ended in the journal, so its deadline fires as usual,
				// and past it the engine opens a straggler gate, for which
				// the wait is reported once the shim has let go of
				// shim.lock too (in its last moments it holds child.lock
				// itself).
				if !heldSaid && !s.shimLockHeld(dir) {
					heldSaid = true
					sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsHeld, Code: v.Exit.ExitCode, Signal: v.Exit.Signal,
						ChildLock: filepath.Join(dir, shim.ChildLockFile)}))
				}
				break
			}
			if err := s.drainSpool(ref, sp, sink, true); err != nil {
				return err
			}
			if agent != nil {
				obs, _, err := agent.poll()
				if err != nil {
					return err
				}
				for _, o := range obs {
					sink.Observe(s.obs(ref, o))
				}
				agent.finish(v.Exit)
			}
			return s.reportExit(ref, dir, v.Exit, agent, sc, sink)
		case shim.NotStarted:
			// The claim is gone: the directory was removed under us.
			sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: ReasonDirRemoved}))
			return nil
		case shim.Lost:
			if !v.ChildLockHeld {
				if err := s.drainSpool(ref, sp, sink, true); err != nil {
					return err
				}
				sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: ReasonShimDied}))
				return nil
			}
			// The shim died, but something it started still runs and
			// may still write output: keep following it until it ends.
			// That is reported as held, once, like an exit a straggler
			// outlives, so that past the stage timeout (or during a
			// cancel) the engine opens a straggler gate rather than wait
			// without end: what holds the lock may be the child itself or
			// a descendant, and with the shim gone nothing tells which.
			if !heldSaid {
				heldSaid = true
				sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsHeld, ShimDied: true,
					ChildLock: filepath.Join(dir, shim.ChildLockFile)}))
			}
		}
		var end int64
		var usage engine.Usage
		if agent != nil {
			obs, e, err := agent.poll()
			if err != nil {
				return err
			}
			for _, o := range obs {
				sink.Observe(s.obs(ref, o))
			}
			end, usage = e, agent.usage
		} else if end, err = out.lastLineEnd(); err != nil {
			return err
		}
		if now := time.Now(); end > reported && now.Sub(lastAt) >= s.opt.ProgressEvery {
			sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsProgress, Offset: end, Usage: usage}))
			reported, lastAt = end, now
		}
		if now := time.Now(); now.Sub(swept) >= s.sweepEvery {
			// A tool server that died mid-publish leaves a staged file, and
			// perhaps a published name with a second link that would hold
			// up every later call. Appendix I's sweep completes or discards
			// it once it is older than the half-published age; it only
			// removes staged names and links new ones, so out/ stays
			// append-only.
			swept = now
			if err := mailbox.SweepFlat(sp.dir, s.sweepAge); err != nil {
				s.opt.Logf("supervisor: %s: sweeping out/: %v", filepath.Base(dir), err)
			}
		}
		if err := s.drainSpool(ref, sp, sink, false); err != nil {
			return err
		}
		if err := s.sleep(ctx); err != nil {
			return err
		}
	}
}

// reportExit reports the end recorded in exit.json: exited, with stdout.log
// and stderr.log put in the blob store with sc's values replaced (and, for
// an agent, its usage and why its turn ended), or lost if the child never
// ran.
func (s *Supervisor) reportExit(ref engine.AttemptRef, dir string, e *shim.Exit, agent *agentStream, sc *scrub.Scrubber, sink engine.Sink) error {
	if e.ExitCode == -1 {
		reason := e.Error
		if reason == "" {
			reason = "the shim could not start the child"
		}
		sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: reason}))
		return nil
	}
	counts := scrub.Counts{}
	out, read, err := s.putLog(dir, shim.StdoutFile, sc, counts)
	if err != nil {
		return err
	}
	errRef, _, err := s.putLog(dir, shim.StderrFile, sc, counts)
	if err != nil {
		return err
	}
	// The tool calls were scrubbed as they were ingested, perhaps by an
	// earlier daemon: they are counted again here, from the files, so the
	// count is the same whoever reports the exit.
	counts.Add(spoolCounts(filepath.Join(dir, mcp.OutDir), sc))
	o := engine.Observation{
		Kind:   engine.ObsExited,
		Code:   e.ExitCode,
		Signal: e.Signal,
		Offset: read,
		Stdout: &out,
		Stderr: &errRef,
	}
	if len(counts) > 0 {
		o.Scrubbed = counts
	}
	if agent != nil {
		o.TurnEnded, o.Usage, o.ResetAt = agent.turn, agent.usage, agent.resetAt
	}
	sink.Observe(s.obs(ref, o))
	return nil
}

// putLog puts the attempt's log file name in the blob store with sc's
// values replaced, adding to counts, and returns its reference and how many
// bytes of the file were read. The step can replace its logs: a link or a
// FIFO is not followed into the blob store, and is recorded as empty.
func (s *Supervisor) putLog(dir, name string, sc *scrub.Scrubber, counts scrub.Counts) (blob.Ref, int64, error) {
	var r io.Reader = strings.NewReader("")
	f, _, err := fsread.Open(filepath.Join(dir, name))
	switch {
	case err == nil:
		defer f.Close()
		r = f
	case errors.Is(err, fsread.ErrNotRegular):
		s.opt.Logf("supervisor: %s: %s is not stored: %v", filepath.Base(dir), name, err)
	case !errors.Is(err, fs.ErrNotExist):
		return blob.Ref{}, 0, fmt.Errorf("supervisor: %w", err)
	}
	pr, pw := io.Pipe()
	var (
		read int64
		c    scrub.Counts
	)
	go func() {
		var err error
		read, c, err = sc.Copy(pw, r)
		pw.CloseWithError(err)
	}()
	ref, err := s.opt.Blobs.Put(pr, "text/plain")
	pr.CloseWithError(err) // unblocks the copy if Put stopped early
	if err != nil {
		return blob.Ref{}, 0, fmt.Errorf("supervisor: storing %s of %s: %w", name, filepath.Base(dir), err)
	}
	counts.Add(c)
	return ref, read, nil
}

// spoolCounts counts sc's values in the tool calls spooled in dir.
func spoolCounts(dir string, sc *scrub.Scrubber) scrub.Counts {
	c := scrub.Counts{}
	if sc.Empty() {
		return c
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, p := range files {
		if b, err := fsread.Read(p, mcp.MaxSpoolFile); err == nil {
			_, n := sc.Bytes(b)
			c.Add(n)
		}
	}
	return c
}

// childLockHeld reports whether child.lock is still held after the shim
// wrote exit.json: by the shim in the moment before it exits, or by a
// process the child started that kept the descriptor. A lock that cannot be
// probed counts as held: the next poll tries again.
func (s *Supervisor) childLockHeld(dir string) bool {
	held, err := shim.LockHeld(filepath.Join(dir, shim.ChildLockFile))
	if err != nil {
		s.opt.Logf("supervisor: %v; probing again", err)
		return true
	}
	return held
}

// shimLockHeld reports whether the shim still holds shim.lock; a lock that
// cannot be probed counts as held.
func (s *Supervisor) shimLockHeld(dir string) bool {
	held, err := shim.LockHeld(filepath.Join(dir, shim.ShimLockFile))
	return err != nil || held
}

// tail finds the end of the last whole line of a growing file.
type tail struct {
	path    string
	scanned int64 // bytes looked at so far
	lineEnd int64 // offset just past the last newline seen
}

// lastLineEnd reads what was appended since the last call and returns the
// offset just past the file's last newline.
func (t *tail) lastLineEnd() (int64, error) {
	f, err := os.Open(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return t.lineEnd, nil
	}
	if err != nil {
		return 0, fmt.Errorf("supervisor: %w", err)
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	for {
		n, err := f.ReadAt(buf, t.scanned)
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			t.lineEnd = t.scanned + int64(i) + 1
		}
		t.scanned += int64(n)
		if errors.Is(err, io.EOF) || n == 0 {
			return t.lineEnd, nil
		}
		if err != nil {
			return 0, fmt.Errorf("supervisor: %w", err)
		}
	}
}
