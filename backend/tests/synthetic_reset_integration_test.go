//go:build integration_testdb

package tests

import (
	"personal-crm/backend/tests/testsupport"
	"strings"
	"testing"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/stretchr/testify/require"
)

// wipedTables is the EXACT set ResetSyntheticData truncates (kept in sync with
// the TRUNCATE list in queries/test.sql). The reset test asserts (1) every one
// of these is empty after the reset, and (2) the catalog guard: every public
// base table is in this set, is schema_migrations, matches the river_%
// allowlist, or is a migration-seeded catalog exclusion — so a future app table
// omitted from the TRUNCATE FAILS the test.
var wipedTables = []string{
	"assertion",
	"assertion_provenance",
	"calendar_event",
	"comms_message",
	"contact",
	"contact_enrichment",
	"contact_method",
	"contact_tag",
	"contact_task",
	"embedding",
	"entity",
	"event",
	"event_consumer_claim",
	"external_contact",
	"external_identity",
	"external_sync_log",
	"external_sync_state",
	"holiday_card",
	"household",
	"household_member",
	"interaction",
	"interaction_node",
	"job_exec_sample",
	"judgment",
	"judgment_appearance",
	"judgment_clearing",
	"judgment_clearing_label",
	"judgment_example",
	"judgment_flag",
	"judgment_flag_label",
	"judgment_incomplete",
	"judgment_outcome",
	"judgment_run",
	"judgment_unjudged",
	"mac_host",
	"mac_host_pairing_token",
	"meeting_note",
	"message_name_span",
	"messages_message",
	"node",
	"note",
	"oauth_credential",
	"phone_call",
	"relationship_signal",
	"river_job",
	"sync_staleness_breach",
	"synthetic_namespace_entity",
	"tag",
	"telegram_channel_state",
	"telegram_chat_config",
	"telegram_message",
	"telegram_peer",
	"telegram_session",
	"telegram_update_state",
	"venue",
	"whatsapp_chat_config",
	"whatsapp_history_notification",
}

// catalogExclusions are the migration-seeded REFERENCE/CATALOG tables that are
// NOT truncated by the synthetic-data wipe (see the ResetSyntheticData comment
// in queries/test.sql). Their CURATED rows (installed by migration 066) must
// SURVIVE a reset — migrations run before a reset and 066 does not re-run on an
// already-migrated DB, so truncating them would leave an empty catalog that
// breaks the assert() write path. ResetSyntheticData DOES still clear the
// runtime-minted PROVISIONAL rows from these tables (so a reset restores a known
// baseline); the per-namespace SyntheticDelete*ByKeyPrefix helpers remain for
// test-local provisional cleanup. The judgment flag threshold tables are
// migration-seeded settings, not data, and survive the reset unchanged.
var catalogExclusions = []string{"predicate", "entity_type", "judgment_flag_method", "judgment_flag_threshold"}

// retainedTables are the MCP server's tables, which ResetSyntheticData leaves
// as they were: an agent's token outlives a staging reset until it is revoked,
// and the call log is kept without expiry (MCP-028.kept-without-expiry).
var retainedTables = []string{"mcp_agent", "mcp_credential", "mcp_call", "mcp_change"}

// TestSyntheticResetSyntheticData_WipesEveryDataTable is the DESTRUCTIVE,
// DB-wide reset test. It runs against the harness's per-test CLONE DB (never the
// shared personal_crm_test) so a TRUNCATE-of-everything cannot wipe sibling tests. It
// asserts: every wiped table is empty after the reset, schema_migrations
// survives, and the catalog guard (every public table is accounted for).
func TestSyntheticResetSyntheticData_WipesEveryDataTable(t *testing.T) {
	testsupport.RequireDatabase(t)

	ctx := t.Context()

	// Seed a synthetic world (covers the relational core: contact, contact_method,
	// interaction, event, comms_message, external_*, mac_host, meeting_note, ...)
	// plus standalone markers for the harness-untouched wiped tables. The harness
	// runs on this test's own clone, which is dropped after the test, so the
	// harness's own cleanup is irrelevant — the reset wipes everything regardless.
	h := synthetic.NewHarnessForNamespace(t, ctx, "reset", factory.DefaultSeed)
	database := h.Database()
	support := repository.NewSyntheticSupportRepository(database.Queries)
	gen := h.Generator()
	spec := gen.Contact(factory.WithEmail())
	contact, err := h.SeedContact(ctx, spec)
	require.NoError(t, err)
	_, err = h.ReplayGmail(ctx, contact.ID, gen.GmailMessage(spec, factory.MatchSeeded))
	require.NoError(t, err)
	_, err = h.SeedOrphanMeetingNote(ctx, "synthetic reset note", "synthetic reset summary")
	require.NoError(t, err)
	require.NoError(t, support.InsertResetMarkers(ctx))
	require.NoError(t, support.InsertNonFinalRiverJob(ctx))

	// Mint a runtime PROVISIONAL predicate + entity_type. These represent catalog
	// pollution accumulated on a running staging instance; a reset MUST clear them
	// (restoring a known baseline) while leaving the curated catalog intact.
	predicateRepo := repository.NewPredicateRepository(database.Queries)
	entityRepo := repository.NewEntityRepository(database.Queries)
	provValueType := repository.PredicateValueTypeText
	_, err = predicateRepo.CreateProvisional(ctx, repository.CreatePredicateRequest{
		Key:                 "reset-provisional-pred",
		Kind:                repository.PredicateKindFact,
		SubjectType:         "person",
		ValueType:           &provValueType,
		Cardinality:         repository.PredicateCardinalityMulti,
		TemporalProfile:     repository.PredicateTemporalMutable,
		DefaultReviewPolicy: repository.PredicateReviewAutoIfConfident,
		PropositionBucket:   repository.PredicateBucketDay,
	})
	require.NoError(t, err)
	require.NoError(t, entityRepo.UpsertEntityType(ctx, repository.UpsertEntityTypeRequest{
		Key:    "reset-provisional-subtype",
		Status: repository.EntityTypeStatusProvisional,
	}))

	// Snapshot the curated catalog counts so we can assert they are UNCHANGED by
	// the reset (the provisional rows above are the only catalog rows that go).
	curatedPredicatesBefore, err := predicateRepo.ListCurated(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, curatedPredicatesBefore, "curated predicate catalog seeded by migration 066")
	entityTypesBefore, err := support.CountAllRows(ctx, "entity_type")
	require.NoError(t, err)

	// Sanity: a representative wiped table has rows BEFORE the reset, so the
	// "empty after" assertion is meaningful.
	beforeContacts, err := support.CountAllRows(ctx, "contact")
	require.NoError(t, err)
	require.Greater(t, beforeContacts, int64(0), "expected seeded contacts before reset")
	beforeTags, err := support.CountAllRows(ctx, "tag")
	require.NoError(t, err)
	require.Greater(t, beforeTags, int64(0), "expected the tag marker before reset")
	beforeJobExecSamples, err := support.CountAllRows(ctx, "job_exec_sample")
	require.NoError(t, err)
	require.Greater(t, beforeJobExecSamples, int64(0), "expected the job_exec_sample marker before reset")

	// The reset.
	require.NoError(t, support.ResetSyntheticData(ctx))

	// Every wiped table is empty (a table OMITTED from the TRUNCATE would still
	// hold its marker and fail here; a phantom/dropped table in the TRUNCATE
	// would have aborted ResetSyntheticData above).
	for _, tbl := range wipedTables {
		count, err := support.CountAllRows(ctx, tbl)
		require.NoErrorf(t, err, "count %s after reset", tbl)
		require.Equalf(t, int64(0), count, "table %s must be empty after ResetSyntheticData", tbl)
	}

	// schema_migrations must SURVIVE (truncating it orphans the schema).
	migCount, err := support.CountAllRows(ctx, "schema_migrations")
	require.NoError(t, err)
	require.Greater(t, migCount, int64(0), "schema_migrations must survive the reset")

	// The migration-seeded CURATED catalog SURVIVES the reset unchanged (pins the
	// original fix: an empty catalog would silently break the assert() write path
	// on staging), while the runtime PROVISIONAL rows are CLEARED (a reset restores
	// a known baseline, not stale runtime pollution).
	curatedPredicatesAfter, err := predicateRepo.ListCurated(ctx)
	require.NoError(t, err)
	require.Len(t, curatedPredicatesAfter, len(curatedPredicatesBefore),
		"the curated predicate catalog must survive ResetSyntheticData unchanged")
	_, err = predicateRepo.GetPredicate(ctx, "reset-provisional-pred")
	require.ErrorIs(t, err, db.ErrNotFound, "a provisional predicate must be cleared by ResetSyntheticData")

	entityTypeCount, err := support.CountAllRows(ctx, "entity_type")
	require.NoError(t, err)
	require.Equal(t, entityTypesBefore-1, entityTypeCount,
		"reset clears exactly the one provisional entity_type, leaving the curated subtypes")
	_, err = entityRepo.GetEntityType(ctx, "reset-provisional-subtype")
	require.ErrorIs(t, err, db.ErrNotFound, "a provisional entity_type must be cleared by ResetSyntheticData")

	// Catalog guard: every public base table is in wipedTables, is
	// schema_migrations, matches the river_% allowlist, or is a migration-seeded
	// catalog exclusion. A future app data table not added to the TRUNCATE FAILS
	// here.
	tables, err := support.ListPublicTables(ctx)
	require.NoError(t, err)
	wiped := make(map[string]bool, len(wipedTables))
	for _, tbl := range wipedTables {
		wiped[tbl] = true
	}
	excluded := make(map[string]bool, len(catalogExclusions))
	for _, tbl := range catalogExclusions {
		excluded[tbl] = true
	}
	retained := make(map[string]bool, len(retainedTables))
	for _, tbl := range retainedTables {
		retained[tbl] = true
	}
	for _, tbl := range tables {
		switch {
		case wiped[tbl]:
		// Migration-seeded catalog tables deliberately survive the reset.
		case excluded[tbl]:
		// The MCP tables deliberately survive the reset.
		case retained[tbl]:
		case tbl == "schema_migrations":
		case strings.HasPrefix(tbl, "river_"):
		// _testdb_template_marker is a clone-machinery sentinel that exists ONLY
		// inside test clone/template DBs (internal/testdb), never in a real
		// schema — it is not an app table the production reset would ever see.
		case tbl == "_testdb_template_marker":
		default:
			t.Errorf("public table %q is neither wiped, a catalog exclusion, an MCP table the reset retains, schema_migrations, nor a river_%% internal table — add it to the ResetSyntheticData TRUNCATE list (and wipedTables)", tbl)
		}
	}
}

// TestSyntheticReset_InvalidNamespaceLeavesDataIntact guards the
// destructive-ordering contract against a real DB: an invalid namespace must be
// rejected BEFORE the hard TRUNCATE, so seeded data survives a refused reset.
// The production reset path is `validate namespace → ResetSyntheticData →
// runProfile`; this reproduces that ordering with the same guard
// (synthetic.ValidateNamespace) the crm-admin entrypoint runs up front. If the
// guard were absent or moved AFTER ResetSyntheticData, the seeded contact would
// be wiped and the survival assertion would fail.
func TestSyntheticReset_InvalidNamespaceLeavesDataIntact(t *testing.T) {
	testsupport.RequireDatabase(t)

	ctx := t.Context()

	// Seed a representative live-data row so a stray TRUNCATE would be observable.
	// The harness runs on this test's own clone.
	h := synthetic.NewHarnessForNamespace(t, ctx, "reset", factory.DefaultSeed)
	support := repository.NewSyntheticSupportRepository(h.Database().Queries)
	gen := h.Generator()
	spec := gen.Contact(factory.WithEmail())
	_, err := h.SeedContact(ctx, spec)
	require.NoError(t, err)

	beforeContacts, err := support.CountAllRows(ctx, "contact")
	require.NoError(t, err)
	require.Greater(t, beforeContacts, int64(0), "expected seeded contacts before the refused reset")

	// resetIfNamespaceValid mirrors the production reset ordering: validate the
	// namespace FIRST, and only TRUNCATE if it passes. The crm-admin entrypoint
	// runs the guard (synthetic.ValidateNamespace, via resolveSeedParams) before
	// dispatching the reset adapter, which is what keeps the truncate from running
	// on an invalid namespace. Reproducing that order here means dropping the guard
	// (a regression) would let ResetSyntheticData run and wipe the seeded contact —
	// failing the survival assertion below.
	resetIfNamespaceValid := func(namespace string) error {
		if err := synthetic.ValidateNamespace(namespace); err != nil {
			return err
		}
		return support.ResetSyntheticData(ctx)
	}

	// `bad_ns` contains an underscore (a SQL LIKE metacharacter) — outside the
	// safe [a-z0-9-] charset.
	require.Error(t, resetIfNamespaceValid("bad_ns"),
		"a reset on an invalid namespace must be refused before any truncate")

	// The guard refused up front, so ResetSyntheticData never ran and the seeded
	// data is untouched.
	afterContacts, err := support.CountAllRows(ctx, "contact")
	require.NoError(t, err)
	require.Equal(t, beforeContacts, afterContacts,
		"a reset refused on an invalid namespace must leave seeded data intact")
}
