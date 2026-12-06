// Package workflow reads, checks and fingerprints jackstay's workflow file:
// the ordered list of stages a run goes through.
//
// The file is .jackstay/workflow.yaml or .jackstay/workflow.json in the
// repository (not both); the two formats hold the same schema. It has three
// kinds of stage. A "command" stage runs shell commands, in order, each with
// sh -c, and succeeds when they all exit 0; if it fails it can send the run
// back to an earlier stage (on_fail), up to max_loops times. A "gate" stage
// waits for a person to approve, or to reject and send the run back to an
// earlier stage (on_reject). An "agent" stage is a session of one of the
// workflow's agents (Claude Code or Codex) with an access level, a prompt
// (a file under .jackstay/ or a built-in one), the artifacts it produces and
// needs, and optionally a structured result whose values can send the run
// back (on_result). Parse accepts agent stages and fills in their defaults
// (the agent, session, network, budget, timeout and max_loops); the daemon
// runs one only if each agent's runner, or its fallback, is supported. Parse has no file
// system: it checks a prompt's path, and [Workflow.PromptFiles] lists the
// files for the caller to check.
//
// [Find] looks for the file in a repository, [Load] finds, reads and parses
// it, and [Parse] turns bytes into a [Workflow], applying defaults and
// checking everything it can. [Digest] names the file's exact bytes, which is
// what a run records so that it never changes workflow midway.
//
// Parse is strict. Unknown keys, duplicate keys, keys that do not belong to
// the stage's type, values of the wrong type and links to stages that do not
// exist or do not come earlier are all errors, and all of them are reported
// together, each with the file, line and column of the offending key or value
// and, for a mistyped key, a suggestion. The positions come from walking the
// JSON itself, not from encoding/json's decoder, which would silently keep the
// last of two equal keys. A JSON null as the value of a key is read as "not
// given", in every object (an agent, a result field or an on_result entry set
// to null is left out); a null in a list is an error.
//
// YAML is read by internal/yamlite, a strict reader of a small subset, into
// the same tree, so the checks and messages are shared. Every YAML scalar is
// a string; where the schema wants an integer it accepts one written as
// ^-?[0-9]+$, and where it wants a boolean exactly true or false, quoted or
// not; a budget_usd is written like 5 or 0.50 (no sign, no exponent, at most
// two decimal places) and kept in cents ([USD]). JSON keeps its types: a
// JSON string is never a number. Parse picks the format by the file name's
// extension (see [IsYAML]).
//
// A [Workflow] is plain data. Marshalling it with encoding/json and reading it
// back gives an equal value, durations and budgets included, so the engine
// can embed it in a journal record and rebuild it from there. What a parsed
// workflow marshals to is itself a valid workflow file that parses to the
// same workflow.
package workflow
