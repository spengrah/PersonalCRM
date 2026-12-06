#!/usr/bin/env bash
# migrations-immutable-check.sh <BASE>
#
# Fails when the branch changes a statement in a migration that BASE already
# has. Production applied that migration as BASE has it, so an edit would never
# reach production and would make fresh databases differ from it. Write a new
# migration instead.
#
# Comment-only edits pass: the comparison strips `--` comments and collapses
# whitespace. Renames and deletions fail.
set -euo pipefail

base="${1:?usage: migrations-immutable-check.sh <base-ref>}"
merge_base="$(git merge-base "$base" HEAD)"

statements() {
  sed -E 's/--.*$//' | tr -s '[:space:]' ' '
}

fail=0
while IFS=$'\t' read -r status path _; do
  case "$path" in backend/migrations/[0-9]*_*.sql) ;; *) continue ;; esac
  if [[ "$status" != M ]]; then
    echo "migrations: $path was renamed or deleted; add a new migration instead" >&2
    fail=1
    continue
  fi
  if [[ "$(git show "$merge_base:$path" | statements)" != "$(git show "HEAD:$path" | statements)" ]]; then
    echo "migrations: $path changes a statement of a merged migration; add a new migration instead" >&2
    fail=1
  fi
done < <(git diff --name-status --no-renames --diff-filter=MD "$merge_base" HEAD -- backend/migrations)

[[ "$fail" -eq 0 ]] && echo "OK: merged migrations unchanged"
exit "$fail"
