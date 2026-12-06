package workflow

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// This file holds the checks for agents and agent stages. They are part of
// the checker in validate.go and report the same way.

var resultPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

const (
	nameRule   = `must match ^[a-z][a-z0-9-]{0,31}$ (lowercase letters, digits and hyphens; start with a letter; at most 32 characters)`
	resultRule = `must match ^[a-z][a-z0-9_]{0,31}$ (lowercase letters, digits and underscores; start with a letter; at most 32 characters)`
	budgetRule = `budget_usd must be an amount of US dollars greater than 0 and at most 10000, with at most two decimal places, such as 5 or 0.50`
	promptWant = `a file under .jackstay/, or builtin:spec, builtin:implement or builtin:review`
)

var (
	agentKeys      = []string{"runner", "fallback", "scripts", "model", "effort"}
	shellKeys      = []string{"allow"}
	agentStageKeys = []string{"id", "type", "agent", "access", "prompt", "produces", "needs", "session", "network",
		"budget_usd", "result", "on_result", "on_fail", "max_loops", "timeout"}
	runners            = []string{RunnerClaude, RunnerCodex, RunnerFake}
	builtins           = []string{BuiltinSpec, BuiltinImplement, BuiltinReview}
	builtinPromptNames = prefixed(BuiltinPrefix, builtins) // builtin:spec and so on
)

// prefixed returns each of names with prefix in front.
func prefixed(prefix string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = prefix + n
	}
	return out
}

// agents reads the workflow's agents.
func (c *checker) agents(n *node) map[string]Agent {
	if !c.object(n, "agents") {
		return nil
	}
	out := make(map[string]Agent, len(n.members))
	for _, m := range given(n) {
		if !idPattern.MatchString(m.key) {
			c.addf(m.keyOff, "agents: agent name %q %s", m.key, nameRule)
		}
		scope := "agents." + m.key
		var a Agent
		if c.object(m.val, scope) {
			am := c.members(m.val, scope, agentKeys, nil)
			switch r, ok := am["runner"]; {
			case !ok:
				c.addf(m.val.off, `%s: missing "runner" (%s or %s)`, scope, RunnerClaude, RunnerCodex)
			case r.kind != kString:
				c.addf(r.off, `%s: runner must be %q or %q`, scope, RunnerClaude, RunnerCodex)
			case !slices.Contains(runners, r.str):
				c.addf(r.off, "%s: unknown runner %q%s", scope, r.str, runnerHint(r.str))
			default:
				a.Runner = r.str
			}
			if f, ok := am["fallback"]; ok {
				switch {
				case f.kind != kString:
					c.addf(f.off, `%s: fallback must be %q or %q`, scope, RunnerClaude, RunnerCodex)
				case !slices.Contains(runners, f.str):
					c.addf(f.off, "%s: unknown fallback runner %q%s", scope, f.str, runnerHint(f.str))
				case f.str == a.Runner:
					c.addf(f.off, "%s: fallback %q is the runner itself; it must be another runner", scope, f.str)
				default:
					a.Fallback = f.str
				}
			}
			fake := am["runner"] != nil && am["runner"].str == RunnerFake ||
				am["fallback"] != nil && am["fallback"].str == RunnerFake
			switch sc, ok := am["scripts"]; {
			case !ok && fake:
				c.addf(m.val.off, `%s: missing "scripts" (a directory under .jackstay/ holding the fake agent's scripts)`, scope)
			case !ok:
			case !fake:
				c.addf(sc.off, "%s: scripts is only for the fake runner, and neither runner %q nor a fallback is fake", scope, a.Runner)
			case sc.kind != kString:
				c.addf(sc.off, "%s: scripts must be a directory under .jackstay/", scope)
			default:
				if msg := pathProblem("scripts", sc.str); msg != "" {
					c.addf(sc.off, "%s: %s", scope, msg)
				} else {
					a.Scripts = sc.str
				}
			}
			c.modelEffort(am, scope, &a)
		}
		out[m.key] = a
	}
	return out
}

func runnerHint(s string) string {
	if h := hint(s, runners); h != "" {
		return h
	}
	return fmt.Sprintf(" (want %q or %q)", RunnerClaude, RunnerCodex)
}

// defaultAgent reads defaults.agent, which must name one of agents.
func (c *checker) defaultAgent(n *node, agents map[string]Agent) string {
	if n.kind != kString || n.str == "" {
		c.addf(n.off, "defaults.agent must be the name of an agent in agents")
		c.badDefaultAgent = true
		return ""
	}
	if _, ok := agents[n.str]; !ok {
		msg := fmt.Sprintf("defaults.agent %q names no agent in agents", n.str)
		msg += hint(n.str, slices.Sorted(maps.Keys(agents)))
		c.addf(n.off, "%s", msg)
	}
	return n.str
}

// budget reads a budget_usd: a JSON number, or a YAML scalar written as one.
// what names it in messages, such as "defaults." or `stage "x": `.
func (c *checker) budget(n *node, what string) (USD, bool) {
	if n.kind == kNumber || (n.kind == kString && n.yaml) {
		if u, err := parseUSD(n.str); err == nil {
			return u, true
		}
	}
	c.addf(n.off, "%s%s", what, budgetRule)
	return 0, false
}

// shellAllow reads shell.allow: non-empty strings, each once.
func (c *checker) shellAllow(n *node) []string {
	items, offs := c.stringList(n, "shell.allow")
	for i, s := range items {
		switch {
		case s == "":
			c.addf(offs[i], "shell.allow[%d] must not be empty", i)
		case slices.Contains(items[:i], s):
			c.addf(offs[i], "shell.allow[%d]: %q is listed twice", i, s)
		}
	}
	return items
}

// agentStage reads the keys only an agent stage has into s. on_fail,
// max_loops and timeout are read as for a command stage, by loopKeys.
func (c *checker) agentStage(n *node, m map[string]*node, s *Stage, info *stageInfo, wf *Workflow) {
	label := info.label
	s.Session = SessionContinue
	s.Network = NetworkOff
	s.BudgetUSD = wf.Defaults.BudgetUSD

	switch a, ok := m["agent"]; {
	case ok && (a.kind != kString || a.str == ""):
		c.addf(a.off, "%s: agent must be the name of an agent in agents", label)
	case ok:
		s.Agent = a.str
		if _, ok := wf.Agents[a.str]; !ok {
			msg := fmt.Sprintf("agent %q is not in agents", a.str)
			msg += hint(a.str, slices.Sorted(maps.Keys(wf.Agents)))
			c.addf(a.off, "%s: %s", label, msg)
		}
	case wf.Defaults.Agent != "":
		s.Agent = wf.Defaults.Agent
		if _, ok := wf.Agents[s.Agent]; !ok {
			c.addf(n.off, "%s: no agent: defaults.agent %q is not in agents", label, s.Agent)
		}
	case c.badDefaultAgent:
		// defaults.agent is reported; saying "no agent" here too is noise.
	default:
		c.addf(n.off, `%s: no agent: set "agent" on the stage or defaults.agent`, label)
	}

	switch a, ok := m["access"]; {
	case !ok:
		c.addf(n.off, `%s: missing "access" (read, write or full)`, label)
	case a.kind != kString || !slices.Contains([]string{AccessRead, AccessWrite, AccessFull}, a.str):
		c.addf(a.off, `%s: access must be %q, %q or %q%s`, label, AccessRead, AccessWrite, AccessFull, gotSuffix(a))
	case a.str == AccessFull && !wf.AllowFullAccess:
		c.addf(a.off, `%s: access "full" needs "allow_full_access": true at the top of the workflow`, label)
	default:
		s.Access = a.str
	}

	switch p, ok := m["prompt"]; {
	case !ok:
		c.addf(n.off, `%s: missing "prompt" (%s)`, label, promptWant)
	case p.kind != kString:
		c.addf(p.off, "%s: prompt must be a string", label)
	default:
		if msg := promptProblem(p.str); msg != "" {
			c.addf(p.off, "%s: %s", label, msg)
		} else {
			s.Prompt = p.str
		}
	}

	if p, ok := m["produces"]; ok {
		s.Produces, info.produceOffs = c.stringList(p, label+": produces")
		for i, name := range s.Produces {
			switch {
			case name == showDiff:
				c.addf(info.produceOffs[i], `%s: an artifact cannot be called %q: in show that name means the diff`, label, showDiff)
			case !idPattern.MatchString(name):
				c.addf(info.produceOffs[i], "%s: artifact name %q %s", label, name, nameRule)
			case slices.Contains(s.Produces[:i], name):
				c.addf(info.produceOffs[i], "%s: produces %q twice", label, name)
			}
		}
	}
	if p, ok := m["needs"]; ok {
		s.Needs, info.needsOffs = c.stringList(p, label+": needs")
	}

	if v, ok := m["session"]; ok {
		if v.kind == kString && (v.str == SessionContinue || v.str == SessionFresh) {
			s.Session = v.str
		} else {
			c.addf(v.off, `%s: session must be %q or %q%s`, label, SessionContinue, SessionFresh, gotSuffix(v))
		}
	}
	if v, ok := m["network"]; ok {
		if v.kind == kString && (v.str == NetworkOn || v.str == NetworkOff) {
			s.Network = v.str
		} else {
			c.addf(v.off, `%s: network must be %q or %q%s`, label, NetworkOn, NetworkOff, gotSuffix(v))
		}
	}
	if v, ok := m["budget_usd"]; ok {
		if u, ok := c.budget(v, label+": "); ok {
			s.BudgetUSD = u
		}
	}

	field, values, resultOK := "", []string(nil), true
	if r, ok := m["result"]; ok {
		s.Result, resultOK = c.result(r, label)
		for k, v := range s.Result {
			field, values = k, v
		}
	}
	if o, ok := m["on_result"]; ok {
		switch {
		case !resultOK:
			// The result is wrong and said so; its values are unknown.
		case s.Result == nil:
			c.addf(o.off, `%s: on_result needs "result"`, label)
		case o.kind != kObject:
			c.addf(o.off, "%s: on_result must be %s of result values to earlier stages", label, c.objectWord())
		default:
			s.OnResult = make(map[string]string, len(o.members))
			for _, mem := range given(o) {
				if !slices.Contains(values, mem.key) {
					msg := fmt.Sprintf("on_result key %q is not a value of result.%s", mem.key, field)
					msg += hint(mem.key, values)
					c.addf(mem.keyOff, "%s: %s", label, msg)
				}
				key := "on_result." + mem.key
				id, off := c.stageRef(mem.val, label, key)
				s.OnResult[mem.key] = id
				if id != "" {
					info.onResult = append(info.onResult, ref{key: key, id: id, off: off})
				}
			}
		}
	}
}

// gotSuffix returns ` (got "x")` for a string node, to end a message, and
// "" for any other.
func gotSuffix(n *node) string {
	if n.kind == kString {
		return fmt.Sprintf(" (got %q)", n.str)
	}
	return ""
}

// result reads an agent stage's result: at most one field, with a non-empty
// list of distinct values. It returns nil for an empty one, and false if
// anything is wrong.
func (c *checker) result(n *node, label string) (map[string][]string, bool) {
	if n.kind != kObject {
		c.addf(n.off, "%s: result must be %s of one field to its values", label, c.objectWord())
		return nil, false
	}
	fields := given(n)
	if len(fields) == 0 {
		return nil, true
	}
	ok := true
	for _, extra := range fields[1:] {
		c.addf(extra.keyOff, "%s: result may have only one field for now", label)
		ok = false
	}
	m := fields[0]
	if !resultPattern.MatchString(m.key) {
		c.addf(m.keyOff, "%s: result field %q %s", label, m.key, resultRule)
		ok = false
	}
	what := fmt.Sprintf("%s: result.%s", label, m.key)
	if m.val.kind != kArray || len(m.val.elems) == 0 {
		c.addf(m.val.off, "%s must be a non-empty list of values", what)
		return nil, false
	}
	values, offs := c.stringList(m.val, what)
	if len(values) != len(m.val.elems) {
		ok = false
	}
	for i, v := range values {
		switch {
		case !resultPattern.MatchString(v):
			c.addf(offs[i], "%s: result value %q %s", label, v, resultRule)
			ok = false
		case slices.Contains(values[:i], v):
			c.addf(offs[i], "%s: result value %q is listed twice", label, v)
			ok = false
		}
	}
	return map[string][]string{m.key: values}, ok
}

// promptProblem says what is wrong with a stage's prompt, or returns "".
func promptProblem(p string) string {
	if name, ok := strings.CutPrefix(p, BuiltinPrefix); ok {
		if slices.Contains(builtins, name) {
			return ""
		}
		msg := fmt.Sprintf("prompt: unknown built-in prompt %q", name)
		if h := hint(p, builtinPromptNames); h != "" {
			return msg + h
		}
		return msg + " (want builtin:spec, builtin:implement or builtin:review)"
	}
	return pathProblem("prompt", p)
}

// pathProblem says what is wrong with p as the value of key, a path
// relative to .jackstay/, or returns "".
func pathProblem(key, p string) string {
	switch {
	case p == "":
		return key + " must not be empty"
	case strings.HasPrefix(p, "/"):
		return fmt.Sprintf("%s %q must be a path relative to .jackstay/", key, p)
	case strings.Contains(p, `\`):
		return fmt.Sprintf(`%s %q must separate its parts with /, not \`, key, p)
	}
	parts := strings.Split(p, "/")
	if slices.Contains(parts, "..") {
		return fmt.Sprintf(`%s %q must stay inside .jackstay/: it has a ".." part`, key, p)
	}
	if slices.Contains(parts, "") {
		return fmt.Sprintf("%s %q has an empty part (a doubled or trailing /)", key, p)
	}
	return ""
}

// artifacts checks what the stages produce and need, across stages: an
// artifact is produced by one stage and is not named like a command stage,
// and what a stage needs is produced earlier. It returns each artifact's
// producing stage.
func (c *checker) artifacts(stages []Stage, infos []stageInfo) map[string]int {
	producer := make(map[string]int)
	for i, s := range stages {
		for k, name := range s.Produces {
			if !idPattern.MatchString(name) || slices.Contains(s.Produces[:k], name) {
				continue // reported already
			}
			if j, dup := producer[name]; dup {
				c.addf(infos[i].produceOffs[k], "%s: artifact %q is already produced by stage %q", infos[i].label, name, stages[j].ID)
				continue
			}
			producer[name] = i
			for _, t := range stages {
				if t.Type == TypeCommand && t.ID == name {
					c.addf(infos[i].produceOffs[k], "%s: artifact %q has the id of command stage %q; show could not tell them apart", infos[i].label, name, name)
					break
				}
			}
		}
	}
	for i, s := range stages {
		for k, name := range s.Needs {
			off := infos[i].needsOffs[k]
			j, ok := producer[name]
			switch {
			case !ok:
				msg := fmt.Sprintf("needs %q is not produced by an earlier stage", name)
				msg += hint(name, earlierArtifacts(producer, i))
				c.addf(off, "%s: %s", infos[i].label, msg)
			case j >= i:
				c.addf(off, "%s: needs %q is produced by stage %q, which does not come earlier", infos[i].label, name, stages[j].ID)
			}
		}
	}
	return producer
}

// earlierArtifacts lists, sorted, the artifacts produced before stage i.
func earlierArtifacts(producer map[string]int, i int) []string {
	var names []string
	for name, j := range producer {
		if j < i {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}
