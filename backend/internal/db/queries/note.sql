-- Note queries

-- name: GetNote :one
SELECT * FROM note WHERE id = $1;

-- name: ListContactNotes :many
SELECT * FROM note
WHERE contact_id = $1
ORDER BY created_at DESC
LIMIT $2 OFFSET $3;

-- name: CreateNote :one
INSERT INTO note (contact_id, body, category)
VALUES ($1, $2, $3)
RETURNING *;

-- name: UpdateNote :one
UPDATE note SET
  body = $2,
  category = $3,
  updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: DeleteNote :exec
DELETE FROM note WHERE id = $1;

-- name: CountContactNotes :one
SELECT COUNT(*) FROM note WHERE contact_id = $1;

-- name: GetContactNoteByCategory :one
-- Get a single note for a contact by category (e.g., 'notepad')
SELECT * FROM note
WHERE contact_id = $1 AND category = $2;

-- name: DeleteContactNoteByCategory :exec
-- Delete a note for a contact by category
DELETE FROM note
WHERE contact_id = $1 AND category = $2;

-- name: CreateNoteWithTimestamp :one
-- Create a note with a specific created_at timestamp (for migrations)
INSERT INTO note (contact_id, body, category, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: UpsertContactNoteByCategory :one
-- Insert or update a note for a contact by category (atomic operation for concurrent safety)
-- Note: This uses the unique index on (contact_id) WHERE category = 'notepad'
INSERT INTO note (contact_id, body, category)
VALUES ($1, $2, $3)
ON CONFLICT (contact_id) WHERE category = 'notepad'
DO UPDATE SET body = EXCLUDED.body, updated_at = NOW()
RETURNING *;

-- name: ListContactNotesPage :many
-- One page of a live contact's notes of every category, newest first with
-- the id as tie-breaker. A page after the first starts after the given
-- note's (created_at, id). A soft-deleted contact's notes are not read.
SELECT note.* FROM note
JOIN live_contact c ON c.id = note.contact_id
WHERE note.contact_id = sqlc.arg(contact_id)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (note.created_at, note.id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY note.created_at DESC, note.id DESC
LIMIT sqlc.arg(row_limit);

-- name: CreateNoteWithSourceRef :one
-- Inserts a note naming the row that wrote it, such as mcp:<call id>.
INSERT INTO note (contact_id, body, category, source_ref)
VALUES (sqlc.arg(contact_id), sqlc.arg(body), sqlc.arg(category), sqlc.arg(source_ref))
RETURNING *;

-- name: AppendToContactNotepad :one
-- Appends separator and text to the contact's notepad, or creates the
-- notepad holding the text, in one statement: the update runs under the
-- notepad row's lock on the body as it stands then. No row comes back when
-- the result would hold more than max_chars characters, and nothing changes.
-- created is true when the statement inserted the notepad: an inserted row
-- has no deleting or locking transaction, so its xmax is 0.
INSERT INTO note (contact_id, body, category)
SELECT sqlc.arg(contact_id), sqlc.arg(text)::text, 'notepad'
WHERE char_length(sqlc.arg(text)::text) <= sqlc.arg(max_chars)::int
ON CONFLICT (contact_id) WHERE category = 'notepad'
DO UPDATE SET body = note.body || sqlc.arg(separator)::text || EXCLUDED.body, updated_at = NOW()
WHERE char_length(note.body) + char_length(sqlc.arg(separator)::text) + char_length(EXCLUDED.body) <= sqlc.arg(max_chars)::int
RETURNING id, contact_id, body, category, created_at, updated_at, source_ref, (xmax = 0)::boolean AS created;
