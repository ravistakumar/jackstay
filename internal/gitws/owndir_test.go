package gitws

import (
	"testing"

	"github.com/ravistakumar/jackstay/runner"
)

// gitws keeps its own copy of the directory Claude Code stages writes in;
// it must name the one the Claude runner's preflight allows.
func TestClaudeOwnDirMatchesRunner(t *testing.T) {
	if claudeOwnDir != runner.ClaudeOwnDir {
		t.Fatalf("gitws leaves out %q, runner allows %q", claudeOwnDir, runner.ClaudeOwnDir)
	}
}
