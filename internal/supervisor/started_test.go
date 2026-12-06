package supervisor

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
)

// started reports launch warnings for agent attempts only: a warnings.json
// in a command attempt's directory is not the supervisor's, and is not
// read.
func TestStartedReadsWarningsOfAgentAttemptsOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, WarningsFile), []byte(`["planted"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{opt: Options{Logf: t.Logf}}
	ref := engine.AttemptRef{Run: "run_x", Stage: "build", Visit: 1, N: 1}
	if o := s.started(ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, dir, 7); len(o.Warnings) != 0 {
		t.Fatalf("a command attempt's start has warnings %q", o.Warnings)
	}
	if o := s.started(ref, engine.AttemptSpec{Kind: engine.AttemptKindAgent}, dir, 7); !slices.Equal(o.Warnings, []string{"planted"}) {
		t.Fatalf("an agent attempt's start has warnings %q", o.Warnings)
	}
}
