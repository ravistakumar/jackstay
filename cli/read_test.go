package cli

import (
	"strings"
	"testing"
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
