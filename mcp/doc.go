// Package mcp is jackstay's tool server: `jackstay mcp --attempt-dir DIR`,
// the stdio MCP server that an agent CLI (Claude Code, Codex, the fake
// agent) starts for one attempt. It is the agent's side of the attempt's
// mailbox and the only way an agent acts on its run.
//
// It speaks newline-delimited JSON-RPC 2.0 on stdin and stdout and serves
// six tools (jackstay_context, jackstay_artifact_read and _write,
// jackstay_note, jackstay_ask_human, jackstay_complete) from a compiled-in
// table. It checks each call against the attempt's context.json, which the
// daemon writes before the agent starts ([Context]), and spools every call
// that changes state as a durable file in the attempt's out/ directory
// ([Request]), numbered under a flock so that names sort and a restarted
// server continues the sequence. It answers those calls itself once the
// file is durable, so the daemon need not be running; only a question waits
// for the daemon's [Reply] in in/, and only for a while. Reads are served
// from context.json, the artifact files the daemon places beside it, and
// the attempt's own spool.
//
// The path of the attempt directory is the credential: there is no token.
// A forged in/ file only misleads the agent that wrote it, because the
// daemon's journal is the record.
package mcp
