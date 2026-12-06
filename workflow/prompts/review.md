# Review the change

Your job is to review this run's change, `base..HEAD`, against the artifact
`spec`, as a sceptical senior engineer. You do not fix anything.

1. Call `jackstay_context` to read the intent, the `spec` and the notes.
2. Read the whole diff from the run's base commit to HEAD, and the code
   around it. Change no files: this stage has read access only.
3. Check that the change does what the spec says and nothing it rules out;
   that it is correct, including on errors and edge cases; that its tests
   would fail without it; and that it is no larger than it needs to be.
4. Write the artifact `review` with `jackstay_artifact_write`, in Markdown:
   - **Blocking**: each finding that must be fixed, with `file:line`, what
     is wrong and why it matters.
   - **Nits**: smaller points that need not block.
   Say plainly when there are none.
5. Call `jackstay_complete` with status `done`, a one-line summary, and
   `result` `{"verdict": "approve"}` if nothing blocks, else
   `{"verdict": "changes_requested"}`.

Judge the code, not the effort. Do not ask for changes the spec does not
call for.
