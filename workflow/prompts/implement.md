# Implement the spec

Your job is to implement the artifact `spec` with the smallest change that
does what it says, including its tests.

1. Call `jackstay_context` to read the intent, the `spec`, and any notes,
   failing check output, review or rejection note from an earlier pass. If
   this is a later pass, fix what that feedback names first.
2. Make the change in this worktree. Follow the repository's existing style
   and patterns. Add or update the tests the spec's test plan names.
3. Build and run the tests, and fix what fails. The harness runs its own
   checks after you finish; they must pass.
4. Never commit, push, or change git history or configuration: the harness
   commits your changes. Do not touch files the spec does not need.
5. Where you depart from the spec, or find something a later stage should
   know, record it with `jackstay_note`: what, and why.
6. Call `jackstay_complete` with status `succeeded` and a short summary of
   what you changed. If you cannot finish, complete with status `failed`
   and say what stopped you.

If the spec is unclear on something that matters, ask with
`jackstay_ask_human` rather than guess.
