//go:build integration_testdb

package mcpimports

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpimports"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type listedCandidate struct {
	ID             uuid.UUID       `json:"id"`
	Source         string          `json:"source"`
	AccountID      *mcp.Text       `json:"account_id"`
	DisplayName    *mcp.Text       `json:"display_name"`
	FirstName      *mcp.Text       `json:"first_name"`
	LastName       *mcp.Text       `json:"last_name"`
	Organization   *mcp.Text       `json:"organization"`
	JobTitle       *mcp.Text       `json:"job_title"`
	Emails         []mcp.Text      `json:"emails"`
	Phones         []mcp.Text      `json:"phones"`
	Addresses      []mcp.Text      `json:"addresses"`
	SuggestedMatch *suggestedMatch `json:"suggested_match"`
	Metadata       *mcp.Text       `json:"metadata"`
}

type suggestedMatch struct {
	ContactID   string   `json:"contact_id"`
	ContactName mcp.Text `json:"contact_name"`
	Confidence  float64  `json:"confidence"`
}

func newServer(t *testing.T) (*synthetic.Harness, *mcptest.Server, *repository.ExternalContactRepository) {
	t.Helper()
	h := synthetic.NewHarnessForNamespace(t, t.Context(), "i"+uuid.NewString()[:8], factory.DefaultSeed)
	tools := mcpimports.ImportTools(mcptest.SuggestionService(h))
	srv := mcptest.New(t, h, tools)
	extRepo := repository.NewExternalContactRepository(h.Database().Queries)
	return h, srv, extRepo
}

func ptr(s string) *string { return &s }

func listCandidates(t *testing.T, c *mcptest.Client, args string) mcp.Page[listedCandidate] {
	t.Helper()
	var page mcp.Page[listedCandidate]
	c.OK(t, "list_import_candidates", args, &page)
	return page
}

// TestListImportCandidatesSortingAndFields observes confidence-descending,
// display-name-ascending, id-ascending sorting, unnamed WhatsApp candidates,
// suggested matches, and identifying fields.
func TestListImportCandidatesSortingAndFields(t *testing.T) {
	t.Parallel()
	h, srv, extRepo := newServer(t)

	// Seed two CRM contacts so candidates get distinct suggested-match confidences.
	// existingHigh has a matching email method in addition to an exact name match,
	// so its candidate gets strictly higher confidence than existingLow's name-only
	// match — even though "Zelda Lovelace" sorts after "Ada Hopper" alphabetically.
	existingHigh, _, err := h.ContactService().CreateContact(t.Context(), repository.CreateContactRequest{
		FullName: "Zelda Lovelace",
	}, []service.ContactMethodInput{{Type: "email", Value: "zelda@example.test", IsPrimary: true}})
	require.NoError(t, err)
	existingLow, _, err := h.ContactService().CreateContact(t.Context(), repository.CreateContactRequest{
		FullName: "Ada Hopper",
	}, nil)
	require.NoError(t, err)

	// Lower-confidence match (name only, no overlapping method) — must sort
	// after matchedHigh despite sorting earlier alphabetically.
	matchedLow, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:      "gcontacts",
		SourceID:    "gc-ada-hopper",
		DisplayName: ptr("Ada Hopper"),
	})
	require.NoError(t, err)

	// Higher-confidence match (exact name + matching email -> sorts first).
	matchedHigh, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:       "gcontacts",
		SourceID:     "gc-zelda",
		AccountID:    ptr("acct-1"),
		DisplayName:  ptr("Zelda Lovelace"),
		FirstName:    ptr("Zelda"),
		LastName:     ptr("Lovelace"),
		Organization: ptr("Analytical Engines"),
		JobTitle:     ptr("Mathematician"),
		Emails:       []repository.EmailEntry{{Value: "zelda@example.test"}},
		Phones:       []repository.PhoneEntry{{Value: "+15550001111"}},
		Addresses:    []repository.AddressEntry{{Formatted: "10 Engine Way, London"}},
		Metadata:     map[string]any{"note": "imported from address book"},
	})
	require.NoError(t, err)

	// Named unmatched candidate (no CRM match -> sorts alphabetically after matches).
	namedA, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:      "icloud",
		SourceID:    "ic-alpha",
		DisplayName: ptr("Alpha Person"),
		Emails:      []repository.EmailEntry{{Value: "alpha@example.test"}},
	})
	require.NoError(t, err)

	namedZ, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:      "icloud",
		SourceID:    "ic-zulu",
		DisplayName: ptr("Zulu Person"),
	})
	require.NoError(t, err)

	// Two unnamed WhatsApp phone candidates (empty names sort last, broken by ID ascending).
	wa1, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:   "whatsapp",
		SourceID: "wa-1",
		Phones:   []repository.PhoneEntry{{Value: "+15550002222"}},
	})
	require.NoError(t, err)

	wa2, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:   "whatsapp",
		SourceID: "wa-2",
		Phones:   []repository.PhoneEntry{{Value: "+15550003333"}},
	})
	require.NoError(t, err)

	// Ignored candidate must never appear.
	ignored, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:      "gcontacts",
		SourceID:    "gc-ignored",
		DisplayName: ptr("Ignored Person"),
	})
	require.NoError(t, err)
	require.NoError(t, extRepo.Ignore(t.Context(), ignored.ID))

	unnamedIDs := []uuid.UUID{wa1.ID, wa2.ID}
	slices.SortFunc(unnamedIDs, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })

	reader := srv.Agent(t, "crm:read").Client(t)

	t.Run("confidence-sorted with identifying fields and unnamed WhatsApp candidates", func(t *testing.T) {
		// spec: MCP-063.confidence-sorted
		page := listCandidates(t, reader, `{"intent":"identify import candidates","limit":25}`)
		require.Len(t, page.Items, 6)

		gotIDs := make([]uuid.UUID, 0, len(page.Items))
		for _, item := range page.Items {
			gotIDs = append(gotIDs, item.ID)
		}
		assert.Equal(t, []uuid.UUID{matchedHigh.ID, matchedLow.ID, namedA.ID, namedZ.ID, unnamedIDs[0], unnamedIDs[1]}, gotIDs)

		first := page.Items[0]
		assert.Equal(t, "gcontacts", first.Source)
		assert.Equal(t, &mcp.Text{Text: "acct-1"}, first.AccountID)
		assert.Equal(t, &mcp.Text{Text: "Zelda Lovelace"}, first.DisplayName)
		assert.Equal(t, &mcp.Text{Text: "Zelda"}, first.FirstName)
		assert.Equal(t, &mcp.Text{Text: "Lovelace"}, first.LastName)
		assert.Equal(t, &mcp.Text{Text: "Analytical Engines"}, first.Organization)
		assert.Equal(t, &mcp.Text{Text: "Mathematician"}, first.JobTitle)
		assert.Equal(t, []mcp.Text{{Text: "zelda@example.test"}}, first.Emails)
		assert.Equal(t, []mcp.Text{{Text: "+15550001111"}}, first.Phones)
		assert.Equal(t, []mcp.Text{{Text: "10 Engine Way, London"}}, first.Addresses)
		require.NotNil(t, first.Metadata)
		assert.JSONEq(t, `{"note":"imported from address book"}`, first.Metadata.Text)
		require.NotNil(t, first.SuggestedMatch)
		assert.Equal(t, existingHigh.ID.String(), first.SuggestedMatch.ContactID)
		assert.Equal(t, mcp.Text{Text: "Zelda Lovelace"}, first.SuggestedMatch.ContactName)
		assert.Greater(t, first.SuggestedMatch.Confidence, 0.0)

		second := page.Items[1]
		require.NotNil(t, second.SuggestedMatch)
		assert.Equal(t, existingLow.ID.String(), second.SuggestedMatch.ContactID)
		assert.Equal(t, mcp.Text{Text: "Ada Hopper"}, second.SuggestedMatch.ContactName)
		assert.Greater(t, first.SuggestedMatch.Confidence, second.SuggestedMatch.Confidence, "higher-confidence match sorts before lower-confidence match")

		// Unnamed WhatsApp candidates carry their phone numbers and nil display_name.
		for _, item := range page.Items[4:] {
			assert.Equal(t, "whatsapp", item.Source)
			assert.Nil(t, item.DisplayName)
			require.Len(t, item.Phones, 1)
			assert.True(t, strings.HasPrefix(item.Phones[0].Text, "+1555000"))
		}
	})
}

// TestListImportCandidatesFilters observes source filtering (including the
// gmail source group) and the include_unresolved_telegram flag.
func TestListImportCandidatesFilters(t *testing.T) {
	t.Parallel()
	_, srv, extRepo := newServer(t)

	wa, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:   "whatsapp",
		SourceID: "wa-filter-1",
		Phones:   []repository.PhoneEntry{{Value: "+15550004444"}},
	})
	require.NoError(t, err)

	gc, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:      "gmail_correspondence",
		SourceID:    "gm-corr-1",
		DisplayName: ptr("Corr Sender"),
		Emails:      []repository.EmailEntry{{Value: "corr@example.test"}},
	})
	require.NoError(t, err)

	gp, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:      "gmail_participant",
		SourceID:    "gm-part-1",
		DisplayName: ptr("Part Sender"),
		Emails:      []repository.EmailEntry{{Value: "part@example.test"}},
	})
	require.NoError(t, err)

	tgNamed, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:   "telegram",
		SourceID: "tg-named-1",
		Metadata: map[string]any{"username": "@namedpeer"},
	})
	require.NoError(t, err)

	tgUnresolved, err := extRepo.Upsert(t.Context(), repository.UpsertExternalContactRequest{
		Source:   "telegram",
		SourceID: "tg-unresolved-1",
	})
	require.NoError(t, err)

	reader := srv.Agent(t, "crm:read").Client(t)

	t.Run("source filter for single source and gmail group", func(t *testing.T) {
		// spec: MCP-063.source-filter
		waPage := listCandidates(t, reader, `{"intent":"check whatsapp queue","source":"whatsapp"}`)
		require.Len(t, waPage.Items, 1)
		assert.Equal(t, wa.ID, waPage.Items[0].ID)

		gmailPage := listCandidates(t, reader, `{"intent":"check gmail queue","source":"gmail"}`)
		require.Len(t, gmailPage.Items, 2)
		assert.Equal(t, []uuid.UUID{gc.ID, gp.ID}, []uuid.UUID{gmailPage.Items[0].ID, gmailPage.Items[1].ID})
	})

	t.Run("unresolved telegram excluded by default and included on opt-in", func(t *testing.T) {
		// spec: MCP-063.unresolved-telegram-opt-in
		defaultPage := listCandidates(t, reader, `{"intent":"check telegram queue","source":"telegram"}`)
		require.Len(t, defaultPage.Items, 1)
		assert.Equal(t, tgNamed.ID, defaultPage.Items[0].ID)

		optInPage := listCandidates(t, reader, `{"intent":"check all telegram queue","source":"telegram","include_unresolved_telegram":true}`)
		require.Len(t, optInPage.Items, 2)
		assert.Equal(t, []uuid.UUID{tgNamed.ID, tgUnresolved.ID}, []uuid.UUID{optInPage.Items[0].ID, optInPage.Items[1].ID})
	})
}

// TestListImportCandidatesPaginationAndTruncation observes MCP-008 pagination
// rules: default 10, max 25, opaque cursor with deterministic ID tie-breaking,
// no total or hidden counts in the response JSON, invalid cursor refusal, and
// 2,000-character truncation.
func TestListImportCandidatesPaginationAndTruncation(t *testing.T) {
	t.Parallel()
	_, srv, extRepo := newServer(t)

	long := strings.Repeat("é", 2500)
	var ids []uuid.UUID
	for i := range 30 {
		req := repository.UpsertExternalContactRequest{
			Source:   "whatsapp",
			SourceID: fmt.Sprintf("wa-page-%02d", i),
			Phones:   []repository.PhoneEntry{{Value: fmt.Sprintf("+1555100%04d", i)}},
		}
		if i == 0 {
			req.Organization = ptr(long)
		}
		row, err := extRepo.Upsert(t.Context(), req)
		require.NoError(t, err)
		ids = append(ids, row.ID)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })

	reader := srv.Agent(t, "crm:read").Client(t)

	t.Run("default 10, max 25, no totals, and complete cursor walk", func(t *testing.T) {
		// spec: MCP-063.paginated-no-totals, MCP-008
		rawText, isErr := reader.Call(t, "list_import_candidates", `{"intent":"default page"}`)
		require.False(t, isErr, rawText)
		var rawObj map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(rawText), &rawObj))
		assert.NotContains(t, rawObj, "total")
		assert.NotContains(t, rawObj, "hidden_unresolved_telegram_count")

		var defaultPage mcp.Page[listedCandidate]
		require.NoError(t, json.Unmarshal([]byte(rawText), &defaultPage))
		assert.Len(t, defaultPage.Items, 10)
		assert.NotEmpty(t, defaultPage.NextCursor)

		capped := listCandidates(t, reader, `{"intent":"over max limit","limit":30}`)
		assert.Len(t, capped.Items, 25)
		assert.NotEmpty(t, capped.NextCursor)

		var walked []uuid.UUID
		var sawTruncated bool
		cursor := ""
		for range 10 {
			args := `{"intent":"walk queue","limit":7`
			if cursor != "" {
				args += `,"cursor":"` + cursor + `"`
			}
			page := listCandidates(t, reader, args+`}`)
			for _, item := range page.Items {
				walked = append(walked, item.ID)
				if item.Organization != nil {
					sawTruncated = true
					assert.True(t, item.Organization.Truncated)
					assert.Equal(t, 2000, utf8.RuneCountInString(item.Organization.Text))
				}
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		assert.Equal(t, ids, walked)
		assert.True(t, sawTruncated)

		errMsg := reader.Refused(t, "list_import_candidates", `{"intent":"bad cursor","cursor":"not-a-cursor"}`)
		assert.Contains(t, errMsg, "list_import_candidates")
	})
}

// TestListImportCandidatesAccessAndAnnotations observes readOnlyHint and
// crm:read access enforcement.
func TestListImportCandidatesAccessAndAnnotations(t *testing.T) {
	t.Parallel()
	_, srv, _ := newServer(t)

	t.Run("crm:read lists readOnlyHint tool and non-crm:read callers are denied", func(t *testing.T) {
		// spec: MCP-063.read-only-no-triage
		reader := srv.Agent(t, "crm:read")
		listed, err := reader.Session(t).ListTools(t.Context(), nil)
		require.NoError(t, err)
		require.Len(t, listed.Tools, 1)
		assert.Equal(t, "list_import_candidates", listed.Tools[0].Name)
		require.NotNil(t, listed.Tools[0].Annotations)
		assert.True(t, listed.Tools[0].Annotations.ReadOnlyHint)

		for _, tc := range []struct {
			name   string
			grants []string
		}{
			{"empty grants", nil},
			{"calls:read alone", []string{string(mcp.PermissionCallsRead)}},
			{"research:submit alone", []string{string(mcp.PermissionResearchSubmit)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				session := srv.Agent(t, tc.grants...).Session(t)
				tools, err := session.ListTools(t.Context(), nil)
				require.NoError(t, err)
				assert.Empty(t, tools.Tools)

				_, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{
					Name: "no_such_tool", Arguments: json.RawMessage(`{"intent":"probe"}`),
				})
				var unknown *jsonrpc.Error
				require.ErrorAs(t, err, &unknown)

				_, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{
					Name: "list_import_candidates", Arguments: json.RawMessage(`{"intent":"probe"}`),
				})
				var forbidden *jsonrpc.Error
				require.ErrorAs(t, err, &forbidden)
				assert.Equal(t, unknown.Code, forbidden.Code)
				assert.Equal(t, strings.ReplaceAll(unknown.Message, "no_such_tool", "list_import_candidates"), forbidden.Message)
			})
		}
	})
}
