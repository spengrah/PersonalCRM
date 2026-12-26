// Package mcpimports holds the MCP server's read-only import queue tool:
// list_import_candidates. Triage actions (import, link, ignore) stay in the
// GUI.
package mcpimports

import (
	"context"
	"encoding/json"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// maxCandidatesForSorting matches the import queue's global sort bound so
// confidence ranking matches GET /api/v1/imports/candidates.
const maxCandidatesForSorting = 10000

// ImportTools is the import queue tools' registration group. It panics when
// suggestions is nil.
func ImportTools(suggestions *service.SuggestionService) []mcp.Tool {
	if suggestions == nil {
		panic("mcpimports: ImportTools needs the suggestion service")
	}
	return []mcp.Tool{
		mcp.Read("list_import_candidates",
			"List unmatched external contacts waiting in the import queue, sorted by suggested-match confidence descending, then display name, then id. Read-only: use it to help identify people in the queue (such as unnamed WhatsApp numbers); Spencer imports, links or ignores them in the GUI. Text fields over 2,000 characters are cut short and marked truncated.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listImportCandidates(suggestions)),
	}
}

type listImportCandidatesInput struct {
	mcp.Call
	mcp.PageInput
	Source                    string `json:"source,omitempty" jsonschema:"Only candidates from this source, such as whatsapp, telegram, gcontacts, icloud or gmail."`
	IncludeUnresolvedTelegram bool   `json:"include_unresolved_telegram,omitempty" jsonschema:"Include Telegram candidates with no name, phone or username. Defaults to false."`
}

type importCandidate struct {
	ID             uuid.UUID       `json:"id"`
	Source         string          `json:"source"`
	AccountID      *mcp.Text       `json:"account_id,omitempty"`
	DisplayName    *mcp.Text       `json:"display_name,omitempty"`
	FirstName      *mcp.Text       `json:"first_name,omitempty"`
	LastName       *mcp.Text       `json:"last_name,omitempty"`
	Organization   *mcp.Text       `json:"organization,omitempty"`
	JobTitle       *mcp.Text       `json:"job_title,omitempty"`
	Emails         []mcp.Text      `json:"emails,omitempty"`
	Phones         []mcp.Text      `json:"phones,omitempty"`
	Addresses      []mcp.Text      `json:"addresses,omitempty"`
	SuggestedMatch *suggestedMatch `json:"suggested_match,omitempty"`
	Metadata       *mcp.Text       `json:"metadata,omitempty"`
}

type suggestedMatch struct {
	ContactID   string   `json:"contact_id"`
	ContactName mcp.Text `json:"contact_name"`
	Confidence  float64  `json:"confidence"`
}

func listImportCandidates(suggestions *service.SuggestionService) func(context.Context, mcp.ReadEnv, listImportCandidatesInput) (mcp.Page[importCandidate], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listImportCandidatesInput) (mcp.Page[importCandidate], error) {
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[importCandidate]{}, &mcp.ToolError{
					Code:    "invalid_cursor",
					Message: "cursor is not a next_cursor from list_import_candidates. Pass one unchanged with the same arguments, or omit cursor for the first page.",
				}
			}
		}

		sorted, err := suggestions.BuildSortedCandidates(ctx, in.Source, maxCandidatesForSorting, in.IncludeUnresolvedTelegram)
		if err != nil {
			return mcp.Page[importCandidate]{}, err
		}

		size := in.Size()
		if offset >= len(sorted) {
			return mcp.Page[importCandidate]{Items: []importCandidate{}}, nil
		}
		end := min(offset+size, len(sorted))
		page := mcp.Page[importCandidate]{Items: make([]importCandidate, 0, end-offset)}
		if end < len(sorted) {
			page.NextCursor = mcp.EncodeOffset(end)
		}
		for i := offset; i < end; i++ {
			page.Items = append(page.Items, toImportCandidate(&sorted[i].External, sorted[i].Match))
		}
		return page, nil
	}
}

func toImportCandidate(c *repository.ExternalContact, match *service.ImportSuggestedMatch) importCandidate {
	item := importCandidate{
		ID:           c.ID,
		Source:       c.Source,
		AccountID:    listText(c.AccountID),
		DisplayName:  listText(c.DisplayName),
		FirstName:    listText(c.FirstName),
		LastName:     listText(c.LastName),
		Organization: listText(c.Organization),
		JobTitle:     listText(c.JobTitle),
		Metadata:     listJSONMap(c.Metadata),
	}
	if len(c.Emails) > 0 {
		item.Emails = make([]mcp.Text, 0, len(c.Emails))
		for _, e := range c.Emails {
			item.Emails = append(item.Emails, mcp.ListText(e.Value))
		}
	}
	if len(c.Phones) > 0 {
		item.Phones = make([]mcp.Text, 0, len(c.Phones))
		for _, p := range c.Phones {
			item.Phones = append(item.Phones, mcp.ListText(p.Value))
		}
	}
	if len(c.Addresses) > 0 {
		item.Addresses = make([]mcp.Text, 0, len(c.Addresses))
		for _, a := range c.Addresses {
			if a.Formatted != "" {
				item.Addresses = append(item.Addresses, mcp.ListText(a.Formatted))
			}
		}
	}
	if match != nil {
		item.SuggestedMatch = &suggestedMatch{
			ContactID:   match.ContactID,
			ContactName: mcp.ListText(match.ContactName),
			Confidence:  match.Confidence,
		}
	}
	return item
}

func listText(s *string) *mcp.Text {
	if s == nil {
		return nil
	}
	t := mcp.ListText(*s)
	return &t
}

func listJSONMap(m map[string]any) *mcp.Text {
	if len(m) == 0 {
		return nil
	}
	raw, err := json.Marshal(m)
	// best-effort: Metadata was decoded from JSONB, so marshal cannot fail on stored values.
	if err != nil {
		return nil
	}
	t := mcp.ListText(string(raw))
	return &t
}
