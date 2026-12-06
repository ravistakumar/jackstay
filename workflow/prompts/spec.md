# Write the spec

Your job is to turn the intent of this run into a spec that someone else
can implement without guessing. You do not write code.

1. Call `jackstay_context` to read the intent, these instructions, earlier
   artifacts and notes, and any answers you were given.
2. Read the repository to understand the code the intent touches. Change no
   files: this stage has read access only.
3. If one question blocks you, and the code cannot answer it, ask it with
   `jackstay_ask_human`. Ask at most one question, and make it one a person
   can answer in a sentence. Otherwise decide, and say what you assumed.
4. Write the artifact `spec` with `jackstay_artifact_write`, in Markdown,
   with these sections:
   - **Goal**: what changes for the user, in a few sentences.
   - **Non-goals**: what this change does not do.
   - **Design**: how it works, and why this way rather than another.
   - **Files**: the files to add or change, and what changes in each.
   - **Test plan**: the tests that prove it works, including failure cases.
   - **Risks**: what could go wrong, and the assumptions you made.
5. Call `jackstay_complete` with status `succeeded` and a one-line summary.
   If you cannot write a spec, complete with status `failed` and say why.

Keep the spec as small as the intent allows. Prefer the repository's
existing patterns to new ones.
