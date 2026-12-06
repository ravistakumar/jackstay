package supervisor

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/claudestandin"
)

// The spec's model and effort reach the stand-in claude as --model and
// --effort.
func TestClaudeAttemptModelEffort(t *testing.T) {
	s, home := newSupervisor(t)
	spec, _, _, _ := claudeSetup(t, s, home)
	spec.Model, spec.Effort = "claude-haiku-4-5", "low"
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	var argv []string
	readJSONFile(t, filepath.Join(AttemptDir(home, agentRef), claudestandin.ArgvFile), &argv)
	if i := slices.Index(argv, "--model"); i < 0 || argv[i+1] != "claude-haiku-4-5" {
		t.Errorf("argv %q: want --model claude-haiku-4-5", argv)
	}
	if i := slices.Index(argv, "--effort"); i < 0 || argv[i+1] != "low" {
		t.Errorf("argv %q: want --effort low", argv)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.Code != 0 {
		t.Fatalf("exit %+v", end)
	}
}

// The spec's model and effort reach the stand-in codex as -m and -c
// model_reasoning_effort="…"; without them neither is passed.
func TestCodexAttemptModelEffort(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort string
		want                [][2]string
	}{
		{"set", "gpt-5.1-codex-mini", "low", [][2]string{{"-m", "gpt-5.1-codex-mini"}, {"-c", `model_reasoning_effort="low"`}}},
		{"unset", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := newSupervisor(t)
			spec, _, _, _ := codexSetup(t, s, home)
			spec.Model, spec.Effort = tc.model, tc.effort
			var k sink
			if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
				t.Fatal(err)
			}
			argv := codexArgv(t, AttemptDir(home, agentRef))
			for _, w := range tc.want {
				if i := slices.Index(argv, w[1]); i < 1 || argv[i-1] != w[0] {
					t.Errorf("argv %q: want %s %s", argv, w[0], w[1])
				}
			}
			if tc.want == nil && slices.Contains(argv, "-m") {
				t.Errorf("argv %q: -m without a model", argv)
			}
			for _, a := range argv {
				if tc.want == nil && len(a) > 22 && a[:22] == "model_reasoning_effort" {
					t.Errorf("argv %q: an effort without one", argv)
				}
			}
			if end := k.last(t); end.Kind != engine.ObsExited || end.Code != 0 {
				t.Fatalf("exit %+v", end)
			}
		})
	}
}
