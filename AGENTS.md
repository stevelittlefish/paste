# Repository instructions

## Git workflow

- Work directly on the `main` branch unless the user explicitly asks for a
  different branch or workflow.
- When the requested work is complete, commit it directly to `main` unless the
  user explicitly asks not to commit.
- Before committing, run the relevant tests and `git diff --check`.
- Write a detailed commit message:
  - Use a concise imperative summary line.
  - Add a body explaining the important implementation and behaviour changes.
  - Add this trailer exactly:

    `Co-authored-by: gpt-5.6-sol <noreply@openai.com>`
- Do not push unless the user asks for a push.
