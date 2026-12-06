package workflow

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ravistakumar/jackstay/internal/yamlite"
)

// A Problem is one thing wrong with a workflow file.
type Problem struct {
	// File is the name the file was given to [Parse].
	File string
	// Line and Col say where the problem is, counting from 1, with columns
	// counted in characters. Both are zero when no position is known.
	Line, Col int
	// Msg says what is wrong.
	Msg string
}

// String renders the problem as "file:line:col: message", or "file: message"
// when there is no position.
// ValidStageID reports whether s is a stage ID Parse accepts. Stage IDs
// become parts of paths, so a workflow that did not come from Parse (one
// read back from a journal) is checked with it.
func ValidStageID(s string) bool { return idPattern.MatchString(s) }

func (p Problem) String() string {
	if p.Line > 0 {
		return fmt.Sprintf("%s:%d:%d: %s", p.File, p.Line, p.Col, p.Msg)
	}
	return fmt.Sprintf("%s: %s", p.File, p.Msg)
}

// Error is what [Parse] returns for a file it refuses. It holds every problem
// found, in the order they appear in the file.
type Error struct {
	Problems []Problem
}

// Error returns the problems, one per line.
func (e *Error) Error() string {
	if len(e.Problems) == 0 {
		return "workflow: invalid workflow"
	}
	lines := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		lines[i] = p.String()
	}
	return strings.Join(lines, "\n")
}

var (
	idPattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

const (
	idRule      = `id must match ^[a-z][a-z0-9-]{0,31}$ (lowercase letters, digits and hyphens; start with a letter; at most 32 characters)`
	maxLoopsMax = 20
	showDiff    = "diff" // in a gate's show list, always the diff
)

// The keys each object may have, in the order suggestions prefer them.
var (
	topKeys       = []string{"version", "defaults", "agents", "workspace", "env", "shell", "allow_full_access", "stages"}
	defaultsKeys  = []string{"agent", "timeout", "budget_usd"}
	workspaceKeys = []string{"root", "setup"}
	envKeys       = []string{"pass", "secret"}
	commandKeys   = []string{"id", "type", "run", "on_fail", "max_loops", "idempotent", "timeout"}
	gateKeys      = []string{"id", "type", "show", "on_reject", "expires"}
	anyStageKeys  = []string{"id", "type", "run", "on_fail", "max_loops", "idempotent", "timeout", "show", "on_reject", "expires",
		"agent", "access", "prompt", "produces", "needs", "session", "network", "budget_usd", "result", "on_result"}
)

// Keys that are valid, but only on other types of stage, for each type. A
// key only agent stages have is simply unknown on the others.
var (
	gateOnly   = map[string]string{"show": TypeGate, "on_reject": TypeGate, "expires": TypeGate}
	notOnGate  = map[string]string{"run": TypeCommand, "idempotent": TypeCommand, "on_fail": "command and agent", "max_loops": "command and agent", "timeout": "command and agent"}
	notOnAgent = map[string]string{"run": TypeCommand, "idempotent": TypeCommand, "show": TypeGate, "on_reject": TypeGate, "expires": TypeGate}
	stageTypes = []string{TypeCommand, TypeGate, TypeAgent}
)

// Parse reads a workflow file. name is what the file is called in messages,
// and its extension chooses the format: .yaml or .yml is YAML (see
// [IsYAML]), anything else JSON. It fills in defaults and checks everything
// it can. If anything is wrong it returns a nil Workflow and an *[Error]
// listing every problem.
func Parse(name string, data []byte) (*Workflow, error) {
	src := newSource(name, data)
	c := &checker{src: src}
	var root *node
	if IsYAML(name) {
		c.yaml = true
		y, err := yamlite.Parse(data)
		if err != nil {
			var ye *yamlite.Error
			if !errors.As(err, &ye) {
				return nil, fmt.Errorf("workflow: %s: reading the YAML: %w", name, err)
			}
			c.addf(ye.Off, "invalid YAML: %s", ye.Msg)
			return nil, c.err()
		}
		root = fromYAML(y)
	} else {
		if off, msg, bad := syntaxError(data); bad {
			c.addf(off, "invalid JSON: %s", msg)
			return nil, c.err()
		}
		var dups []dupKey
		var err error
		root, dups, err = parseTree(data)
		if err != nil {
			return nil, fmt.Errorf("workflow: %s: reading the JSON: %w", name, err)
		}
		for _, d := range dups {
			first, _ := src.lineCol(d.firstOff)
			c.addf(d.off, "duplicate key %q (first at line %d)", d.key, first)
		}
	}
	wf := c.workflow(root)
	if err := c.err(); err != nil {
		return nil, err
	}
	return wf, nil
}

type issue struct {
	off int
	msg string
}

// A checker walks the tree of a workflow file, collecting what is wrong with
// it and building the Workflow as it goes.
type checker struct {
	src    *source
	yaml   bool // the file is YAML
	issues []issue
	// badDefaultAgent is set when defaults.agent is given but is not a
	// name: stages that would inherit it say nothing more.
	badDefaultAgent bool
}

func (c *checker) addf(off int, format string, args ...any) {
	c.issues = append(c.issues, issue{off, fmt.Sprintf(format, args...)})
}

// err returns the issues, in file order, as an *Error, or nil if there are none.
func (c *checker) err() error {
	if len(c.issues) == 0 {
		return nil
	}
	sort.SliceStable(c.issues, func(i, j int) bool { return c.issues[i].off < c.issues[j].off })
	e := &Error{Problems: make([]Problem, len(c.issues))}
	for i, is := range c.issues {
		line, col := c.src.lineCol(is.off)
		e.Problems[i] = Problem{File: c.src.name, Line: line, Col: col, Msg: is.msg}
	}
	return e
}

func (c *checker) workflow(root *node) *Workflow {
	if root.kind != kObject {
		if c.yaml {
			c.addf(root.off, "a workflow must be a mapping of keys to values")
		} else {
			c.addf(root.off, "a workflow must be a JSON object")
		}
		return nil
	}
	wf := &Workflow{Defaults: Defaults{Timeout: DefaultTimeout}, Workspace: Workspace{Root: RootData}}
	m := c.members(root, "", topKeys, nil)

	if n, ok := m["version"]; !ok {
		c.addf(root.off, `missing "version" (it must be 1)`)
	} else if v, ok := intValue(n); !ok || v != 1 {
		c.addf(n.off, "version must be 1")
	} else {
		wf.Version = 1
	}

	var defaultAgent *node
	if n, ok := m["defaults"]; ok && c.object(n, "defaults") {
		dm := c.members(n, "defaults", defaultsKeys, nil)
		defaultAgent = dm["agent"]
		if t, ok := dm["timeout"]; ok {
			if d, ok := c.duration(t, "defaults.timeout"); ok {
				wf.Defaults.Timeout = d
			}
		}
		if b, ok := dm["budget_usd"]; ok {
			if u, ok := c.budget(b, "defaults."); ok {
				wf.Defaults.BudgetUSD = u
			}
		}
	}

	if n, ok := m["agents"]; ok {
		wf.Agents = c.agents(n)
	}
	if defaultAgent != nil {
		wf.Defaults.Agent = c.defaultAgent(defaultAgent, wf.Agents)
	}

	if n, ok := m["workspace"]; ok && c.object(n, "workspace") {
		wm := c.members(n, "workspace", workspaceKeys, nil)
		if r, ok := wm["root"]; ok {
			switch {
			case r.kind == kString && r.str == RootData:
				wf.Workspace.Root = r.str
			case r.kind == kString && r.str == RootSibling:
				// Accepted by the schema but not built: refused rather than
				// silently ignored (worktrees would land in the data dir).
				c.addf(r.off, `workspace.root "sibling" is not supported until M2: worktrees live under the data dir ("data")`)
			case r.kind == kString:
				c.addf(r.off, `workspace.root must be "data" or "sibling" (got %q)`, r.str)
			default:
				c.addf(r.off, `workspace.root must be "data" or "sibling"`)
			}
		}
		if s, ok := wm["setup"]; ok {
			wf.Workspace.Setup, _ = c.stringList(s, "workspace.setup")
			if len(wf.Workspace.Setup) > 0 && len(wf.Workspace.Setup) == len(s.elems) {
				// Nothing runs setup commands yet: refused, not ignored.
				c.addf(s.off, `workspace.setup is not supported until M2: run setup commands in a command stage`)
			}
		}
	}

	if n, ok := m["env"]; ok && c.object(n, "env") {
		em := c.members(n, "env", envKeys, nil)
		if p, ok := em["pass"]; ok {
			wf.Env.Pass = c.envNames(p, "env.pass")
		}
		if s, ok := em["secret"]; ok {
			wf.Env.Secret = c.envNames(s, "env.secret")
		}
	}

	if n, ok := m["shell"]; ok && c.object(n, "shell") {
		sm := c.members(n, "shell", shellKeys, nil)
		if a, ok := sm["allow"]; ok {
			wf.Shell.Allow = c.shellAllow(a)
		}
	}

	if n, ok := m["allow_full_access"]; ok {
		if v, ok := boolValue(n); ok {
			wf.AllowFullAccess = v
		} else {
			c.addf(n.off, "allow_full_access must be true or false")
		}
	}

	switch sn, ok := m["stages"]; {
	case !ok:
		c.addf(root.off, "at least one stage is required")
	case sn.kind != kArray:
		c.addf(sn.off, "stages must be a list")
	case len(sn.elems) == 0:
		c.addf(sn.off, "at least one stage is required")
	default:
		wf.Stages = c.stages(sn, wf)
	}
	return wf
}

// members checks the keys of the object n against known and returns the
// values of those that are valid. A key whose value is null is treated as
// absent. scope names the object in messages ("" for the top level). If known
// is nil any key is allowed. foreign maps a key that is valid only on another
// type of stage to that type.
func (c *checker) members(n *node, scope string, known []string, foreign map[string]string) map[string]*node {
	prefix := ""
	if scope != "" {
		prefix = scope + ": "
	}
	out := make(map[string]*node, len(n.members))
	for _, m := range n.members {
		switch {
		case known == nil || slices.Contains(known, m.key):
			if m.val.kind != kNull {
				out[m.key] = m.val
			}
		case foreign[m.key] != "":
			c.addf(m.keyOff, "%skey %q is only valid on %s stages", prefix, m.key, foreign[m.key])
		default:
			msg := fmt.Sprintf("unknown key %q", m.key)
			msg += hint(m.key, known)
			c.addf(m.keyOff, "%s%s", prefix, msg)
		}
	}
	return out
}

// given returns the members of the object n whose value is not null: a key
// whose value is null is not given.
func given(n *node) []member {
	out := make([]member, 0, len(n.members))
	for _, m := range n.members {
		if m.val.kind != kNull {
			out = append(out, m)
		}
	}
	return out
}

// objectWord is what the file's format calls a set of keys and values, with
// its article: "an object" in JSON, "a mapping" in YAML.
func (c *checker) objectWord() string {
	if c.yaml {
		return "a mapping"
	}
	return "an object"
}

func (c *checker) object(n *node, what string) bool {
	if n.kind != kObject {
		c.addf(n.off, "%s must be %s", what, c.objectWord())
		return false
	}
	return true
}

// strings reads a list of strings. It returns the strings and the offset of
// each; an element that is not a string is reported and left out. A list that
// is empty comes back non-nil.
func (c *checker) stringList(n *node, what string) ([]string, []int) {
	if n.kind != kArray {
		c.addf(n.off, "%s must be a list of strings", what)
		return nil, nil
	}
	items := make([]string, 0, len(n.elems))
	offs := make([]int, 0, len(n.elems))
	for i, el := range n.elems {
		if el.kind != kString {
			c.addf(el.off, "%s[%d] must be a string", what, i)
			continue
		}
		items = append(items, el.str)
		offs = append(offs, el.off)
	}
	return items, offs
}

func (c *checker) envNames(n *node, what string) []string {
	items, offs := c.stringList(n, what)
	for i, name := range items {
		if !envPattern.MatchString(name) {
			c.addf(offs[i], "%s[%d]: %q is not an environment variable name", what, i, name)
		}
	}
	return items
}

func (c *checker) duration(n *node, what string) (Duration, bool) {
	if n.kind != kString {
		c.addf(n.off, `%s must be a duration string such as "45m"`, what)
		return 0, false
	}
	d, err := parseDuration(n.str)
	if err != nil {
		c.addf(n.off, "%s: %q %v", what, n.str, err)
		return 0, false
	}
	return d, true
}

// intPattern is how an integer is written in a YAML scalar.
var intPattern = regexp.MustCompile(`^-?[0-9]+$`)

// intValue reads a JSON number written as an integer, or a YAML scalar
// that is one.
func intValue(n *node) (int64, bool) {
	switch {
	case n.kind == kNumber:
	case n.kind == kString && n.yaml && intPattern.MatchString(n.str):
	default:
		return 0, false
	}
	v, err := strconv.ParseInt(n.str, 10, 64)
	return v, err == nil
}

// boolValue reads a JSON boolean, or a YAML scalar that is exactly true or
// false.
func boolValue(n *node) (bool, bool) {
	switch {
	case n.kind == kBool:
		return n.b, true
	case n.kind == kString && n.yaml && (n.str == "true" || n.str == "false"):
		return n.str == "true", true
	}
	return false, false
}

// A stageInfo is what the checks across stages need to know about a stage
// beyond the Stage itself.
type stageInfo struct {
	label       string // `stage "build"`, or `stage #2` when it has no usable id
	idOff       int
	onFailOff   int
	onRejectOff int
	showOffs    []int
	produceOffs []int
	needsOffs   []int
	onResult    []ref
}

// A ref is a key whose value names a stage, such as "on_result.redo".
type ref struct {
	key, id string
	off     int
}

func (c *checker) stages(list *node, wf *Workflow) []Stage {
	stages := make([]Stage, len(list.elems))
	infos := make([]stageInfo, len(list.elems))
	for i, n := range list.elems {
		stages[i], infos[i] = c.stage(n, i, wf)
	}
	c.links(stages, infos)
	return stages
}

func (c *checker) stage(n *node, i int, wf *Workflow) (Stage, stageInfo) {
	info := stageInfo{label: fmt.Sprintf("stage #%d", i+1), idOff: n.off, onFailOff: n.off, onRejectOff: n.off}
	var s Stage
	if n.kind != kObject {
		c.addf(n.off, "stage #%d must be %s", i+1, c.objectWord())
		return s, info
	}

	// The id names the stage in every later message and the type decides which
	// keys are valid, so look at them before the rest.
	var idNode, typeNode *node
	for _, m := range n.members {
		switch {
		case m.key == "id" && m.val.kind != kNull:
			idNode = m.val
		case m.key == "type" && m.val.kind != kNull:
			typeNode = m.val
		}
	}
	if idNode != nil && idNode.kind == kString && idNode.str != "" {
		info.label = fmt.Sprintf("stage %q", idNode.str)
	}
	label := info.label

	known, foreign := anyStageKeys, map[string]string(nil)
	switch {
	case typeNode == nil:
		c.addf(n.off, `%s: missing "type" (command, gate or agent)`, label)
	case typeNode.kind != kString:
		c.addf(typeNode.off, "%s: type must be a string", label)
	default:
		switch s.Type = typeNode.str; s.Type {
		case TypeCommand:
			known, foreign = commandKeys, gateOnly
		case TypeGate:
			known, foreign = gateKeys, notOnGate
		case TypeAgent:
			known, foreign = agentStageKeys, notOnAgent
		default:
			msg := fmt.Sprintf("unknown type %q", s.Type)
			if h := hint(s.Type, stageTypes); h != "" {
				msg += h
			} else {
				msg += fmt.Sprintf(" (want %q, %q or %q)", TypeCommand, TypeGate, TypeAgent)
			}
			c.addf(typeNode.off, "%s: %s", label, msg)
		}
	}

	m := c.members(n, label, known, foreign)

	switch id, ok := m["id"]; {
	case !ok:
		c.addf(n.off, `%s: missing "id"`, label)
	case id.kind != kString:
		c.addf(id.off, "%s: id must be a string", label)
	default:
		s.ID = id.str
		info.idOff = id.off
		if !idPattern.MatchString(s.ID) {
			c.addf(id.off, "%s: %s", label, idRule)
		}
	}

	switch s.Type {
	case TypeCommand:
		s.Idempotent = true
		c.loopKeys(m, &s, &info, wf.Defaults.Timeout)
		if r, ok := m["run"]; ok {
			s.Run, _ = c.stringList(r, label+": run")
		}
		if b, ok := m["idempotent"]; ok {
			if v, ok := boolValue(b); ok {
				s.Idempotent = v
			} else {
				c.addf(b.off, "%s: idempotent must be true or false", label)
			}
		}
	case TypeAgent:
		c.loopKeys(m, &s, &info, wf.Defaults.Timeout)
		c.agentStage(n, m, &s, &info, wf)
	case TypeGate:
		if sh, ok := m["show"]; ok {
			s.Show, info.showOffs = c.stringList(sh, label+": show")
		}
		if t, ok := m["on_reject"]; ok {
			s.OnReject, info.onRejectOff = c.stageRef(t, label, "on_reject")
		}
		if e, ok := m["expires"]; ok {
			if d, ok := c.duration(e, label+": expires"); ok {
				s.Expires = d
			}
		}
	}
	return s, info
}

// loopKeys reads the keys command and agent stages share: on_fail,
// max_loops and timeout, filling in their defaults.
func (c *checker) loopKeys(m map[string]*node, s *Stage, info *stageInfo, defTimeout Duration) {
	label := info.label
	s.MaxLoops = DefaultMaxLoops
	s.Timeout = defTimeout
	if t, ok := m["on_fail"]; ok {
		s.OnFail, info.onFailOff = c.stageRef(t, label, "on_fail")
	}
	if l, ok := m["max_loops"]; ok {
		if v, ok := intValue(l); ok && v >= 1 && v <= maxLoopsMax {
			s.MaxLoops = int(v)
		} else {
			c.addf(l.off, "%s: max_loops must be an integer from 1 to %d", label, maxLoopsMax)
		}
	}
	if t, ok := m["timeout"]; ok {
		if d, ok := c.duration(t, label+": timeout"); ok {
			s.Timeout = d
		}
	}
}

// stageRef reads the value of on_fail, on_reject or an on_result entry: the id of a stage. It
// returns the id and where it is; whether that stage exists is checked once
// every stage is known.
func (c *checker) stageRef(n *node, label, key string) (string, int) {
	if n.kind != kString || n.str == "" {
		c.addf(n.off, "%s: %s must be the id of an earlier stage", label, key)
		return "", n.off
	}
	return n.str, n.off
}

// links checks what depends on more than one stage: ids are unique;
// on_fail, on_reject and on_result name stages that come earlier; artifacts
// are produced once and needed later; and show names what came earlier.
func (c *checker) links(stages []Stage, infos []stageInfo) {
	index := make(map[string]int, len(stages)) // an id to its first stage
	for i, s := range stages {
		if s.ID == "" {
			continue
		}
		if j, dup := index[s.ID]; dup {
			line, _ := c.src.lineCol(infos[j].idOff)
			c.addf(infos[i].idOff, "%s: duplicate id (stage #%d on line %d already uses it)", infos[i].label, j+1, line)
			continue
		}
		index[s.ID] = i
	}

	// earlier lists the ids before stage i, optionally only command stages.
	earlier := func(i int, commandsOnly bool) []string {
		var ids []string
		for _, s := range stages[:i] {
			if s.ID != "" && (!commandsOnly || s.Type == TypeCommand) {
				ids = append(ids, s.ID)
			}
		}
		return ids
	}
	// target checks that the stage named by key at off is an earlier one.
	target := func(i, off int, key, name string) {
		j, ok := index[name]
		switch {
		case !ok:
			msg := fmt.Sprintf("%s %q is not an earlier stage", key, name)
			msg += hint(name, earlier(i, false))
			c.addf(off, "%s: %s", infos[i].label, msg)
		case j == i:
			c.addf(off, "%s: %s %q is the stage itself; it must name an earlier stage", infos[i].label, key, name)
		case j > i:
			c.addf(off, "%s: %s %q is a later stage; it must name an earlier stage", infos[i].label, key, name)
		}
	}

	producer := c.artifacts(stages, infos)
	for i, s := range stages {
		if s.OnFail != "" {
			target(i, infos[i].onFailOff, "on_fail", s.OnFail)
		}
		for _, r := range infos[i].onResult {
			target(i, r.off, r.key, r.id)
		}
		if s.OnReject != "" {
			target(i, infos[i].onRejectOff, "on_reject", s.OnReject)
		}
		for k, item := range s.Show {
			c.showItem(i, infos[i].showOffs[k], item, stages, index, producer, earlier(i, true), infos[i].label)
		}
	}
}

// showOptions says what a show item may be.
const showOptions = `"diff", an artifact of an earlier stage or an earlier command stage`

// showItem checks one item of a gate's show list: "diff", an artifact
// produced by an earlier stage, or the id of an earlier command stage, in
// that order.
func (c *checker) showItem(i, off int, item string, stages []Stage, index, producer map[string]int, commands []string, label string) {
	if item == showDiff {
		return
	}
	if j, ok := producer[item]; ok {
		if j >= i {
			c.addf(off, "%s: show item %q is produced by stage %q, which does not come earlier", label, item, stages[j].ID)
		}
		return
	}
	j, ok := index[item]
	switch {
	case !ok:
		msg := fmt.Sprintf("show item %q is not %s", item, showOptions)
		cands := slices.Concat([]string{showDiff}, earlierArtifacts(producer, i), commands)
		msg += hint(item, cands)
		c.addf(off, "%s: %s", label, msg)
	case j >= i:
		c.addf(off, "%s: show item %q is not an earlier stage; it must be %s", label, item, showOptions)
	case stages[j].Type != TypeCommand:
		c.addf(off, "%s: show item %q is not a command stage; it must be %s", label, item, showOptions)
	}
}

// hint returns `; did you mean "x"?`, to end a message, when x is the
// candidate closest to s (see suggest), or "" when none is close.
func hint(s string, candidates []string) string {
	if sug := suggest(s, candidates); sug != "" {
		return fmt.Sprintf("; did you mean %q?", sug)
	}
	return ""
}

// suggest returns the candidate closest to s if it is within two edits of it
// (the first of equally close ones), or "" if none is or s is a candidate.
func suggest(s string, candidates []string) string {
	best, bestDist := "", 3
	for _, cand := range candidates {
		if cand == s {
			return ""
		}
		if d := editDistance(s, cand, bestDist-1); d < bestDist {
			best, bestDist = cand, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between a and b, in characters. If
// it exceeds limit, any value above limit may be returned.
func editDistance(a, b string, limit int) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) > len(rb) {
		ra, rb = rb, ra
	}
	if len(rb)-len(ra) > limit {
		return len(rb) - len(ra)
	}
	prev := make([]int, len(ra)+1)
	cur := make([]int, len(ra)+1)
	for i := range prev {
		prev[i] = i
	}
	for j := 1; j <= len(rb); j++ {
		cur[0] = j
		for i := 1; i <= len(ra); i++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[i] = min(prev[i]+1, cur[i-1]+1, prev[i-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(ra)]
}
