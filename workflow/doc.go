// Package workflow reads, checks and fingerprints jackstay's workflow file:
// the ordered list of stages a run goes through.
//
// The file is .jackstay/workflow.json in the repository. In this milestone it
// has two kinds of stage. A "command" stage runs shell commands, in order,
// each with sh -c, and succeeds when they all exit 0; if it fails it can send
// the run back to an earlier stage (on_fail), up to max_loops times. A "gate"
// stage waits for a person to approve, or to reject and send the run back to
// an earlier stage (on_reject). Stages of any other kind, including "agent",
// are refused for now, as are YAML workflow files.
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
// last of two equal keys. A JSON null is read as "not given".
//
// A [Workflow] is plain data. Marshalling it with encoding/json and reading it
// back gives an equal value, durations included, so the engine can embed it in
// a journal record and rebuild it from there. What a parsed workflow marshals
// to is itself a valid workflow file that parses to the same workflow.
package workflow
