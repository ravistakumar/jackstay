package workflow

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// This file holds the checks of an agent's model and effort.

// modelPattern is what a model may be: a plain name, never an option.
var modelPattern = regexp.MustCompile(`^[A-Za-z0-9._:/\[\]][A-Za-z0-9._:/\[\]-]{0,127}$`)

const modelRule = `model must be letters, digits and . _ : / [ ] -, not start with -, and be at most 128 characters`

// efforts are the efforts each runner accepts: Claude Code's --effort
// values (claude --help, 2.1.326) and Codex's model_reasoning_effort
// values (its config documentation and the names in the 0.167.0 binary).
// The fake runner takes any of them.
var efforts = map[string][]string{
	RunnerClaude: {"low", "medium", "high", "xhigh", "max"},
	RunnerCodex:  {"none", "minimal", "low", "medium", "high", "xhigh"},
	RunnerFake:   {"none", "minimal", "low", "medium", "high", "xhigh", "max"},
}

// Efforts returns the efforts runner accepts, from least to most, or nil
// for an unknown runner.
func Efforts(runner string) []string { return slices.Clone(efforts[runner]) }

// modelEffort reads an agent's model and effort into a, whose runner and
// fallback are read already (empty when wrong).
func (c *checker) modelEffort(am map[string]*node, scope string, a *Agent) {
	if v, ok := am["model"]; ok {
		switch {
		case v.kind != kString:
			c.addf(v.off, "%s: model must be a string", scope)
		case v.str == "":
			c.addf(v.off, "%s: %s", scope, modelRule)
		case !modelPattern.MatchString(v.str):
			c.addf(v.off, "%s: %s (got %q)", scope, modelRule, v.str)
		case a.Fallback == RunnerClaude || a.Fallback == RunnerCodex:
			c.addf(v.off, "%s: model names a model of one runner, and the fallback %q would be given it too; set it on an agent without a fallback", scope, a.Fallback)
		default:
			a.Model = v.str
		}
	}
	v, ok := am["effort"]
	if !ok || a.Runner == "" {
		return // a wrong runner is reported already
	}
	if v.kind != kString {
		c.addf(v.off, "%s: effort must be a string %s", scope, effortWant(a.Runner))
		return
	}
	for i, r := range []string{a.Runner, a.Fallback} {
		if r == "" || slices.Contains(efforts[r], v.str) {
			continue
		}
		who := r
		switch {
		case r == RunnerFake:
			who = RunnerClaude + " or " + RunnerCodex
		case i == 1:
			who = "the fallback " + r
		}
		msg := fmt.Sprintf("effort %q is not one %s accepts", v.str, who)
		if h := hint(v.str, efforts[r]); h != "" {
			msg += h
		} else {
			msg += " " + effortWant(r)
		}
		c.addf(v.off, "%s: %s", scope, msg)
		return
	}
	a.Effort = v.str
}

// effortWant lists the efforts runner accepts, to end a message.
func effortWant(runner string) string {
	e := efforts[runner]
	return "(want " + strings.Join(e[:len(e)-1], ", ") + " or " + e[len(e)-1] + ")"
}
