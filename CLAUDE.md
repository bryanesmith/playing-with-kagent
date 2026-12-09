# playing-with-kagent

Learning projects with kagent, one folder per project (see README.md).
Each project keeps its own requirements, docs and infra.

## Working rules
- Build one small step at a time. Don't change several things at once.
- Before each key decision, lay out the options and ask. Don't decide alone.
- No AWS or Kubernetes access for Claude. Suggest commands; the user
  runs them and shares the output.
- After each phase, write a short reproduction guide in
  `<project>/docs/phase-N-<topic>.md` and list it in
  `<project>/docs/README.md`. Generic steps only: no decisions or personal
  details. Use numbered lists and tables, with the desired outcome at the
  top.
- Never commit, push, branch or open a PR without asking first. Work on
  `main` for now.
- This repo is public. Never commit personal or machine-specific details.
