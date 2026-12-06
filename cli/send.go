package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// commandTTL is how long a command stays valid: one read after its
// not_after is rejected as expired.
const commandTTL = 24 * time.Hour

// replyPoll is how often the CLI looks for a reply.
const replyPoll = 50 * time.Millisecond

// StoppedFile is the marker `jackstay down` writes; it keeps shims from
// restarting the daemon.
const StoppedFile = "stopped"

// errNoDaemon wraps why no daemon could be started. The command is still
// queued in the inbox.
type errNoDaemon struct{ err error }

func (e *errNoDaemon) Error() string { return e.err.Error() }
func (e *errNoDaemon) Unwrap() error { return e.err }

// clearMarkers removes `stopped` and daemon.err: a person's next command
// re-enables self-healing and retries a daemon whose start failed.
func clearMarkers(home string) error {
	for _, name := range []string{StoppedFile, daemon.ErrFile} {
		if err := os.Remove(filepath.Join(home, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cli: %w", err)
		}
	}
	return nil
}

// sendCommand writes a command of type typ for run with args into the
// inbox, makes sure a daemon runs, and waits up to env.Wait for its final
// reply. clear removes the `stopped` and daemon.err markers first.
//
// The reply is nil when none came in time (a retry_later reply is not
// final): the command is queued and durable, and the daemon will answer it.
// An *errNoDaemon error means the command is queued but no daemon could
// start; any other error means it was not sent.
func sendCommand(env Env, typ, run string, args any, clear bool) (mailbox.Command, *mailbox.Reply, error) {
	if clear {
		if err := clearMarkers(env.Home); err != nil {
			return mailbox.Command{}, nil, err
		}
	}
	c, err := mailbox.NewCommand(typ, run, args, commandTTL)
	if err != nil {
		return c, nil, err
	}
	if err := mailbox.Send(env.Home, c); err != nil {
		return c, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), env.Wait)
	defer cancel()
	if _, err := daemon.Ensure(ctx, env.Exe, env.Home); err != nil {
		return c, nil, &errNoDaemon{err}
	}
	r, err := waitFinal(ctx, env.Home, c.ID)
	if errors.Is(err, context.DeadlineExceeded) {
		return c, nil, nil
	}
	if err != nil {
		return c, nil, err
	}
	return c, &r, nil
}

// waitFinal waits for a reply to cmdID that is not retry_later.
func waitFinal(ctx context.Context, home, cmdID string) (mailbox.Reply, error) {
	for {
		r, err := mailbox.WaitReply(ctx, home, cmdID, replyPoll)
		if err != nil {
			return r, err
		}
		if r.OK || r.Error == nil || r.Error.Code != daemon.CodeRetryLater {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return mailbox.Reply{}, ctx.Err()
		case <-time.After(replyPoll):
		}
	}
}

// send runs sendCommand for the command c is running and reports what
// cannot be answered: a queued command (code ExitOK, with a note) or a
// failure. reply is nil then, and code is the exit code. m is the command
// sent, if it was.
func (c *cmd) send(typ, run string, args any) (m mailbox.Command, reply *mailbox.Reply, code int) {
	m, reply, err := sendCommand(c.env, typ, run, args, true)
	var nd *errNoDaemon
	switch {
	case errors.As(err, &nd):
		return m, nil, c.fail("%v\ncommand %s is queued in %s and will be handled when a daemon runs (try: jackstay up)",
			nd.err, m.ID, filepath.Join(c.env.Home, "inbox"))
	case err != nil:
		return m, nil, c.fail("%v", err)
	case reply == nil:
		c.note("no reply within %s; command %s is queued and durable, and the daemon will handle it", c.env.Wait, m.ID)
		return m, nil, ExitOK
	}
	return m, reply, ExitOK
}

// rejected reports a command the daemon refused and returns ExitRefused.
func (c *cmd) rejected(r *mailbox.Reply) int {
	if r.Error == nil {
		return c.refuse("rejected")
	}
	return c.refuse("refused: %s (%s)", refusalText(r.Error.Message), r.Error.Code)
}

// refusalText is the human part of a rejection's message, which the engine
// writes as "engine: <kind>: <detail>": the detail alone, since the code
// already names the kind.
func refusalText(msg string) string {
	if rest, ok := strings.CutPrefix(msg, "engine: "); ok {
		if _, detail, ok := strings.Cut(rest, ": "); ok && detail != "" {
			return detail
		}
		return rest
	}
	return msg
}

// contextFor returns a context that ends after d.
func contextFor(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}
