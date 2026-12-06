package supervisor

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// runZone is the zone of the run's captured TZ (env.json), the local zone
// when the run has none: what an agent of the run prints local times in.
func TestRunZone(t *testing.T) {
	home := t.TempDir()
	if got := runZone(home, "run_none"); got != time.Local {
		t.Errorf("no env.json: %s, want Local", got)
	}
	dir := filepath.Join(home, "runs", "run_tz")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "env.json"), []byte(`{"PATH":"/bin","TZ":"Asia/Tokyo"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runZone(home, "run_tz"); got.String() != "Asia/Tokyo" {
		t.Errorf("TZ=Asia/Tokyo: %s", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "env.json"), []byte(`{"PATH":"/bin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runZone(home, "run_tz"); got != time.Local {
		t.Errorf("no TZ: %s, want Local", got)
	}
}
