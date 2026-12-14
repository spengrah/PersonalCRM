-- Reverses 111: drops the MCP tables and note.source_ref.

BEGIN;

ALTER TABLE note DROP COLUMN source_ref;
DROP TABLE mcp_change;
DROP TABLE mcp_call;
DROP TABLE mcp_credential;
DROP TABLE mcp_agent;

COMMIT;
