//go:build integration_testdb

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"personal-crm/backend/internal/api"
	"personal-crm/backend/internal/api/handlers"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// searchNS builds a unique, hyphen-free per-subtest token so search terms
// seeded by this test never collide with sibling rows on the shared package
// DB: no other row holds the token as a word or as a fragment, so a term
// built from it matches exactly the rows this subtest seeded, regardless of
// other tests' data.
func searchNS(t *testing.T) string {
	return "srch" + uuid.NewString()[:8]
}

// newContactSearchAPITest builds a router carrying the production contact
// route surface (RegisterContactRoutes) against the shared package test DB,
// plus the repositories used to seed contacts/methods directly (bypassing
// the HTTP layer for setup; the assertions still go through the full
// handler -> service -> repository -> SQL read path).
func newContactSearchAPITest(t *testing.T) (*gin.Engine, *repository.ContactRepository, *repository.ContactMethodRepository) {
	t.Helper()
	ctx := t.Context()
	database, _ := newAPISharedTestDB(t, ctx)

	contactRepo := repository.NewContactRepository(database.Queries)
	methodRepo := repository.NewContactMethodRepository(database.Queries)
	interactionRepo := repository.NewInteractionRepository(database.Queries)
	contentService := service.NewInteractionContentService(interactionRepo, repository.NewCommsMessageRepository(database.Queries), repository.NewTelegramMessageRepository(database.Queries), repository.NewMessagesMessageRepository(database.Queries), repository.NewMeetingNoteRepository(database.Queries), repository.NewCalendarEventRepository(database.Queries), repository.NewPhoneCallRepository(database.Queries), repository.NewContactRepository(database.Queries))

	// List-only wiring (contact_ids_test.go pattern): nil bus/rematch/followUp
	// plus the light cadence/knowledge deps. This deliberately avoids
	// mustBuildManualHandlerForTest, which starts a live River client on the
	// shared package DB — shared TestOnly clients steal each other's
	// river_job work (see river_isolated_testdb_test.go), and this GET-only
	// suite never exercises a write path that needs the event-bus wiring.
	cadenceUpdater := buildCadenceUpdaterForAPITest(t, database)
	assertSvc, cache := buildKnowledgeDepsForAPITest(t, database, nil)
	contactService := service.NewContactService(database, contactRepo, methodRepo, interactionRepo, repository.NewContactTaskRepository(database.Queries), nil, nil, cadenceUpdater, assertSvc, cache, nil)
	contactHandler := handlers.NewContactHandler(contactService)

	// The interaction handler's manual write path is likewise unwired (nil
	// ManualInteractionHandler); no search subtest touches an interaction
	// write route.
	interactionHandler := handlers.NewInteractionHandler(nil, contentService)

	noteHandler := handlers.NewNoteHandler(service.NewNoteService(repository.NewNoteRepository(database.Queries), contactRepo))

	router := gin.New()
	v1 := router.Group("/api/v1")
	handlers.RegisterContactRoutes(v1, handlers.ContactRouteDeps{
		Contact:     contactHandler,
		Interaction: interactionHandler,
		Note:        noteHandler,
	})

	return router, contactRepo, methodRepo
}

// createSearchContact seeds a contact via the real repository and registers
// a HardDeleteContact cleanup (no raw SQL; FK cascade drops its
// contact_method rows).
func createSearchContact(t *testing.T, ctx context.Context, contactRepo *repository.ContactRepository, fullName string) uuid.UUID {
	t.Helper()
	contact, err := contactRepo.CreateContact(ctx, repository.CreateContactRequest{FullName: fullName})
	require.NoError(t, err)
	t.Cleanup(func() { _ = contactRepo.HardDeleteContact(context.WithoutCancel(t.Context()), contact.ID) })
	return contact.ID
}

// createSearchMethod seeds a contact method via the real repository.
func createSearchMethod(t *testing.T, ctx context.Context, methodRepo *repository.ContactMethodRepository, contactID uuid.UUID, methodType repository.ContactMethodType, value string, isPrimary bool) {
	t.Helper()
	_, err := methodRepo.CreateContactMethod(ctx, repository.CreateContactMethodRequest{
		ContactID: contactID,
		Type:      string(methodType),
		Value:     value,
		IsPrimary: isPrimary,
	})
	require.NoError(t, err)
}

// doSearchGet drives a GET against the production router and returns the raw
// recorder so callers can assert on status/body/JSON as needed.
func doSearchGet(t *testing.T, router *gin.Engine, url string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	router.ServeHTTP(w, req)
	return w
}

// searchResultIDs unwraps api.APIResponse and returns the contact ids from
// the list response body, in response order.
func searchResultIDs(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code)

	var resp api.APIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	dataIface, ok := resp.Data.([]interface{})
	require.True(t, ok, "expected list response data to be an array")

	ids := make([]string, 0, len(dataIface))
	for _, item := range dataIface {
		row, ok := item.(map[string]interface{})
		require.True(t, ok)
		id, ok := row["id"].(string)
		require.True(t, ok, "expected contact row to carry a string id")
		ids = append(ids, id)
	}
	return ids
}

func searchContainsID(ids []string, target string) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func searchPositionOf(ids []string, target string) int {
	for i, id := range ids {
		if id == target {
			return i
		}
	}
	return -1
}

// TestContactSearchAPI_MatchesNameAndMethod proves CON-023's full-text arm:
// the term's words match, in any order, against the full name and all contact
// method values (not just the primary method). Each term lists its words in an
// order no name or method value holds, so no contact matches it as a
// substring, and only the full-text arm can find the contact.
func TestContactSearchAPI_MatchesNameAndMethod(t *testing.T) {
	t.Parallel()
	router, contactRepo, methodRepo := newContactSearchAPITest(t)

	t.Run("NameMatch", func(t *testing.T) {
		// spec: CON-023.full-text-match
		ctx := t.Context()
		first, second := searchNS(t), searchNS(t)
		id := createSearchContact(t, ctx, contactRepo, "NameHit "+first+" "+second)
		// Without the full-text match, nothing matches the term, so the typo
		// fallback would return this contact too.
		near := createSearchContact(t, ctx, contactRepo, "NameHit "+typoOf(first, 5)+" "+second)

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(second+" "+first, "")))

		assert.True(t, searchContainsID(ids, id.String()), "a name holding the term's words in another order should match")
		assert.False(t, searchContainsID(ids, near.String()), "a full-text match must keep the typo fallback off")
	})

	t.Run("MethodValueMatch", func(t *testing.T) {
		// spec: CON-023.full-text-match
		ctx := t.Context()
		nameTok, methodTok := searchNS(t), searchNS(t)
		// The token-bearing method is a non-primary telegram handle (a primary
		// phone with a non-matching value is seeded first), and the term also
		// needs the name's token: a match here needs the name and the
		// non-primary method value in one full-text document. This guards a
		// regression that only searched the primary method. The typo fallback
		// compares names only, so it cannot match the method's token.
		id := createSearchContact(t, ctx, contactRepo, "MethodHit "+nameTok)
		createSearchMethod(t, ctx, methodRepo, id, repository.ContactMethodPhone, "+15550001234", true)
		createSearchMethod(t, ctx, methodRepo, id, repository.ContactMethodTelegram, methodTok, false)

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(methodTok+" "+nameTok, "")))

		assert.True(t, searchContainsID(ids, id.String()), "a match via a non-primary contact method value should surface the contact")
	})
}

// TestContactSearchAPI_RelevanceAndSortOverride proves CON-023's ordering
// arms: without an explicit sort, results order by relevance; an explicit
// sort overrides relevance ordering. Both contacts are constructed so
// relevance order is the REVERSE of the alphabetical fallback, making the
// proof non-vacuous -- a test that only ever observed full_name ASC could
// not tell "ranked by relevance" from "fell through to the tie-breaker."
func TestContactSearchAPI_RelevanceAndSortOverride(t *testing.T) {
	t.Parallel()
	router, contactRepo, _ := newContactSearchAPITest(t)

	t.Run("DefaultOrder_IsRelevance", func(t *testing.T) {
		// spec: CON-023.relevance-default-order
		ctx := t.Context()
		tok := searchNS(t)
		// HI: tok appears twice -> higher ts_rank (term frequency); name
		// sorts last alphabetically ("Zzz").
		hiID := createSearchContact(t, ctx, contactRepo, "Zzz "+tok+" "+tok)
		// LO: tok appears once -> lower ts_rank; name sorts first
		// alphabetically ("Aaa").
		loID := createSearchContact(t, ctx, contactRepo, "Aaa "+tok)

		w := doSearchGet(t, router, "/api/v1/contacts?search="+tok)
		ids := searchResultIDs(t, w)

		hiPos := searchPositionOf(ids, hiID.String())
		loPos := searchPositionOf(ids, loID.String())
		require.NotEqual(t, -1, hiPos, "HI contact should be in the search results")
		require.NotEqual(t, -1, loPos, "LO contact should be in the search results")

		assert.Less(t, hiPos, loPos, "without an explicit sort, results should order by relevance: HI (2x term frequency) before LO (1x) -- the reverse of the alphabetical fallback")
	})

	t.Run("ExplicitSort_OverridesRelevance", func(t *testing.T) {
		// spec: CON-023.explicit-sort-overrides
		ctx := t.Context()
		// A fresh token: this subtest's own matched set, independent of
		// DefaultOrder_IsRelevance's.
		tok := searchNS(t)
		hiID := createSearchContact(t, ctx, contactRepo, "Zzz "+tok+" "+tok)
		loID := createSearchContact(t, ctx, contactRepo, "Aaa "+tok)

		w := doSearchGet(t, router, "/api/v1/contacts?search="+tok+"&sort=name&order=asc")
		ids := searchResultIDs(t, w)

		hiPos := searchPositionOf(ids, hiID.String())
		loPos := searchPositionOf(ids, loID.String())
		require.NotEqual(t, -1, hiPos, "HI contact should be in the search results")
		require.NotEqual(t, -1, loPos, "LO contact should be in the search results")

		assert.Less(t, loPos, hiPos, "an explicit sort=name&order=asc should override relevance: alphabetical LO before HI -- the flip of the default (relevance) order")
	})
}

// TestContactSearchAPI_EmptyResult is a generic robustness check, not a
// CON-023 then-item (it is the trivial complement of "the term is
// matched"), so it deliberately carries no behavior citation.
func TestContactSearchAPI_EmptyResult(t *testing.T) {
	t.Parallel()
	router, contactRepo, _ := newContactSearchAPITest(t)

	t.Run("NoMatch_ReturnsEmptyArray", func(t *testing.T) {
		ctx := t.Context()
		ns := searchNS(t)
		seededID := createSearchContact(t, ctx, contactRepo, "SeededButUnrelated "+ns)

		unmatchedTok := searchNS(t) + "nomatch"
		w := doSearchGet(t, router, "/api/v1/contacts?search="+unmatchedTok)
		require.Equal(t, http.StatusOK, w.Code)

		body := w.Body.String()
		assert.Contains(t, body, `"data":[`, "data must serialize as a JSON array literal, got: %s", body)
		assert.NotContains(t, body, `"data":null`)

		// The unmatched token is a unique lexeme no row anywhere contains, so
		// the FTS-filtered result set must be fully empty -- this emptiness
		// assertion is sibling-data-proof on the shared DB.
		ids := searchResultIDs(t, w)
		assert.Empty(t, ids, "an unmatched search term must return no contacts")
		assert.False(t, searchContainsID(ids, seededID.String()), "an unmatched search term must not return the unrelated seeded contact")
	})
}

// searchURL is the list route searched for term, with the term escaped so
// spaces, % and \ reach the handler unchanged.
func searchURL(term string, extra string) string {
	return "/api/v1/contacts?search=" + url.QueryEscape(term) + extra
}

// typoOf returns tok with each byte at positions replaced by 'z'. A searchNS
// token is "srch" plus eight hex digits, so a position from 4 to 11 always
// changes, and the result is at edit distance len(positions) from tok.
func typoOf(tok string, positions ...int) string {
	b := []byte(tok)
	for _, p := range positions {
		b[p] = 'z'
	}
	return string(b)
}

// TestContactSearchAPI_SubstringMatch proves CON-023's substring arm: a term
// that full-text search misses still finds a contact that holds it as a
// fragment of its name or of a method value. Each term is built so neither the
// full-text arm nor the typo fallback can match it.
func TestContactSearchAPI_SubstringMatch(t *testing.T) {
	t.Parallel()
	router, contactRepo, methodRepo := newContactSearchAPITest(t)

	t.Run("HyphenatedFragment", func(t *testing.T) {
		// spec: CON-023.substring-match
		ctx := t.Context()
		tok := searchNS(t)
		// Full-text stores "hyph-<tok>-back" as one compound lexeme, which the
		// term's compound never equals. The term's last word "ba" has two
		// letters, so the typo fallback needs a name word equal to it, and the
		// name has none. The term's case differs from the name's.
		id := createSearchContact(t, ctx, contactRepo, "Hyph-"+tok+"-Back Person")

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL("hyph-"+tok+"-ba", "")))

		assert.True(t, searchContainsID(ids, id.String()), "a hyphenated fragment of the name, in another case, should find the contact")
	})

	t.Run("PartialWord", func(t *testing.T) {
		// spec: CON-023.substring-match
		ctx := t.Context()
		tok := searchNS(t)
		id := createSearchContact(t, ctx, contactRepo, "Jo"+tok+"anna Person")

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(tok, "")))

		assert.True(t, searchContainsID(ids, id.String()), "a term inside a name word should find the contact")
	})

	t.Run("MethodValueFragment", func(t *testing.T) {
		// spec: CON-023.substring-match
		ctx := t.Context()
		tok := searchNS(t)
		// The name holds a different token, so only the method value can match.
		id := createSearchContact(t, ctx, contactRepo, "MethodFrag "+searchNS(t))
		createSearchMethod(t, ctx, methodRepo, id, repository.ContactMethodEmail, tok+".person@example.com", true)

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(tok+".pers", "")))

		assert.True(t, searchContainsID(ids, id.String()), "a fragment of a method value should find the contact")
	})

	t.Run("SpecialCharactersMatchThemselves", func(t *testing.T) {
		// spec: CON-023.substring-match
		// Each term is a fragment of the "literal" name only. As a LIKE
		// wildcard or escape, its special character would match the "other"
		// name instead. Neither name holds a whole word of the term, so only
		// the substring arm can match.
		cases := []struct {
			name, literal, other, term string
		}{
			{"percent", "x100%yz", "x1000yz", "x100%y"},
			{"underscore", "x_yz", "xqyz", "x_y"},
			{"backslash", `x\yz`, "xyz", `x\y`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				tok := searchNS(t)
				literal := createSearchContact(t, ctx, contactRepo, "Lit"+tok+tc.literal)
				other := createSearchContact(t, ctx, contactRepo, "Lit"+tok+tc.other)

				ids := searchResultIDs(t, doSearchGet(t, router, searchURL(tok+tc.term, "")))

				assert.True(t, searchContainsID(ids, literal.String()), "the name holding the term literally should match")
				assert.False(t, searchContainsID(ids, other.String()), "%s in the term must match only itself", tc.name)
			})
		}
	})

	t.Run("SurroundingSpaceDropped", func(t *testing.T) {
		// spec: CON-023.blank-term-no-search
		ctx := t.Context()
		tok := searchNS(t)
		id := createSearchContact(t, ctx, contactRepo, "Jo"+tok+"anna Person")

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL("  "+tok+"  ", "")))

		assert.True(t, searchContainsID(ids, id.String()), "spaces around the term must not stop a fragment from matching")
	})

	t.Run("BlankTermIsNoSearch", func(t *testing.T) {
		// spec: CON-023.blank-term-no-search
		ctx := t.Context()
		// A name with no space: a blank term taken whole as a fragment would
		// miss it, while no search lists every contact.
		id := createSearchContact(t, ctx, contactRepo, "Blank"+searchNS(t))

		w := doSearchGet(t, router, searchURL("   ", "&ids_only=true"))
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Data struct {
				IDs []string `json:"ids"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

		assert.Contains(t, resp.Data.IDs, id.String(), "a blank term should list every contact, as no search does")
	})

	t.Run("DefaultOrder_FullTextThenSimilarity", func(t *testing.T) {
		// spec: CON-023.relevance-default-order
		ctx := t.Context()
		tok, word, last := searchNS(t), searchNS(t), searchNS(t)
		term := tok + " " + word + " " + last
		// Name order is the reverse of the expected relevance order: the
		// full-text match sorts last by name, and the substring-only match
		// with the lower trigram similarity sorts first. The farther name
		// holds two of the term's words whole and the closer name one, so
		// ts_rank scores the farther name above zero and the closer one at
		// zero, although neither matches full-text: a rank applied to
		// substring-only rows would put the farther name first.
		fullText := createSearchContact(t, ctx, contactRepo, "Zzz "+last+" "+word+" "+tok)
		closer := createSearchContact(t, ctx, contactRepo, "Bbb x"+term+"y")
		farther := createSearchContact(t, ctx, contactRepo, "Aaa "+term+"y with a much longer tail")

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(term, "")))

		fullTextPos := searchPositionOf(ids, fullText.String())
		closerPos := searchPositionOf(ids, closer.String())
		fartherPos := searchPositionOf(ids, farther.String())
		require.NotEqual(t, -1, fullTextPos)
		require.NotEqual(t, -1, closerPos)
		require.NotEqual(t, -1, fartherPos)
		assert.Less(t, fullTextPos, closerPos, "a full-text match comes before every substring-only match")
		assert.Less(t, closerPos, fartherPos, "substring-only matches order by trigram similarity to the full name")
	})
}

// TestContactSearchAPI_TypoFallback proves CON-068: when no contact matches a
// term by full-text or substring, contacts whose name words are each within
// the edit-distance limit of the term's words match. Every term below holds a
// typo of a searchNS token, or a typo of a name word beside the token, so no
// contact matches it by full-text or substring and the fallback applies.
func TestContactSearchAPI_TypoFallback(t *testing.T) {
	t.Parallel()
	router, contactRepo, _ := newContactSearchAPITest(t)

	t.Run("Limits", func(t *testing.T) {
		// spec: CON-068.every-term-word-near-a-name-word
		cases := []struct {
			name  string
			given string
			term  func(tok string) string
			match bool
		}{
			{"long word one typo", "Person", func(tok string) string { return typoOf(tok, 5) }, true},
			{"long word two typos", "Person", func(tok string) string { return typoOf(tok, 5, 7) }, true},
			{"long word three typos", "Person", func(tok string) string { return typoOf(tok, 5, 7, 9) }, false},
			{"short word one typo", "Bob", func(tok string) string { return "Bxb " + typoOf(tok, 5) }, true},
			{"short word two typos", "Bob", func(tok string) string { return "Bxx " + typoOf(tok, 5) }, false},
			{"two-letter word exact", "Al", func(tok string) string { return "al " + typoOf(tok, 5) }, true},
			{"two-letter word one typo", "Al", func(tok string) string { return "Ax " + typoOf(tok, 5) }, false},
			{"every term word must match", "Person", func(tok string) string { return typoOf(tok, 5) + " qqzzqqzz" }, false},
			{"case-insensitive", "Person", func(tok string) string { return strings.ToUpper(typoOf(tok, 5)) }, true},
			// An adjacent swap is one edit, so it fits a short word's limit.
			{"Jhon finds John", "John", func(tok string) string { return "Jhon " + tok }, true},
			{"Srah finds Sarah", "Sarah", func(tok string) string { return "Srah " + tok }, true},
			{"Jonhson finds Johnson", "Johnson", func(tok string) string { return "Jonhson " + tok }, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				tok := searchNS(t)
				id := createSearchContact(t, ctx, contactRepo, tc.given+" "+tok)

				ids := searchResultIDs(t, doSearchGet(t, router, searchURL(tc.term(tok), "")))

				assert.Equal(t, tc.match, searchContainsID(ids, id.String()), "term %q against name %q", tc.term(tok), tc.given+" "+tok)
			})
		}
	})

	t.Run("NotWhenFullTextMatches", func(t *testing.T) {
		// spec: CON-068.typo-only-without-other-match
		ctx := t.Context()
		first, second := searchNS(t), searchNS(t)
		// The term lists the exact name's words in another order, so the exact
		// name matches by full-text only.
		exact := createSearchContact(t, ctx, contactRepo, "Exact "+first+" "+second)
		near := createSearchContact(t, ctx, contactRepo, "Near "+typoOf(first, 5)+" "+second)

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(second+" "+first, "")))

		assert.True(t, searchContainsID(ids, exact.String()))
		assert.False(t, searchContainsID(ids, near.String()), "a typo match must not appear while a full-text match exists")
	})

	t.Run("NotWhenSubstringMatches", func(t *testing.T) {
		// spec: CON-068.typo-only-without-other-match
		ctx := t.Context()
		tok := searchNS(t)
		fragment := createSearchContact(t, ctx, contactRepo, "Fragment "+tok+"suffix")
		near := createSearchContact(t, ctx, contactRepo, "Near "+typoOf(tok, 5))

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(tok, "")))

		assert.True(t, searchContainsID(ids, fragment.String()))
		assert.False(t, searchContainsID(ids, near.String()), "a typo match must not appear while a substring match exists")
	})

	t.Run("NotDecidedByFilters", func(t *testing.T) {
		// spec: CON-068.typo-only-without-other-match
		ctx := t.Context()
		tok := searchNS(t)
		// The exact match has no cadence, so has_cadence filters it out; the
		// typo match has a cadence and passes the filter. The filter must not
		// turn on the fallback.
		exact, err := contactRepo.CreateContact(ctx, repository.CreateContactRequest{FullName: "Exact " + tok})
		require.NoError(t, err)
		t.Cleanup(func() { _ = contactRepo.HardDeleteContact(context.WithoutCancel(t.Context()), exact.ID) })
		weekly := "weekly"
		near, err := contactRepo.CreateContact(ctx, repository.CreateContactRequest{FullName: "Near " + typoOf(tok, 5), Cadence: &weekly})
		require.NoError(t, err)
		t.Cleanup(func() { _ = contactRepo.HardDeleteContact(context.WithoutCancel(t.Context()), near.ID) })

		filtered := searchURL(tok, "&cadence_filter=has_cadence")
		ids := searchResultIDs(t, doSearchGet(t, router, filtered))
		assert.False(t, searchContainsID(ids, exact.ID.String()), "the filter must hide the contact without a cadence")
		assert.False(t, searchContainsID(ids, near.ID.String()), "a filter that hides every full-text match must not bring in typo matches")

		// Control: with the exact match gone, nothing matches the term but
		// by typo, so the same filtered search returns the near contact.
		require.NoError(t, contactRepo.HardDeleteContact(ctx, exact.ID))
		ids = searchResultIDs(t, doSearchGet(t, router, filtered))
		assert.True(t, searchContainsID(ids, near.ID.String()), "the near contact passes the filter once it is the only match")
	})

	t.Run("DefaultOrder_DistanceThenName", func(t *testing.T) {
		// spec: CON-068.typo-default-order
		ctx := t.Context()
		tok, word, last := searchNS(t), searchNS(t), searchNS(t)
		rest := word + " " + last
		// Every name holds the term's last two words whole, and the two-typo
		// name holds them twice, so ts_rank scores that name highest although
		// no name matches full-text: a rank applied to typo rows would put it
		// first.
		twoTypos := createSearchContact(t, ctx, contactRepo, "Aaa "+typoOf(tok, 5, 7)+" "+rest+" "+rest)
		oneTypoLater := createSearchContact(t, ctx, contactRepo, "Zzz "+typoOf(tok, 5)+" "+rest)
		oneTypoEarlier := createSearchContact(t, ctx, contactRepo, "Bbb "+typoOf(tok, 9)+" "+rest)
		term := tok + " " + rest

		ids := searchResultIDs(t, doSearchGet(t, router, searchURL(term, "")))

		earlierPos := searchPositionOf(ids, oneTypoEarlier.String())
		laterPos := searchPositionOf(ids, oneTypoLater.String())
		twoPos := searchPositionOf(ids, twoTypos.String())
		require.NotEqual(t, -1, earlierPos)
		require.NotEqual(t, -1, laterPos)
		require.NotEqual(t, -1, twoPos)
		assert.Less(t, earlierPos, laterPos, "equal distances order by name")
		assert.Less(t, laterPos, twoPos, "a smaller total edit distance comes first, ahead of name order")

		sorted := searchResultIDs(t, doSearchGet(t, router, searchURL(term, "&sort=name&order=asc")))
		sortedTwo := searchPositionOf(sorted, twoTypos.String())
		sortedEarlier := searchPositionOf(sorted, oneTypoEarlier.String())
		sortedLater := searchPositionOf(sorted, oneTypoLater.String())
		require.NotEqual(t, -1, sortedTwo)
		require.NotEqual(t, -1, sortedEarlier)
		require.NotEqual(t, -1, sortedLater)
		assert.Less(t, sortedTwo, sortedEarlier, "an explicit sort overrides the distance order")
		assert.Less(t, sortedEarlier, sortedLater)
	})
}
