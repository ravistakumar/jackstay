package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/internal/journal"
)

// FuzzEvolve folds records with arbitrary types, positions and payloads into
// a run, as the daemon and `jackstay verify` do with a journal whose hashes
// check out but whose content someone wrote by hand. Whatever it is given,
// Evolve must return an error or a state, never panic or change its input,
// and Decide, Outbox and NextWake must not panic on a state it accepted.
//
// Each line of the input is one record:
//
//	<type> <stage> <visit> <attempt> <effect> <json data>
//
// with "-" for an empty field. start picks the state the records are folded
// into: an empty run, a created run, or a run whose first stage was entered.
func FuzzEvolve(f *testing.F) {
	seeds := []string{
		"stage.entered build 1 0 - {\"kind\":\"command\",\"input_commit\":\"base000\"}",
		"attempt.requested build 1 1 - {\"spec\":{\"kind\":\"command\",\"commands\":[\"make\"]},\"idempotent\":true}\nattempt.started build 1 1 - {\"shim_pid\":42}\nattempt.exited build 1 1 - {\"code\":0}",
		"gate.opened approve 1 0 - {\"gate\":\"approve.1\",\"kind\":\"approval\",\"subject\":{\"kind\":\"diff\",\"digest\":\"d\"},\"options\":[\"approve\",\"reject\"]}\ngate.decided approve 1 0 - {\"gate\":\"approve.1\",\"choice\":\"approve\",\"seen\":\"d\"}",
		"stage.failed build 1 0 - {\"class\":\"exit\",\"reason\":\"exit status 1\"}\nrun.failed - 0 0 - {\"reason\":\"x\"}\nrun.retried - 0 0 - {\"stage\":\"build\"}",
		"run.cancel_requested - 0 0 - {}\ngate.superseded approve 1 0 - {\"gate\":\"approve.1\"}\nrun.cancelled - 0 0 - {}",
		"effect.requested - 0 0 build.1.commit {\"kind\":\"commit\",\"try\":1}\neffect.ambiguous - 0 0 build.1.commit {}",
		"run.created - 0 0 - {}",
		"no.such.type - 0 0 - {}",
		"stage.entered ../../x 99999999 -1 - {\"kind\":\"gate\"}",
	}
	for _, s := range seeds {
		for start := range 3 {
			f.Add(uint8(start), s)
		}
	}
	f.Fuzz(func(t *testing.T, start uint8, input string) {
		c := fuzzStart(t, start)
		lines := strings.Split(input, "\n")
		if len(lines) > 8 {
			lines = lines[:8]
		}
		for _, line := range lines {
			d, ok := fuzzDraft(line)
			if !ok {
				continue
			}
			r, err := buildQuiet(c, d)
			if err != nil {
				continue // the journal itself refuses it; Evolve never sees it
			}
			before := deepCopy(c.s)
			s, err := Evolve(c.s, r)
			if !reflect.DeepEqual(before, c.s) {
				t.Fatalf("Evolve(%s) changed its input state", d.Type)
			}
			if err != nil {
				continue
			}
			c.s, c.head = s, r.Head()
			Decide(c.s, t0)
			Outbox(c.s)
			NextWake(c.s)
		}
	})
}

func fuzzStart(t *testing.T, start uint8) *chain {
	switch start % 3 {
	case 0:
		return newChain(t)
	case 1:
		c := newChain(t)
		c.must(created(parseWF(t, wfMain)))
		return c
	default:
		return startedChain(t, wfMain)
	}
}

// fuzzDraft parses one line of FuzzEvolve's input.
func fuzzDraft(line string) (journal.Draft, bool) {
	f := strings.SplitN(line, " ", 6)
	if len(f) != 6 {
		return journal.Draft{}, false
	}
	field := func(s string) string {
		if s == "-" {
			return ""
		}
		return s
	}
	visit, err1 := strconv.Atoi(f[2])
	n, err2 := strconv.Atoi(f[3])
	if err1 != nil || err2 != nil || !json.Valid([]byte(f[5])) {
		return journal.Draft{}, false
	}
	return journal.Draft{Type: f[0], Stage: field(f[1]), Visit: visit, Attempt: n, Effect: field(f[4]),
		Data: json.RawMessage(f[5]), TS: t0, Actor: journal.SystemActor}, true
}

// buildQuiet is chain.build without failing the test on a draft the journal
// refuses.
func buildQuiet(c *chain, d journal.Draft) (journal.Record, error) {
	return journal.Build(c.head, testRun, 1, d, func() string {
		c.ids++
		return fmt.Sprintf("evt_%06d", c.ids)
	})
}
