# Agent Instructions

Read and follow `.agents/rules/core.md`. If its contents are already loaded into the session, use that context rather than reading it again.

Personal CRM is a single-user, local-first CRM. Production runs on a Raspberry Pi, reached over Tailscale. Run `make help` from the project root for the command reference.

## Context discovery

Load as needed, not upfront:

- Code review standards: `.agents/rules/code-review.md`
- Behavior specs (intended-behavior SSOT): `spec/README.md`
- Cross-layer change checklist: `.agents/guides/change-checklist.md`
- Domain troubleshooting: `.agents/guides/backend-troubleshooting.md`, `.agents/guides/frontend-troubleshooting.md` (read relevant entries only)

## Where knowledge goes

Repo rules get anything another agent or environment needs. Private memory gets what is specific to one machine or account. If a fresh agent in a clean checkout would need it, commit it.

## Privacy

Never include PII in code, comments, commit messages, PR descriptions, GitHub issues, plan docs, or any other repo artifact. PII is real contact names, email addresses, phone numbers, contact UUIDs, account IDs, production hostnames, and anything else that could identify a real person or system. Use placeholders ("contact A", "the affected contact", `<prod-host>`), redact UUIDs, and keep specifics in private notes outside the repo. The data in this CRM is real, and a leak into git history is irreversible.

`.agents/log/` is gitignored scratch space for raw production observations and verification evidence. Design documents (classes: spec, arc, plan, progress, exploration, review, roadmap, research, pr, archive) live in the breq memory store, reached at `.agents/docs/<class>/`; a fresh clone has no `.agents/docs/`, so no tracked file points there.
