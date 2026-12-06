package cli

import (
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/internal/journal"
)

// A run is named by its full ID, a unique prefix, or a unique suffix such as
// the four characters that end its branch name.
func TestResolveRun(t *testing.T) {
	ids := []string{"run_01m94zzae7338mqszeq4h7s5pk", "run_01m94zzdyc8fttry7xm91t8nqm", "run_01m94zzfn1z47pw7nbp5w3vyy7"}
	l := &ledgerView{byID: map[string]*ledgerRun{}}
	for _, id := range ids {
		lr := &ledgerRun{ID: id}
		l.Runs = append(l.Runs, lr)
		l.byID[id] = lr
	}
	for arg, want := range map[string]string{
		ids[0]:               ids[0],
		"run_01m94zzd":       ids[1],
		"s5pk":               ids[0],
		"8nqm":               ids[1],
		"01m94zzfn1z47pw7nb": ids[2],
	} {
		lr, err := l.resolve(arg)
		if err != nil || lr.ID != want {
			t.Errorf("resolve(%q) = %v, %v; want %s", arg, lr, err, want)
		}
	}
	for arg, msg := range map[string]string{
		"run_01m94zz": "names 3 runs",
		"zzzz":        "no run",
		"":            "no run",
	} {
		if _, err := l.resolve(arg); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("resolve(%q) error = %v, want %q", arg, err, msg)
		}
	}
}

// A run's branch name names it too.
func TestResolveRunByBranch(t *testing.T) {
	l := &ledgerView{byID: map[string]*ledgerRun{}}
	lr := &ledgerRun{ID: "run_01m94zzae7338mqszeq4h7s5pk"}
	l.Runs, l.byID[lr.ID] = []*ledgerRun{lr}, lr
	if got, err := l.resolve("jackstay/make-greet-excited-s5pk"); err != nil || got != lr {
		t.Fatalf("resolve by branch = %v, %v", got, err)
	}
}

// The CLI's ledger reader ignores a run.created whose run is not a run ID,
// so no command reads a journal outside runs/.
func TestLedgerViewSkipsARunThatIsNotAnID(t *testing.T) {
	home := t.TempDir()
	d, err := journal.OpenDir(home, journal.DirOptions{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	dr := journal.Draft{Type: journal.TypeRunCreated, Actor: journal.Actor{Kind: "system"},
		Data: map[string]any{"run": "../../escape", "genesis": map[string]any{"type": "run.created"}}}
	if _, err := d.AppendLedger(d.Ledger().Seq, dr); err != nil {
		t.Fatal(err)
	}
	d.Close(false)
	v, err := readLedger(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Runs) != 0 {
		t.Fatalf("runs = %+v, want none", v.Runs)
	}
}
